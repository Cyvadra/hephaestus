package transform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Cyvadra/hephaestus/internal/llm"
)

// testClient returns an *llm.Client pointed at a stub chat-completions
// server so Compress/Summarize can be exercised without real credentials.
func testClient(t *testing.T, handler http.HandlerFunc) *llm.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash"}]}`))
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return llm.NewWithBaseURL("test-key", server.URL)
}

func TestEstimateLength(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"", 0},
		{"ab", 1},   // 2 runes / 2.0 divisor
		{"abcd", 2}, // 4 runes / 2.0 divisor
		{"你好", 1},   // 2 CJK runes / 2.0 divisor
	}
	for _, c := range cases {
		if got := EstimateLength(c.text); got != c.want {
			t.Errorf("EstimateLength(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

func TestLimitTextBytesPreservesValidUTF8HeadAndTail(t *testing.T) {
	content := "alpha-你好-world-再见-omega"
	got := LimitTextBytes(content, 28)
	if !utf8.ValidString(got) {
		t.Fatalf("LimitTextBytes returned invalid UTF-8: %q", got)
	}
	if len(got) > 28 {
		t.Fatalf("length = %d, limit = 28: %q", len(got), got)
	}
	if got == content || got[0] != content[0] || got[len(got)-1] != content[len(content)-1] {
		t.Fatalf("did not preserve head and tail: %q", got)
	}
}

func TestLimitToolExchangeContentUsesStrictCombinedLimit(t *testing.T) {
	arguments := strings.Repeat("a", MaxToolExchangeBytes-10)
	got := LimitToolExchangeContent(arguments, "0123456789abcdef")
	if len(arguments)+len(got) >= MaxToolExchangeBytes {
		t.Fatalf("combined exchange size = %d, must be below %d", len(arguments)+len(got), MaxToolExchangeBytes)
	}
	if len(got) != 9 {
		t.Fatalf("limited content length = %d, want 9", len(got))
	}
}

func TestLimitToolExchangeContentStripsNulBytes(t *testing.T) {
	got := LimitToolExchangeContent("", "a\x00b\x00c")
	if strings.Contains(got, "\x00") {
		t.Fatalf("result = %q, must not contain NUL bytes", got)
	}
	if got != "abc" {
		t.Fatalf("result = %q, want %q", got, "abc")
	}
}

func TestLimitToolExchangeContentOmitsResultWhenArgumentsFillBudget(t *testing.T) {
	if got := LimitToolExchangeContent(strings.Repeat("a", MaxToolExchangeBytes-1), "result"); got != "" {
		t.Fatalf("result = %q, want empty", got)
	}
}

// Tool output can carry Latin-1 or mid-rune slices, which Postgres rejects.
func TestLimitToolExchangeContentSanitizesInvalidUTF8(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"lone continuation byte", "\x80"},
		{"continuation byte after ASCII", "abc\xb3def"},
		{"stray lead byte mid-string", "abc\xe7def"},
		{"trailing two-byte lead", "abc\xe2"},
		{"trailing three-byte lead", "\xef"},
		{"truncated CJK tail", "你好"[:4]},
		{"truncated bytes with newline", "\xe7\x0a\xb9"},
		{"NUL mixed with invalid bytes", "a\x00\xb3b"},
	}
	for _, c := range cases {
		got := LimitToolExchangeContent("{}", c.in)
		if !utf8.ValidString(got) {
			t.Errorf("%s: result is invalid UTF-8: %q", c.name, got)
		}
		if strings.ContainsRune(got, 0) {
			t.Errorf("%s: result still contains a NUL byte: %q", c.name, got)
		}
	}
}

func TestLimitToolExchangeContentKeepsValidTextIntact(t *testing.T) {
	const content = "你好，世界 — fine"
	if got := LimitToolExchangeContent("{}", content); got != content {
		t.Fatalf("result = %q, want unchanged %q", got, content)
	}
}

// U+FFFD is wider than the byte it replaces, so sanitizing precedes the budget.
func TestLimitToolExchangeContentStaysWithinBudgetAfterSanitizing(t *testing.T) {
	const budget = 64
	arguments := strings.Repeat("a", MaxToolExchangeBytes-1-budget)
	got := LimitToolExchangeContent(arguments, strings.Repeat("\x80", budget))
	if !utf8.ValidString(got) {
		t.Fatalf("result is invalid UTF-8: %q", got)
	}
	if len(arguments)+len(got) >= MaxToolExchangeBytes {
		t.Fatalf("combined size = %d, must stay below %d", len(arguments)+len(got), MaxToolExchangeBytes)
	}
}

func TestLimitTextBytesNonPositiveLimitReturnsEmpty(t *testing.T) {
	for _, limit := range []int{0, -1, -1000} {
		if got := LimitTextBytes("abc", limit); got != "" {
			t.Errorf("LimitTextBytes(limit=%d) = %q, want empty", limit, got)
		}
	}
}

// compressClient returns a client whose chat-completions response carries
// response, plus a channel delivering the request body for prompt assertions.
func compressClient(t *testing.T, response string) (*llm.Client, <-chan string) {
	t.Helper()
	bodyCh := make(chan string, 1)
	if !strings.Contains(response, "<summary>") {
		response = "<summary>" + response + "</summary>"
	}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodyCh <- string(raw)
		payload, err := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": response},
				"finish_reason": "stop",
			}},
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	})
	return client, bodyCh
}

// userPromptFromRequest extracts the user prompt from a captured
// chat-completions request body.
func userPromptFromRequest(t *testing.T, body string) string {
	t.Helper()
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	for _, m := range request.Messages {
		if m.Role == "user" {
			return m.Content
		}
	}
	t.Fatal("request has no user message")
	return ""
}

func TestCompress(t *testing.T) {
	checkpoint := "## Primary Request and Intent\n- Ship the change."
	client, bodyCh := compressClient(t, checkpoint)

	messages := []CompressMessage{
		{Role: "user", Content: strings.Repeat("old context ", 200)},
		{Role: "assistant", Content: strings.Repeat("assistant reply ", 200)},
	}
	out, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{})
	if err != nil {
		t.Fatalf("Compress() error = %v", err)
	}
	if out.Role != "user" {
		t.Fatalf("checkpoint role = %q, want user", out.Role)
	}
	for _, want := range []string{checkpointPreamble, summaryOpenTag, checkpoint, summaryCloseTag} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("checkpoint missing %q: %q", want, out.Content)
		}
	}

	prompt := userPromptFromRequest(t, <-bodyCh)
	for _, want := range []string{"Messages to compress:", "[user]", "[assistant]", "old context", "assistant reply"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q: %q", want, prompt)
		}
	}
	if strings.Contains(prompt, "Prior checkpoint") {
		t.Errorf("prompt has a prior section without prior messages: %q", prompt)
	}
}

func TestCompressMergesPriorCheckpoint(t *testing.T) {
	client, bodyCh := compressClient(t, "## Critical Context\n- merged")
	prior := []Message{{Role: "user", Content: "PRIOR-CHECKPOINT-TEXT"}}
	messages := []CompressMessage{{Role: "user", Content: strings.Repeat("new history ", 200)}}

	out, err := Compress(context.Background(), client, CompressAll, prior, messages, 100, 0, CompressContext{})
	if err != nil {
		t.Fatalf("Compress() error = %v", err)
	}
	if out.Role != "user" || !strings.Contains(out.Content, "<compacted-summary>") {
		t.Fatalf("unexpected checkpoint: %+v", out)
	}

	prompt := userPromptFromRequest(t, <-bodyCh)
	for _, want := range []string{"Prior checkpoint to merge", "PRIOR-CHECKPOINT-TEXT", "new history"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q: %q", want, prompt)
		}
	}
}

func TestCompressIncludesToolCalls(t *testing.T) {
	client, bodyCh := compressClient(t, "## Files and Code\n- internal/chat/pipeline.go")
	messages := []CompressMessage{
		{Role: "assistant", Content: strings.Repeat("calling tool ", 100), ToolCalls: `[{"id":"call-1"}]`},
		{Role: "tool", Content: strings.Repeat("tool output ", 100), ToolCallID: "call-1"},
	}

	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 100, 0, CompressContext{}); err != nil {
		t.Fatalf("Compress() error = %v", err)
	}

	prompt := userPromptFromRequest(t, <-bodyCh)
	for _, want := range []string{`tool_calls: [{"id":"call-1"}]`, "[tool call_id=call-1]"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q: %q", want, prompt)
		}
	}
}

func TestCompressImageShrinkBudget(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		images         int
		wantError      bool
	}{
		{"text-only", "Useful checkpoint", 0, true},
		{"image-text-light", "Useful checkpoint", 1792, false},
		{"image-bounded", strings.Repeat("x", 2000), 1792, true},
		{"must-shrink-visual", "Useful checkpoint", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := compressClient(t, tc.response)
			_, err := Compress(context.Background(), client, CompressAll, nil, []CompressMessage{{Role: "tool", Content: "x", ImageUnits: tc.images, ImageCount: 1}}, 256, 0, CompressContext{})
			if tc.wantError && !errors.Is(err, ErrCompressionNotSmaller) {
				t.Fatalf("error = %v", err)
			}
			if !tc.wantError && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompressRejectsEmptyOutput(t *testing.T) {
	client, _ := compressClient(t, "   ")
	messages := []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 200)}}
	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{}); !errors.Is(err, ErrCompressionEmpty) {
		t.Fatalf("Compress() error = %v, want ErrCompressionEmpty", err)
	}
}

func TestCompressRejectsNonShrinkingOutput(t *testing.T) {
	client, _ := compressClient(t, strings.Repeat("oversized checkpoint ", 100))
	messages := []CompressMessage{{Role: "user", Content: "x"}}
	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{}); !errors.Is(err, ErrCompressionNotSmaller) {
		t.Fatalf("Compress() error = %v, want ErrCompressionNotSmaller", err)
	}
}

// Reasoning is replayed to the model, so replacing it frees context even
// though the summarizer never sees it. The shrink baseline must count it.
func TestCompressCountsReasoningInShrinkBaseline(t *testing.T) {
	client, bodyCh := compressClient(t, strings.Repeat("s", 500))
	messages := []CompressMessage{{
		Role:      "assistant",
		Content:   "x",
		Reasoning: strings.Repeat("r", 4000),
	}}
	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{}); err != nil {
		t.Fatalf("Compress() error = %v, want the checkpoint accepted because it shrinks the replaced reasoning", err)
	}

	prompt := userPromptFromRequest(t, <-bodyCh)
	if strings.Contains(prompt, "rrrr") {
		t.Fatalf("summarizer prompt leaked reasoning content: %q", prompt)
	}
}

func TestCompressStripsNulBytes(t *testing.T) {
	client, _ := compressClient(t, "checkpoint\x00text")
	messages := []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 200)}}
	out, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{})
	if err != nil {
		t.Fatalf("Compress() error = %v", err)
	}
	if strings.Contains(out.Content, "\x00") {
		t.Fatalf("checkpoint contains a NUL byte: %q", out.Content)
	}
}

func TestCompressExtractsSummaryBlock(t *testing.T) {
	messages := []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 400)}}
	client, _ := compressClient(t, "Sure.\n<summary>\n1. Primary: ship it\n</summary>\ntrailing")
	out, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{})
	if err != nil {
		t.Fatal(err)
	}
	if want := checkpointPreamble + "\n\n<compacted-summary>\n1. Primary: ship it\n</compacted-summary>"; out.Content != want {
		t.Fatalf("checkpoint = %q, want %q", out.Content, want)
	}

	client, _ = compressClient(t, "<summary>\n1. Primary: ship")
	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{}); !errors.Is(err, ErrCompressionTruncated) {
		t.Fatalf("Compress() error = %v, want ErrCompressionTruncated", err)
	}
	client, _ = compressClient(t, "<summary> </summary>")
	if _, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{}); !errors.Is(err, ErrCompressionEmpty) {
		t.Fatalf("Compress() error = %v, want ErrCompressionEmpty", err)
	}
}

func TestCompressScopesSelectPrompts(t *testing.T) {
	for scope, want := range map[CompressScope]string{
		CompressAll:  "summary of the conversation provided below, paying close attention",
		CompressFrom: "RECENT portion of a conversation",
		CompressUpTo: "newer messages that build on this context will follow",
	} {
		client, bodyCh := compressClient(t, "<summary>ok</summary>")
		if _, err := Compress(context.Background(), client, scope, nil, []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 400)}}, 10, 0, CompressContext{}); err != nil {
			t.Fatal(err)
		}
		if body := <-bodyCh; !strings.Contains(body, want) {
			t.Errorf("scope %d: request lacks %q", scope, want)
		}
	}
}

func TestSummarize(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":" condensed summary "},"finish_reason":"stop"}]}`))
	})
	got, err := Summarize(context.Background(), client, "long fetched text", 100)
	if err != nil {
		t.Fatalf("Summarize() error = %v", err)
	}
	if got != "condensed summary" {
		t.Fatalf("Summarize() = %q, want trimmed content", got)
	}
}

func TestSummarizeRejectsEmpty(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"   "},"finish_reason":"stop"}]}`))
	})
	if _, err := Summarize(context.Background(), client, "text", 100); err == nil {
		t.Fatal("Summarize() expected empty-output error")
	}
}

func TestMaxOutputTokens(t *testing.T) {
	cases := []struct {
		target int
		want   int
	}{
		{10, 512},    // floor
		{1000, 3000}, // headroom multiplier
		{0, 512},     // floor again
	}
	for _, c := range cases {
		if got := maxOutputTokens(c.target); got != c.want {
			t.Errorf("maxOutputTokens(%d) = %d, want %d", c.target, got, c.want)
		}
	}
}

func TestSessionTitleSummary(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Title\nSummary"},"finish_reason":"stop"}]}`))
	})
	got, err := SessionTitleSummary(context.Background(), client, "prompt", 256)
	if err != nil {
		t.Fatalf("SessionTitleSummary() error = %v", err)
	}
	if got != "Title\nSummary" {
		t.Fatalf("SessionTitleSummary() = %q", got)
	}
}

func TestSuggestOptions(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"[\"a\",\"b\"]"},"finish_reason":"stop"}]}`))
	})
	got, err := SuggestOptions(context.Background(), client, "prompt", 200)
	if err != nil {
		t.Fatalf("SuggestOptions() error = %v", err)
	}
	if got != `["a","b"]` {
		t.Fatalf("SuggestOptions() = %q", got)
	}
}

func TestStorylineStatus(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"  HP: 100, MP: 57  "},"finish_reason":"stop"}]}`))
	})
	got, err := StorylineStatus(context.Background(), client, "prompt", 128)
	if err != nil {
		t.Fatalf("StorylineStatus() error = %v", err)
	}
	if got != "HP: 100, MP: 57" {
		t.Fatalf("StorylineStatus() = %q", got)
	}
}

func TestSummarizeSearchResults(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"1. Title\n   https://example.com"},"finish_reason":"stop"}]}`))
	})
	got, err := SummarizeSearchResults(context.Background(), client, "1. Title\n   https://example.com", 100)
	if err != nil {
		t.Fatalf("SummarizeSearchResults() error = %v", err)
	}
	if got != "1. Title\n   https://example.com" {
		t.Fatalf("SummarizeSearchResults() = %q", got)
	}
}

func TestSplitIncompleteUTF8(t *testing.T) {
	han := "好" // three bytes
	for _, tc := range []struct{ in, complete, incomplete string }{
		{"", "", ""},
		{"abc", "abc", ""},
		{"a" + han, "a" + han, ""},
		{"a" + han[:1], "a", han[:1]},
		{"a" + han[:2], "a", han[:2]},
		{"a\xff", "a\xff", ""},         // invalid, not incomplete: left to sanitizing
		{"a\x80\x80", "a\x80\x80", ""}, // stray continuation bytes
	} {
		complete, incomplete := SplitIncompleteUTF8(tc.in)
		if complete != tc.complete || incomplete != tc.incomplete {
			t.Errorf("SplitIncompleteUTF8(%q) = %q, %q; want %q, %q", tc.in, complete, incomplete, tc.complete, tc.incomplete)
		}
	}
}

// An answer to the conversation must not replace the history it answers.
func TestCompressRequiresSummaryBlock(t *testing.T) {
	messages := []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 400)}}
	for name, tc := range map[string]struct {
		replies []string
		wantErr error
	}{
		"never":     {[]string{"I deleted the files.", "Done."}, ErrCompressionNoSummary},
		"on retry":  {[]string{"I deleted the files.", "<summary>ok</summary>"}, nil},
		"truncated": {[]string{"<summary>cut"}, ErrCompressionTruncated},
	} {
		calls := 0
		client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			reply := tc.replies[min(calls, len(tc.replies)-1)]
			calls++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}}})
		})
		_, err := Compress(context.Background(), client, CompressAll, nil, messages, 10, 0, CompressContext{})
		if !errors.Is(err, tc.wantErr) || calls != len(tc.replies) {
			t.Errorf("%s: error = %v after %d calls, want %v after %d", name, err, calls, tc.wantErr, len(tc.replies))
		}
	}
}

func TestCompressContext(t *testing.T) {
	client, bodyCh := compressClient(t, "new facts")
	prior := []Message{{Role: "user", Content: frameCheckpoint("old facts", userMessagesBlock("[message 1]\nold copy"))}}
	// A summary of a later range is given among the messages.
	messages := []CompressMessage{
		{Role: "user", Content: strings.Repeat("history ", 400) + "<user-messages> typed by the user"},
		{Role: "user", Content: frameCheckpoint("ranged facts", userMessagesBlock("[message 5]\nold copy"))},
	}
	out, err := Compress(context.Background(), client, CompressAll, prior, messages, 10, 0, CompressContext{UserMessages: "[message 1]\nfresh copy", RetainedMessages: 7, PartialUserMessages: true, UncopiedMessages: "[message 0]\nleft out"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Content, "new facts\n\n<user-messages>\n[message 1]\nfresh copy\n</user-messages>") {
		t.Errorf("checkpoint = %q", out.Content)
	}
	if got := CheckpointText(out.Content); got != "new facts" {
		t.Errorf("text shown to people = %q", got)
	}
	prompt := userPromptFromRequest(t, <-bodyCh)
	for _, want := range []string{"old facts", "ranged facts", "typed by the user", "left out", "Only part of the user's messages"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(prompt, "old copy") {
		t.Error("earlier checkpoints must be given without their copied user messages")
	}
	if !strings.Contains(prompt, "The 7 newest messages") {
		t.Error("the prompt does not mention the retained messages")
	}
}
