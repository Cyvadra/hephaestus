package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
)

// SummarizeDirection selects which side of a user message is condensed.
type SummarizeDirection string

const (
	// SummarizeFrom condenses the selected message and everything after it.
	SummarizeFrom SummarizeDirection = "from"
	// SummarizeUpTo condenses everything before the selected message into a new
	// session that ends there.
	SummarizeUpTo SummarizeDirection = "up_to"
)

// Valid reports whether d is a known direction.
func (d SummarizeDirection) Valid() bool { return d == SummarizeFrom || d == SummarizeUpTo }

// ErrSummarizeTarget reports a message that cannot anchor a summary: it is
// not a user message on the selected branch.
var ErrSummarizeTarget = errors.New("chat: the message is not a user message on the selected branch")

const (
	reasonNotSmaller = "the model returned a checkpoint that does not shrink the history"
	reasonTruncated  = "the model's summary was cut off before it was complete"
	reasonNoSummary  = "the model did not return a summary; try again"
	reasonOverflow   = "an earlier summary also covers messages on the other side of this one, and bringing them back would not fit the context window; choose a different message"
)

// summarizeMinUnits is the smallest selection worth sending to the model: the
// framing and nine sections of a summary take about this much.
const summarizeMinUnits = 1500

// historyEntry is one message of a condensed path. A summary entry carries
// the ID of the last message it covers.
type historyEntry struct {
	message store.ChatMessage
	summary bool
}

// condensedHistory replaces each segment's span of path with its summary.
// Segments must be in path order. A boundary missing from the path covers
// nothing: the summary is kept and the raw history is retained after it.
func condensedHistory(path []store.ChatMessage, segments []store.CompressionSegment) ([]historyEntry, error) {
	out := make([]historyEntry, 0, len(path)+len(segments))
	next := 0
	for _, segment := range segments {
		start, end := segmentBounds(path, segment)
		for ; next < start; next++ {
			out = append(out, historyEntry{message: path[next]})
		}
		messages, err := segmentMessages(segment)
		if err != nil {
			return nil, err
		}
		for _, m := range messages {
			out = append(out, historyEntry{summary: true, message: store.ChatMessage{ID: segment.LastMessageID, Role: m.Role, Content: m.Content}})
		}
		next = max(next, end)
	}
	for ; next < len(path); next++ {
		out = append(out, historyEntry{message: path[next]})
	}
	return out, nil
}

// segmentBounds returns the half-open index range segment covers in path.
func segmentBounds(path []store.ChatMessage, segment store.CompressionSegment) (int, int) {
	start := 0
	if segment.FirstMessageID != 0 {
		if after, ok := compressionSplitIndex(path, segment.FirstMessageID); ok {
			start = after - 1
		}
	}
	end, ok := compressionSplitIndex(path, segment.LastMessageID)
	if !ok {
		return start, start
	}
	return start, end
}

func segmentMessages(segment store.CompressionSegment) ([]transform.Message, error) {
	var messages []transform.Message
	if err := json.Unmarshal(segment.Messages, &messages); err != nil {
		return nil, fmt.Errorf("chat: unpack summary ending at message %d: %w", segment.LastMessageID, err)
	}
	return messages, nil
}

// splitPriorCheckpoint separates the checkpoint covering the start of path
// from the history after it. lastSummary is the index in rest of the newest
// summary of a later range, or -1.
func splitPriorCheckpoint(path []store.ChatMessage, compRow *store.Compression) (prior []transform.Message, rest []store.ChatMessage, lastSummary int, err error) {
	segments, err := compRow.Segments()
	if err != nil {
		return nil, nil, -1, fmt.Errorf("chat: %w", err)
	}
	if segments[0].FirstMessageID == 0 {
		if prior, err = segmentMessages(segments[0]); err != nil {
			return nil, nil, -1, err
		}
		_, end := segmentBounds(path, segments[0])
		path, segments = path[end:], segments[1:]
	}
	entries, err := condensedHistory(path, segments)
	if err != nil {
		return nil, nil, -1, err
	}
	lastSummary = -1
	for i, entry := range entries {
		rest = append(rest, entry.message)
		if entry.summary {
			lastSummary = i
		}
	}
	return prior, rest, lastSummary, nil
}

// segmentsForRegenerate drops the summaries that cover the regenerated prompt
// or anything after it, so that span is replayed raw. When only the opening
// checkpoint is left, the usual clamping rule applies to it.
func segmentsForRegenerate(compRow *store.Compression, pathUpToUser []store.ChatMessage) *store.Compression {
	segments, err := compRow.Segments()
	if err != nil {
		return nil
	}
	promptIndex := len(pathUpToUser) - 1
	for len(segments) > 0 {
		last := segments[len(segments)-1]
		if last.FirstMessageID == 0 {
			break
		}
		if end, ok := compressionSplitIndex(pathUpToUser, last.LastMessageID); ok && end <= promptIndex {
			break
		}
		segments = segments[:len(segments)-1]
	}
	row, err := store.CompressionFromSegments(compRow.SessionID, segments)
	if err != nil || row == nil {
		return nil
	}
	if row.KeepsEarlier {
		return row
	}
	return compressionForRegenerate(row, pathUpToUser)
}

// compressInput converts history to summarizer input and returns the
// estimated units the summarizer sees.
func compressInput(messages []store.ChatMessage) ([]transform.CompressMessage, int) {
	input := make([]transform.CompressMessage, len(messages))
	units := 0
	for i, m := range messages {
		visual := messageImageUsage(m)
		input[i] = transform.CompressMessage{
			ImageUnits: visual.units,
			ImageCount: visual.count,
			Role:       m.Role,
			Content:    m.Content,
			ToolCalls:  string(m.ToolCalls),
			ToolCallID: m.ToolCallID,
			Reasoning:  m.ReasoningContent,
		}
		units += transform.EstimateLength(m.Content) + transform.EstimateLength(string(m.ToolCalls))
	}
	return input, units
}

// Summarize condenses one side of the user message messageID on the branch
// ending at leafID (the active branch when nil). SummarizeFrom changes only the
// context replayed to the model. SummarizeUpTo leaves the session alone and
// returns a fork that ends just before the message, so that the next message
// sent there takes its place.
func (p *Pipeline) Summarize(ctx context.Context, sessionID, messageID uint, leafID *uint, direction SummarizeDirection) (CompactResult, error) {
	if !direction.Valid() {
		return CompactResult{}, fmt.Errorf("chat: unknown summarize direction %q", direction)
	}
	prep, ctx, err := p.prepareTurn(ctx, sessionID)
	if err != nil {
		return CompactResult{}, err
	}
	path, compRow := prep.activePath, prep.compRow
	if leafID != nil {
		if path, err = p.sessions.PathAtLeaf(prep.sess, leafID); err != nil {
			return CompactResult{}, err
		}
	}
	covered := path
	if direction == SummarizeUpTo {
		// The fork can only start from summaries that end before the message.
		if cut, ok := SummarizeAnchor(path, messageID); ok {
			covered = path[:cut]
		}
	}
	if leafID != nil || direction == SummarizeUpTo {
		if compRow, err = p.sessions.ResolveCompressionReadOnly(prep.sess, covered); err != nil {
			return CompactResult{}, err
		}
	}
	return p.summarizeSpan(ctx, sessionID, prep.identity.ContextWindowTokens, path, compRow, messageID, direction)
}

func (p *Pipeline) summarizeSpan(ctx context.Context, sessionID uint, windowTokens int, path []store.ChatMessage, compRow *store.Compression, messageID uint, direction SummarizeDirection) (CompactResult, error) {
	cut, ok := SummarizeAnchor(path, messageID)
	if !ok {
		return CompactResult{}, ErrSummarizeTarget
	}
	selected := path[cut]
	from, scope := cut, transform.CompressFrom
	if direction == SummarizeUpTo {
		path, from, scope = path[:cut], 0, transform.CompressUpTo
	}
	if from == len(path) {
		return CompactResult{Reason: "there are no messages before this one"}, nil
	}

	var segments []store.CompressionSegment
	if compRow != nil {
		var err error
		if segments, err = compRow.Segments(); err != nil {
			return CompactResult{}, fmt.Errorf("chat: %w", err)
		}
	}
	// A summary on one side of the cut is kept or folded into the new one. One
	// that straddles it cannot be split, so its raw messages are used again.
	var before, inside []store.CompressionSegment
	for _, segment := range segments {
		start, end := segmentBounds(path, segment)
		switch {
		case start == end:
		case end <= from:
			before = append(before, segment)
		case start >= from:
			inside = append(inside, segment)
		}
	}

	current, err := condensedHistory(path, segments)
	if err != nil {
		return CompactResult{}, err
	}
	// A straddling summary puts its raw messages back. Refuse when they would
	// leave a context the next compaction could not read, unless the history is
	// already over the limit and this shrinks it.
	overflows := func(segments []store.CompressionSegment, excluded int) (bool, error) {
		result, err := condensedHistory(path, segments)
		if err != nil || windowTokens <= 0 {
			return false, err
		}
		units := historyUnits(result) - excluded
		return float64(units) > compressionTriggerRatio*float64(windowTokens) && units >= historyUnits(current), nil
	}
	entries, err := condensedHistory(path[from:], inside)
	if err != nil {
		return CompactResult{}, err
	}
	source := make([]store.ChatMessage, len(entries))
	for i, entry := range entries {
		source[i] = entry.message
	}
	input, units := compressInput(source)
	if windowTokens > 0 && units > windowTokens {
		return CompactResult{Reason: fmt.Sprintf("the selected messages are %d estimated units, more than the %d-token context window; choose a smaller range", units, windowTokens)}, nil
	}
	// Known before paying for the summary: what stays around the selection.
	kept := append(append([]store.CompressionSegment(nil), before...), inside...)
	if over, err := overflows(kept, historyUnits(entries)); err != nil {
		return CompactResult{}, err
	} else if over {
		return CompactResult{Reason: reasonOverflow}, nil
	}
	if span := historyUnits(entries); span < summarizeMinUnits {
		return CompactResult{Reason: fmt.Sprintf("the selected messages are only %d estimated units, too short for a summary to be smaller (minimum %d)", span, summarizeMinUnits)}, nil
	}
	target := units / 3
	if imageUsageOf(source).count > 0 {
		target = max(target, 256)
	}
	checkpoint, err := transform.Compress(ctx, p.llm, scope, nil, input, target, windowTokens, copyUserMessages(path[from:], nil, input, windowTokens))
	switch {
	case errors.Is(err, transform.ErrCompressionNotSmaller):
		return CompactResult{Reason: reasonNotSmaller}, nil
	case errors.Is(err, transform.ErrCompressionTruncated):
		return CompactResult{Reason: reasonTruncated}, nil
	case errors.Is(err, transform.ErrCompressionNoSummary):
		return CompactResult{Reason: reasonNoSummary}, nil
	case err != nil:
		return CompactResult{}, fmt.Errorf("chat: summarize: %w", err)
	}

	encoded, err := json.Marshal([]transform.Message{checkpoint})
	if err != nil {
		return CompactResult{}, fmt.Errorf("chat: marshal summary: %w", err)
	}
	added := store.CompressionSegment{LastMessageID: path[len(path)-1].ID, Messages: encoded}
	if from > 0 {
		added.FirstMessageID = path[from].ID
	}
	updated := append(before, added)
	if over, err := overflows(updated, 0); err != nil {
		return CompactResult{}, err
	} else if over {
		return CompactResult{Reason: reasonOverflow}, nil
	}
	condensed, err := condensedHistory(path, updated)
	if err != nil {
		return CompactResult{}, err
	}
	result := CompactResult{Compacted: true, BeforeUnits: historyUnits(current), AfterUnits: historyUnits(condensed), Summarized: len(path) - from, Summary: transform.CheckpointText(checkpoint.Content)}
	if direction == SummarizeUpTo {
		// A run stopped while the summary was generated must not create a session.
		if err := ctx.Err(); err != nil {
			return CompactResult{}, err
		}
		if result.Fork, err = p.sessions.ForkSummarized(sessionID, added.LastMessageID, encoded); err != nil {
			return CompactResult{}, fmt.Errorf("chat: create summarized session: %w", err)
		}
		result.Draft = selected.Content
		return result, nil
	}
	row, err := store.CompressionFromSegments(sessionID, updated)
	if err != nil {
		return CompactResult{}, err
	}
	if _, err := p.sessions.StoreCompressionRow(row); err != nil {
		return CompactResult{}, fmt.Errorf("chat: persist summary: %w", err)
	}
	return result, nil
}

// SummarizeAnchor returns the index of the user message messageID in path.
func SummarizeAnchor(path []store.ChatMessage, messageID uint) (int, bool) {
	after, ok := compressionSplitIndex(path, messageID)
	if !ok || path[after-1].Role != ds4.RoleUser {
		return 0, false
	}
	return after - 1, true
}

func historyUnits(entries []historyEntry) int {
	total := 0
	for _, entry := range entries {
		total += estimateMessageLength(entry.message)
	}
	return total
}
