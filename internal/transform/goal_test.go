package transform

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEvaluateGoal(t *testing.T) {
	client, bodyCh := compressClient(t, "```json\n{\"parts\":[],\"failing\":\"none\",\"ok\":false,\"reason\":\" tests fail \",\"impossible\":true,\"unfinished\":true}\n```")
	got, err := EvaluateGoal(context.Background(), client, []CompressMessage{{Role: "assistant", Content: "ran tests"}}, true, "tests pass", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := (GoalVerdict{Reason: "tests fail", Impossible: true}); got != want {
		t.Fatalf("verdict = %+v, want %+v", got, want)
	}
	prompt := userPromptFromRequest(t, <-bodyCh)
	for _, want := range []string{"[older messages omitted]", "ran tests", "goal was set: 3.", "Condition: tests pass"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestParseGoalVerdictRejectsUnusableOutput(t *testing.T) {
	for _, content := range []string{"", "yes", `{"reason":"x"}`, `{"ok":`, `{"ok":"maybe"}`} {
		if _, err := parseGoalVerdict(content); !errors.Is(err, ErrGoalVerdict) {
			t.Errorf("%q: error = %v", content, err)
		}
	}
}

func requestedMaxTokens(t *testing.T, body string) int {
	t.Helper()
	var request struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	return request.MaxTokens
}

func TestOutputLimitsFollowConditionAndWindow(t *testing.T) {
	evaluate := func(condition string, window int) int {
		client, bodyCh := compressClient(t, `{"ok":false}`)
		if _, err := EvaluateGoal(context.Background(), client, nil, false, condition, 0, window); err != nil {
			t.Fatal(err)
		}
		return requestedMaxTokens(t, <-bodyCh)
	}
	long := strings.Repeat("a check; ", 400)
	if short, scaled := evaluate("x", 0), evaluate(long, 0); short != 4096 || scaled < 10_000 {
		t.Fatalf("limits = %d and %d, want 4096 and room for every part", short, scaled)
	}
	if limited := evaluate(long, 8000); limited >= 8000 || limited < 512 {
		t.Fatalf("limit in an 8000-token window = %d", limited)
	}

	history := []CompressMessage{{Role: "user", Content: strings.Repeat("history ", 5000)}} // 20000 units
	for _, tc := range []struct{ window, atMost int }{{0, 20_000}, {25_000, 5_000}, {1000, 512}} {
		client, bodyCh := compressClient(t, "<summary>short</summary>")
		if _, err := Compress(context.Background(), client, CompressAll, nil, history, 6000, tc.window, CompressContext{}); err != nil {
			t.Fatal(err)
		}
		if got := requestedMaxTokens(t, <-bodyCh); got > tc.atMost || got < 512 || (tc.window == 0 && got != 18_000) {
			t.Errorf("window %d: max_tokens = %d, want at most %d", tc.window, got, tc.atMost)
		}
	}
}
