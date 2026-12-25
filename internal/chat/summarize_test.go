package chat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"gorm.io/datatypes"
)

// contextShape renders replayed context as "S" for a summary and the message
// ID otherwise.
func contextShape(t *testing.T, p *Pipeline, path []store.ChatMessage, row *store.Compression) string {
	t.Helper()
	_, messages, err := p.buildContextParts(&registry.Registry{}, store.SessionSettings{}, path, row)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, m := range messages {
		if m.ID == 0 {
			parts = append(parts, "S")
		} else {
			parts = append(parts, string(rune('0'+m.ID)))
		}
	}
	return strings.Join(parts, " ")
}

// sixMessages is compressionHistory extended to three exchanges.
func sixMessages(sessionID uint) []store.ChatMessage {
	path := compressionHistory(sessionID)
	for i := range 2 {
		m := path[i]
		m.ID = uint(5 + i)
		path = append(path, m)
	}
	return path
}

func summarizeOnce(t *testing.T, p *Pipeline, body <-chan string, sess store.Session, path []store.ChatMessage, row *store.Compression, id uint, direction SummarizeDirection) (*store.Compression, string) {
	t.Helper()
	result, err := p.summarizeSpan(context.Background(), sess.ID, 100_000, path, row, id, direction)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Compacted {
		t.Fatalf("skipped: %s", result.Reason)
	}
	stored, err := p.sessions.ResolveCompressionReadOnly(mustSession(t, p, sess.ID), path)
	if err != nil {
		t.Fatal(err)
	}
	return stored, <-body
}

func mustSession(t *testing.T, p *Pipeline, id uint) store.Session {
	t.Helper()
	sess, err := p.sessions.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return *sess
}

func TestSummarizeSpans(t *testing.T) {
	type step struct {
		id        uint
		direction SummarizeDirection
		want      string
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"from keeps earlier messages", []step{{3, SummarizeFrom, "1 2 S"}}},
		{"from the first message covers everything", []step{{1, SummarizeFrom, "S"}}},
		{"wider from absorbs a summary", []step{{5, SummarizeFrom, "1 2 3 4 S"}, {3, SummarizeFrom, "1 2 S"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, sess, body := compressionFixture(t, "<summary>short</summary>")
			path := sixMessages(sess.ID)
			var row *store.Compression
			for _, s := range tc.steps {
				row, _ = summarizeOnce(t, p, body, sess, path, row, s.id, s.direction)
				if got := contextShape(t, p, path, row); got != s.want {
					t.Fatalf("after %s %d: context = %q, want %q", s.direction, s.id, got, s.want)
				}
			}
		})
	}
}

// storeOpeningSummary stores a compaction of the path up to lastID.
func storeOpeningSummary(t *testing.T, p *Pipeline, sessionID, lastID uint) *store.Compression {
	t.Helper()
	row, err := p.sessions.StoreCompression(sessionID, 0, lastID, datatypes.JSON(`[{"role":"user","content":"earlier"}]`))
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestSummarizeUpToForksBeforeTheMessage(t *testing.T) {
	p, db, sess, body := compressionFixture(t, "<summary>short</summary>")
	if err := db.AutoMigrate(&store.MessageAttachment{}); err != nil {
		t.Fatal(err)
	}
	path := sixMessages(sess.ID)
	for i := range path {
		if i > 0 {
			path[i].ParentMessageID = &path[i-1].ID
		}
	}
	if err := db.Create(&path).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&sess).Update("active_leaf_message_id", path[5].ID).Error; err != nil {
		t.Fatal(err)
	}
	prior := storeOpeningSummary(t, p, sess.ID, path[3].ID)

	// The prior compaction reaches past the message, so the raw messages are used.
	result, err := p.summarizeSpan(context.Background(), sess.ID, 100_000, path, prior, 3, SummarizeUpTo)
	if err != nil || !result.Compacted || result.Fork == nil {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if prompt := userPromptFromChatRequest(t, <-body); strings.Contains(prompt, "earlier") {
		t.Fatal("the summarizer received a summary that covers later messages")
	}
	if result.Summary != "short" {
		t.Fatalf("summary = %q", result.Summary)
	}
	if result.Draft != path[2].Content {
		t.Fatalf("draft = %q, want the selected message", result.Draft)
	}

	forked := mustSession(t, p, result.Fork.ID)
	copied, err := p.sessions.ActivePath(forked)
	if err != nil {
		t.Fatal(err)
	}
	if len(copied) != 2 || copied[1].Content != path[1].Content {
		t.Fatalf("fork holds %d messages, want the first exchange", len(copied))
	}
	next, err := p.sessions.AppendMessages(forked.ID, &copied[1].ID, []store.ChatMessage{{Role: "user", Content: "next"}})
	if err != nil {
		t.Fatal(err)
	}
	extended := append(copied, next...)
	row, err := p.sessions.ResolveCompressionReadOnly(forked, extended)
	if err != nil {
		t.Fatal(err)
	}
	_, replayed, err := p.buildContextParts(&registry.Registry{}, store.SessionSettings{}, extended, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(replayed) != 2 || !strings.Contains(replayed[0].Content, "short") || replayed[1].Content != "next" {
		t.Fatalf("fork context = %+v", replayed)
	}

	source := mustSession(t, p, sess.ID)
	if source.CompressionID == nil || *source.CompressionID != prior.ID || *source.ActiveLeafMessageID != path[5].ID {
		t.Fatalf("source session changed: %+v", source)
	}
	if messages, err := p.sessions.Messages(sess.ID); err != nil || len(messages) != 6 {
		t.Fatalf("source holds %d messages, err = %v", len(messages), err)
	}
}

func TestSummarizeSendsOnlyTheSelectedSide(t *testing.T) {
	p, _, sess, body := compressionFixture(t, "<summary>short</summary>")
	path := sixMessages(sess.ID)
	for i := range path {
		path[i].Content = "marker-" + string(rune('0'+path[i].ID)) + " " + path[i].Content
	}
	_, request := summarizeOnce(t, p, body, sess, path, nil, 3, SummarizeFrom)
	prompt := userPromptFromChatRequest(t, request)
	if strings.Contains(prompt, "marker-2") || !strings.Contains(prompt, "marker-3") || !strings.Contains(prompt, "marker-6") {
		t.Fatal("from: the summarizer did not receive exactly the selected side")
	}
}

func TestSummarizeRejectsAndSkips(t *testing.T) {
	p, db, sess, body := compressionFixture(t, "<summary>cut off")
	path := sixMessages(sess.ID)
	for _, id := range []uint{2, 99} {
		if _, err := p.summarizeSpan(context.Background(), sess.ID, 0, path, nil, id, SummarizeFrom); !errors.Is(err, ErrSummarizeTarget) {
			t.Fatalf("message %d: error = %v", id, err)
		}
	}
	for name, run := range map[string]func() (CompactResult, error){
		"nothing before": func() (CompactResult, error) {
			return p.summarizeSpan(context.Background(), sess.ID, 0, path, nil, 1, SummarizeUpTo)
		},
		"over window": func() (CompactResult, error) {
			return p.summarizeSpan(context.Background(), sess.ID, 10, path, nil, 3, SummarizeFrom)
		},
		"truncated": func() (CompactResult, error) {
			return p.summarizeSpan(context.Background(), sess.ID, 0, path, nil, 3, SummarizeFrom)
		},
		"truncated up to": func() (CompactResult, error) {
			return p.summarizeSpan(context.Background(), sess.ID, 0, path, nil, 5, SummarizeUpTo)
		},
	} {
		if result, err := run(); err != nil || result.Compacted || result.Reason == "" {
			t.Fatalf("%s: result = %+v, err = %v", name, result, err)
		}
		// The fixture's server blocks while an earlier request is unread.
		select {
		case <-body:
		default:
		}
	}
	var count int64
	if err := db.Model(&store.Compression{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("stored rows = %d, err = %v", count, err)
	}
	if err := db.Model(&store.Session{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("sessions = %d, err = %v; a skipped summary must not create one", count, err)
	}
}

// A later compaction must fold a ranged summary in: its row covers the path
// from the start and would otherwise bring the summarized messages back.
func TestCompactionFoldsRangedSummary(t *testing.T) {
	p, _, sess, body := compressionFixture(t, "<summary>short</summary>")
	path := sixMessages(sess.ID)
	row, _ := summarizeOnce(t, p, body, sess, path[:4], nil, 3, SummarizeFrom)
	if got := contextShape(t, p, path, row); got != "1 2 S 5 6" {
		t.Fatalf("context = %q", got)
	}
	result, err := p.compactHistory(context.Background(), sess, registry.Identity{ContextWindowTokens: 100_000}, path, row, 90_000, compactionManual)
	if err != nil || !result.Compacted {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if prompt := userPromptFromChatRequest(t, <-body); !strings.Contains(prompt, "short") {
		t.Fatal("the ranged summary was not given to the summarizer")
	}
	next, err := p.sessions.ResolveCompressionReadOnly(mustSession(t, p, sess.ID), path)
	if err != nil {
		t.Fatal(err)
	}
	if got := contextShape(t, p, path, next); got != "S 6" {
		t.Fatalf("context after compaction = %q", got)
	}
}

func TestCompressionForRegenerateRestoresRangedMessages(t *testing.T) {
	p, _, sess, body := compressionFixture(t, "<summary>short</summary>")
	path := sixMessages(sess.ID)
	row := storeOpeningSummary(t, p, sess.ID, path[1].ID)
	row, _ = summarizeOnce(t, p, body, sess, path, row, 5, SummarizeFrom)
	if got := contextShape(t, p, path, row); got != "S 3 4 S" {
		t.Fatalf("context = %q", got)
	}
	prompt := path[:5]
	if got := contextShape(t, p, prompt, compressionForRegenerate(row, prompt)); got != "S 3 4 5" {
		t.Fatalf("regenerate context = %q", got)
	}

	ranged, _ := summarizeOnce(t, p, body, sess, path, nil, 3, SummarizeFrom)
	if got := compressionForRegenerate(ranged, prompt); got != nil {
		t.Fatalf("row = %+v, want raw history", got)
	}
}

func TestNewestWithin(t *testing.T) {
	entry := func(content string) historyEntry { return historyEntry{message: store.ChatMessage{Content: content}} }
	entries := []historyEntry{entry(strings.Repeat("a", 100)), entry(strings.Repeat("b", 20)), entry(strings.Repeat("c", 20))}
	if got, omitted := newestWithin(entries, 25); len(got) != 2 || !omitted {
		t.Fatalf("kept %d, omitted %v", len(got), omitted)
	}
	if got, omitted := newestWithin(entries, 1000); len(got) != 3 || omitted {
		t.Fatalf("kept %d, omitted %v", len(got), omitted)
	}
	big := []historyEntry{{message: store.ChatMessage{Content: strings.Repeat("x", 500), ToolCalls: datatypes.JSON(`[]`)}}}
	if got, omitted := newestWithin(big, 50); len(got) != 1 || !omitted || transform.EstimateLength(got[0].Content) > 50 {
		t.Fatalf("oversized newest message: %d kept, omitted %v", len(got), omitted)
	}
}

func TestContinueContextKeepsSummaryOfContinuedMessage(t *testing.T) {
	p, _, sess, body := compressionFixture(t, "<summary>short</summary>")
	path := sixMessages(sess.ID)
	row, _ := summarizeOnce(t, p, body, sess, path, nil, 3, SummarizeFrom)
	for _, tc := range []struct {
		name string
		row  *store.Compression
		want []uint
	}{
		{"no summary", nil, []uint{1, 2, 3, 4, 5}},
		{"summary covers the continued message", row, []uint{1, 2, 0}},
	} {
		messages, err := p.continueContext(turnPrep{registry: &registry.Registry{}, activePath: path, compRow: tc.row}, path[5])
		if err != nil {
			t.Fatal(err)
		}
		var got []uint
		for _, m := range messages {
			got = append(got, m.ID)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: context = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSummarizeRefusesContextBeyondWindow(t *testing.T) {
	p, db, sess, body := compressionFixture(t, "<summary>short</summary>")
	var path []store.ChatMessage
	for i := range 12 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		path = append(path, store.ChatMessage{ID: uint(i + 1), SessionID: sess.ID, Role: role, Content: strings.Repeat("word ", 2000)})
	}
	window := 3 * estimateMessageLength(path[0])
	row, _ := summarizeOnce(t, p, body, sess, path[:11], nil, 1, SummarizeFrom)
	if result, err := p.summarizeSpan(context.Background(), sess.ID, window, path, row, 11, SummarizeFrom); err != nil || result.Compacted || result.Reason != reasonOverflow {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	select {
	case <-body:
		t.Fatal("paid for a summary that was then refused")
	default:
	}
	var count int64
	if err := db.Model(&store.Compression{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("stored rows = %d, err = %v", count, err)
	}
	// History already over the window may still be reduced step by step.
	result, err := p.summarizeSpan(context.Background(), sess.ID, window, path, nil, 11, SummarizeFrom)
	if err != nil || !result.Compacted {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	<-body
}
