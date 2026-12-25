// Package transform centralizes every platform-internal, single-shot LLM
// text transform: conversation compression, web-content summarization, and
// (over time) other structured rewrites. It is the single home for the
// system/user prompt templates behind each transform, and every transform
// is a plain method call on an *llm.Client via llm.RawCall — deliberately
// outside any Identity/Concierge pipeline.
package transform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Cyvadra/hephaestus/internal/llm"
)

// EstimateDivisor is the runes-per-token-unit used to estimate context
// length without a real tokenizer, per the design doc's "no tokenizer for
// now" decision.
//
// TODO: revisit once a real tokenizer (or provider-reported usage) is wired
// in; this is a deliberately rough estimate.
const EstimateDivisor = 2.0

// MaxToolExchangeBytes is the exclusive byte ceiling for one tool call's
// serialized arguments plus any result exposed or persisted by the runtime.
const MaxToolExchangeBytes = 256 * 1024

// SanitizeText removes NUL bytes and replaces invalid UTF-8 with U+FFFD:
// Postgres text and jsonb columns reject both (SQLSTATE 22021).
func SanitizeText(text string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "\uFFFD")
}

// SplitIncompleteUTF8 splits text into a part that does not end inside a
// multi-byte rune and the incomplete rune it ended with, if any, so that a
// stream cut at arbitrary bytes can carry that rune into its next chunk
// instead of sanitizing each half into U+FFFD.
func SplitIncompleteUTF8(text string) (complete, incomplete string) {
	for back := 1; back < utf8.UTFMax && back <= len(text); back++ {
		start := len(text) - back
		if !utf8.RuneStart(text[start]) {
			continue
		}
		if utf8.FullRuneInString(text[start:]) {
			return text, ""
		}
		return text[:start], text[start:]
	}
	return text, ""
}

// LimitToolExchangeContent sanitizes content and bounds it so arguments plus
// the returned text remain strictly below MaxToolExchangeBytes.
func LimitToolExchangeContent(arguments, content string) string {
	remaining := MaxToolExchangeBytes - 1 - len(arguments)
	if remaining <= 0 {
		return ""
	}
	// Sanitize first: U+FFFD is wider than the byte it replaces.
	return LimitTextBytes(SanitizeText(content), remaining)
}

// TruncateRunes returns at most limit runes of content and the number of
// runes dropped (zero when content already fits).
func TruncateRunes(content string, limit int) (string, int) {
	runes := []rune(content)
	if len(runes) <= limit {
		return content, 0
	}
	return string(runes[:limit]), len(runes) - limit
}

// LimitTextBytes preserves the beginning and end of UTF-8 text within a byte
// budget. The returned string never exceeds limit (empty for a non-positive
// limit) and never splits a rune.
func LimitTextBytes(content string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(content) <= limit {
		return content
	}
	marker := "\n[... middle omitted ...]\n"
	if len(marker) >= limit {
		return TrimUTF8Prefix(content, limit)
	}
	retained := limit - len(marker)
	headLimit := retained / 2
	tailLimit := retained - headLimit
	head := TrimUTF8Prefix(content, headLimit)
	tail := TrimUTF8Suffix(content, tailLimit)
	return head + marker + tail
}

// TrimUTF8Prefix returns the longest prefix of content within limit bytes
// that ends on a rune boundary.
func TrimUTF8Prefix(content string, limit int) string {
	if len(content) <= limit {
		return content
	}
	end := limit
	for end > 0 && !utf8.RuneStart(content[end]) {
		end--
	}
	return content[:end]
}

// TrimUTF8Suffix returns the longest suffix of content within limit bytes
// that starts on a rune boundary.
func TrimUTF8Suffix(content string, limit int) string {
	if len(content) <= limit {
		return content
	}
	start := len(content) - limit
	for start < len(content) && !utf8.RuneStart(content[start]) {
		start++
	}
	return content[start:]
}

// EstimateLength returns an approximate context-length unit for text, using
// rune count divided by EstimateDivisor rather than a real tokenizer.
func EstimateLength(text string) int {
	return int(float64(len([]rune(text))) / EstimateDivisor)
}

// Message is a stored checkpoint entry: the replacement user message that
// buildContext replays. New rows hold exactly one framed checkpoint, but
// historical rows may still hold a multi-message compacted sequence.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// CompressMessage is one history entry handed to the summarizer. It is
// separate from Message so stored rows and buildContext replay stay
// {role, content} only. ToolCalls is the raw tool_calls payload and
// ToolCallID links a tool result to its call.
type CompressMessage struct {
	Role       string
	Content    string
	ToolCalls  string
	ToolCallID string
	// Reasoning is counted toward the context size a checkpoint replaces
	// (reasoning is replayed to the model) but is never rendered to the
	// summarizer, which must not restate chain-of-thought.
	Reasoning string
	// ImageUnits accounts for pixels removed by replacement, not text shown to
	// the summarizer. ImageCount is rendered only as an explicit omission notice.
	ImageUnits int
	ImageCount int
}

// checkpointPreamble tells the resumed model that the preceding checkpoint is
// established background, so it neither restates nor acknowledges it.
const checkpointPreamble = "This is a generated checkpoint condensing an " +
	"earlier span of the conversation to free up context. Treat the captured " +
	"context as established background and build on it without restating it. " +
	"Continue the task directly from the messages that follow, without " +
	"acknowledging this checkpoint."

const (
	summaryOpenTag  = "<compacted-summary>"
	summaryCloseTag = "</compacted-summary>"

	userMessagesOpenTag  = "<user-messages>"
	userMessagesCloseTag = "</user-messages>"
)

var (
	// ErrCompressionEmpty reports a model response with no checkpoint text.
	ErrCompressionEmpty = errors.New("transform: compress: model returned empty output")
	// ErrCompressionNotSmaller reports a checkpoint that does not shrink the
	// history it would replace. Callers may keep the uncompressed context.
	ErrCompressionNotSmaller = errors.New("transform: compress: checkpoint does not shrink input")
	// ErrCompressionTruncated reports a summary cut off before its closing
	// tag. Callers may keep the uncompressed context, as with NotSmaller.
	ErrCompressionTruncated = errors.New("transform: compress: summary was cut off")
	// ErrCompressionNoSummary reports output without a summary block, such as
	// an answer to the conversation. Callers may keep the uncompressed context.
	ErrCompressionNoSummary = errors.New("transform: compress: model did not return a summary block")
)

// CompressContext is what the caller knows about a checkpoint's surroundings.
type CompressContext struct {
	// UserMessages is the user's own text in the replaced history. It is
	// appended to the checkpoint as is.
	UserMessages string
	// PartialUserMessages reports that UserMessages leaves out or shortens some
	// of them, so that the summary has to cover those.
	PartialUserMessages bool
	// UncopiedMessages is the text of such messages that prior or messages no
	// longer contain.
	UncopiedMessages string
	// RetainedMessages counts the newer messages that stay after the checkpoint
	// although the prompt does not say so.
	RetainedMessages int
}

// Compress asks the model to condense prior and messages into one checkpoint
// targeting approximately expectedLength estimated units (see EstimateLength).
// prior is the checkpoint being replaced; messages are the newly covered
// history; scope selects the prompt. It returns one replacement user message
// framed with checkpointPreamble and <compacted-summary> tags. An empty model
// response yields ErrCompressionEmpty, a cut-off one ErrCompressionTruncated,
// and a checkpoint no smaller than prior+messages ErrCompressionNotSmaller.
// Output without a summary block is requested once more, then yields
// ErrCompressionNoSummary; other failures come from the LLM call. Callers must treat failures exactly
// like /stop and leave session state as-is, except that NotSmaller,
// Truncated and NoSummary may be skipped harmlessly. A positive windowTokens keeps prompt
// and output within the context window.
func Compress(ctx context.Context, client *llm.Client, scope CompressScope, prior []Message, messages []CompressMessage, expectedLength, windowTokens int, around CompressContext) (Message, error) {
	limit := CheckpointLimit(prior, messages)
	appendix := userMessagesBlock(around.UserMessages)
	overhead := EstimateLength(frameCheckpoint("", appendix))
	if limit <= overhead {
		return Message{}, ErrCompressionNotSmaller
	}
	userPrompt := compressionPrompt(prior, messages, expectedLength, limit-overhead, around)

	systemPrompt := compressionSystemPrompt(scope)
	maxTokens := fitOutputTokens(max(maxOutputTokens(expectedLength), compressionMinOutputTokens), windowTokens, systemPrompt, userPrompt)
	var content string
	for attempt := 0; ; attempt++ {
		output, err := client.RawCall(ctx, systemPrompt, userPrompt, maxTokens)
		if err != nil {
			return Message{}, fmt.Errorf("transform: compress: llm call: %w", err)
		}
		if content, err = extractSummary(output); err == nil {
			break
		}
		if attempt > 0 || !errors.Is(err, ErrCompressionNoSummary) {
			return Message{}, err
		}
	}

	// This text is persisted in the compression row.
	content = strings.TrimSpace(SanitizeText(content))
	if content == "" {
		return Message{}, ErrCompressionEmpty
	}

	framed := frameCheckpoint(content, appendix)
	if EstimateLength(framed) >= limit {
		return Message{}, ErrCompressionNotSmaller
	}

	return Message{Role: "user", Content: framed}, nil
}

// CheckpointLimit returns the size, in estimated units, that a checkpoint
// replacing prior and messages must stay below.
func CheckpointLimit(prior []Message, messages []CompressMessage) int {
	limit := priorUnits(prior) + compressSourceUnits(messages)
	imageUnits := 0
	for _, m := range messages {
		imageUnits += m.ImageUnits
	}
	if imageUnits > 0 {
		// A useful checkpoint may exceed a nearly empty textual transcript,
		// but must still shrink the replaced visual context and stay bounded.
		limit = min(limit+imageUnits, max(limit, 512))
	}
	return limit
}

func frameCheckpoint(summary, appendix string) string {
	return checkpointPreamble + "\n\n" + summaryOpenTag + "\n" + summary + appendix + "\n" + summaryCloseTag
}

func userMessagesBlock(text string) string {
	if text = strings.TrimSpace(SanitizeText(text)); text == "" {
		return ""
	}
	return "\n\n" + userMessagesOpenTag + "\n" + text + "\n" + userMessagesCloseTag
}

// withoutUserMessages drops the copied user messages from a checkpoint that is
// about to be merged: the new checkpoint gets a fresh copy. Other text is
// returned unchanged.
func withoutUserMessages(checkpoint string) string {
	if !strings.HasPrefix(checkpoint, checkpointPreamble) {
		return checkpoint
	}
	start := strings.Index(checkpoint, "\n\n"+userMessagesOpenTag+"\n")
	end := strings.LastIndex(checkpoint, userMessagesCloseTag)
	if start < 0 || end < start {
		return checkpoint
	}
	return checkpoint[:start] + checkpoint[end+len(userMessagesCloseTag):]
}

// compressionPrompt renders the checkpoint request as a readable transcript.
// Raw content is used rather than JSON escaping so paths, commands, and
// newlines stay legible to the summarizer.
func compressionPrompt(prior []Message, messages []CompressMessage, expectedLength, maxLength int, around CompressContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Target length (estimated units, about two characters each): %d\n", expectedLength)
	fmt.Fprintf(&b, "Maximum length: %d. A longer summary is discarded.\n", max(maxLength, 1))
	if retained := around.RetainedMessages; retained > 0 {
		fmt.Fprintf(&b, "The %d newest messages of the conversation are not shown here. They stay in context, verbatim, right after your summary. Describe the work as it stood at the end of the messages below, and say that newer messages may already have moved it on.\n", retained)
	}
	if around.PartialUserMessages {
		b.WriteString("Only part of the user's messages fits after your summary: the oldest may be left out and long ones shortened. In section 6, record what the older and the long user messages asked for and every constraint they set.\n")
	}
	b.WriteString("\n")
	if len(prior) > 0 {
		b.WriteString("Prior checkpoint to merge:\n")
		for _, m := range prior {
			writeTranscriptMessage(&b, CompressMessage{Role: m.Role, Content: m.Content})
		}
	}
	if around.UncopiedMessages != "" {
		b.WriteString("Earlier user messages that will no longer be available verbatim:\n")
		b.WriteString(around.UncopiedMessages)
		b.WriteString("\n\n")
	}
	b.WriteString("Messages to compress:\n")
	for _, m := range messages {
		writeTranscriptMessage(&b, m)
	}
	b.WriteString(compressionReminder)
	return b.String()
}

// writeTranscriptMessage appends one role-tagged entry, including tool-call
// arguments and the call id that pairs a result with its request.
func writeTranscriptMessage(b *strings.Builder, m CompressMessage) {
	b.WriteString("[")
	b.WriteString(m.Role)
	if m.ToolCallID != "" {
		b.WriteString(" call_id=")
		b.WriteString(m.ToolCallID)
	}
	b.WriteString("]\n")
	b.WriteString(withoutUserMessages(m.Content))
	if m.ImageCount > 0 {
		fmt.Fprintf(b, "\n[%d image(s) omitted; pixels are unavailable to the summarizer. Preserve only facts established in the text.]", m.ImageCount)
	}
	if m.ToolCalls != "" {
		if m.Content != "" {
			b.WriteString("\n")
		}
		b.WriteString("tool_calls: ")
		b.WriteString(m.ToolCalls)
	}
	b.WriteString("\n\n")
}

func priorUnits(prior []Message) int {
	total := 0
	for _, m := range prior {
		total += EstimateLength(m.Content)
	}
	return total
}

func compressSourceUnits(messages []CompressMessage) int {
	total := 0
	for _, m := range messages {
		total += EstimateLength(m.Content) + EstimateLength(m.ToolCalls) + EstimateLength(m.Reasoning)
	}
	return total
}

// summarizeSystemPrompt instructs the model to condense fetched content into
// a compact digest that still preserves what a reader actually needs.
const summarizeSystemPrompt = `You summarize web page content into a concise ` +
	`digest that preserves the essential facts, key figures, names, dates, ` +
	`decisions and any directly relevant quotes. Respond with ONLY the summary ` +
	`text, in the same language as the source text. Do not include commentary, ` +
	`meta-notes, headings like "Summary:", or any text outside the summary.`

// Summarize condenses text (typically a fetched web page or a page of search
// results) into a shorter digest of at most maxOutputLen estimated units (see
// EstimateLength). It returns an error if the call fails or the model returns
// empty output; callers may fall back to returning the raw text.
func Summarize(ctx context.Context, client *llm.Client, text string, maxOutputLen int) (string, error) {
	userPrompt := fmt.Sprintf(
		"Target length (estimated units): %d\n\nText to summarize:\n%s",
		maxOutputLen, text,
	)

	content, err := client.RawCall(ctx, summarizeSystemPrompt, userPrompt, maxOutputTokens(maxOutputLen))
	if err != nil {
		return "", fmt.Errorf("transform: summarize: llm call: %w", err)
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return "", fmt.Errorf("transform: summarize: model returned empty output")
	}
	return content, nil
}

// sessionTitleSummarySystemPrompt drives the fixed session_summary plugin's
// side call for titles and summaries.
const sessionTitleSummarySystemPrompt = "You produce concise session titles and summaries."

// SessionTitleSummary asks the model to produce a session title and summary
// from the caller-built prompt, returning the raw two-line model output.
func SessionTitleSummary(ctx context.Context, client *llm.Client, prompt string, maxTokens int) (string, error) {
	return raw(ctx, client, "session title/summary", sessionTitleSummarySystemPrompt, prompt, maxTokens)
}

// suggestOptionsSystemPrompt drives the fixed options plugin's suggestion
// call.
const suggestOptionsSystemPrompt = "You suggest brief next-message options for a chat user."

// SuggestOptions asks the model to suggest next-message options from the
// caller-built prompt, returning the raw model output (a JSON array of
// strings).
func SuggestOptions(ctx context.Context, client *llm.Client, prompt string, maxTokens int) (string, error) {
	return raw(ctx, client, "suggest options", suggestOptionsSystemPrompt, prompt, maxTokens)
}

// storylineStatusSystemPrompt drives the fixed storyline_status plugin's
// status-line update call.
const storylineStatusSystemPrompt = "You track and update a compact status line for an ongoing storyline."

// StorylineStatus asks the model to produce the updated one-line status from
// the caller-built prompt, returning the raw trimmed model output.
func StorylineStatus(ctx context.Context, client *llm.Client, prompt string, maxTokens int) (string, error) {
	return raw(ctx, client, "storyline status", storylineStatusSystemPrompt, prompt, maxTokens)
}

// searchResultsSystemPrompt instructs the model to condense a ranked list of
// search results into a compact digest that keeps every result's URL.
const searchResultsSystemPrompt = `You condense a ranked list of web search results ` +
	`into a compact digest. Keep every result in order, preserving its URL and ` +
	`a one-line gist of its title and snippet; drop only redundant or empty ` +
	`snippets. Respond with ONLY the digest, in the same language as the ` +
	`results. Do not include commentary or any text outside the digest.`

// SummarizeSearchResults condenses a rendered ranked list of search results
// into a digest of at most maxOutputLen estimated units, preserving every
// result's URL. Callers may fall back to the raw rendered list on error.
func SummarizeSearchResults(ctx context.Context, client *llm.Client, rendered string, maxOutputLen int) (string, error) {
	userPrompt := fmt.Sprintf(
		"Target length (estimated units): %d\n\nSearch results:\n%s",
		maxOutputLen, rendered,
	)

	content, err := client.RawCall(ctx, searchResultsSystemPrompt, userPrompt, maxOutputTokens(maxOutputLen))
	if err != nil {
		return "", fmt.Errorf("transform: summarize search results: llm call: %w", err)
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return "", fmt.Errorf("transform: summarize search results: model returned empty output")
	}
	return content, nil
}

// raw is the shared single-shot call path: it names the transform for error
// context and trims the model output.
func raw(ctx context.Context, client *llm.Client, name, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	content, err := client.RawCall(ctx, systemPrompt, userPrompt, maxTokens)
	if err != nil {
		return "", fmt.Errorf("transform: %s: llm call: %w", name, err)
	}
	return strings.TrimSpace(content), nil
}

// maxOutputTokens bounds the response so the model isn't cut off mid-output,
// while still capping runaway responses that could consume the context the
// transform is trying to free up.
func maxOutputTokens(expectedLength int) int {
	// Generous headroom over the target so the model isn't cut off
	// mid-output; still bounded so a runaway response can't consume the
	// whole context budget it's trying to free up.
	const headroomMultiplier = 3
	const minTokens = 512
	tokens := expectedLength * headroomMultiplier
	if tokens < minTokens {
		return minTokens
	}
	return tokens
}

// fitOutputTokens lowers requested to what the prompts leave free in the
// context window, since providers reject input plus output above it. The
// margin covers framing and the error of EstimateLength. No window means no
// limit.
func fitOutputTokens(requested, windowTokens int, prompts ...string) int {
	const minTokens = 512
	if windowTokens <= 0 {
		return requested
	}
	room := windowTokens - windowTokens/20
	for _, prompt := range prompts {
		room -= EstimateLength(prompt)
	}
	return min(requested, max(room, minTokens))
}
