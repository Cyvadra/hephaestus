package channel

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/Cyvadra/hephaestus/pkg/channels"
)

func sampleSingleQuestion(multi bool) []interaction.Question {
	return []interaction.Question{{
		ID:          "q1",
		Prompt:      "Choose a database",
		MultiSelect: multi,
		Options: []interaction.Option{
			{ID: "pg", Title: "PostgreSQL", Description: "Relational"},
			{ID: "sqlite", Title: "SQLite", Description: "Embedded"},
			{ID: "redis", Title: "Redis", Description: "In-memory"},
		},
	}}
}

func sampleMultiQuestions() []interaction.Question {
	return []interaction.Question{
		{
			ID:     "q1",
			Prompt: "Choose language",
			Options: []interaction.Option{
				{ID: "go", Title: "Go"},
				{ID: "ts", Title: "TypeScript"},
			},
		},
		{
			ID:          "q2",
			Prompt:      "Choose features",
			MultiSelect: true,
			Options: []interaction.Option{
				{ID: "auth", Title: "Auth"},
				{ID: "metrics", Title: "Metrics"},
				{ID: "tracing", Title: "Tracing"},
			},
		},
	}
}

func TestFormatQuestionsPrompt(t *testing.T) {
	single := formatQuestionsPrompt(sampleSingleQuestion(false))
	for _, want := range []string{"Choose a database", "1. PostgreSQL — Relational", "2. SQLite — Embedded", "3. Redis", "/stop"} {
		if !strings.Contains(single, want) {
			t.Fatalf("single prompt missing %q:\n%s", want, single)
		}
	}

	multi := formatQuestionsPrompt(sampleMultiQuestions())
	for _, want := range []string{"Q1. Choose language", "  1. Go", "Q2. Choose features (multi-select)", "  3. Tracing", "one line per question"} {
		if !strings.Contains(multi, want) {
			t.Fatalf("multi prompt missing %q:\n%s", want, multi)
		}
	}
}

func TestParseQuestionAnswersSingle(t *testing.T) {
	tests := []struct {
		name  string
		multi bool
		reply string
		want  interaction.Answer
	}{
		{
			name:  "single number",
			reply: "2",
			want:  interaction.Answer{QuestionID: "q1", SelectedOptionIDs: []string{"sqlite"}},
		},
		{
			name:  "multi-select comma and chinese comma",
			multi: true,
			reply: "1、3, 1",
			want:  interaction.Answer{QuestionID: "q1", SelectedOptionIDs: []string{"pg", "redis"}},
		},
		{
			name:  "multi-select space separated",
			multi: true,
			reply: "2 3",
			want:  interaction.Answer{QuestionID: "q1", SelectedOptionIDs: []string{"sqlite", "redis"}},
		},
		{
			name:  "multiple numbers on single-select falls back to custom text",
			multi: false,
			reply: "1, 2",
			want:  interaction.Answer{QuestionID: "q1", CustomText: "1, 2"},
		},
		{
			name:  "out of range number falls back to custom text",
			reply: "9",
			want:  interaction.Answer{QuestionID: "q1", CustomText: "9"},
		},
		{
			name:  "exact title match case-insensitive",
			reply: "postgresql",
			want:  interaction.Answer{QuestionID: "q1", SelectedOptionIDs: []string{"pg"}},
		},
		{
			name:  "exact id match",
			reply: "sqlite",
			want:  interaction.Answer{QuestionID: "q1", SelectedOptionIDs: []string{"sqlite"}},
		},
		{
			name:  "free text",
			reply: "Use MySQL instead",
			want:  interaction.Answer{QuestionID: "q1", CustomText: "Use MySQL instead"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseQuestionAnswers(sampleSingleQuestion(tc.multi), tc.reply)
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
				t.Fatalf("got %+v, want %+v", got, []interaction.Answer{tc.want})
			}
		})
	}
}

func TestParseQuestionAnswersMultiple(t *testing.T) {
	questions := sampleMultiQuestions()

	t.Run("line by line", func(t *testing.T) {
		got := parseQuestionAnswers(questions, "1\n1, 3")
		want := []interaction.Answer{
			{QuestionID: "q1", SelectedOptionIDs: []string{"go"}},
			{QuestionID: "q2", SelectedOptionIDs: []string{"auth", "tracing"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("numbered prefixes", func(t *testing.T) {
		got := parseQuestionAnswers(questions, "Q1: 2\n2. 1、2")
		want := []interaction.Answer{
			{QuestionID: "q1", SelectedOptionIDs: []string{"ts"}},
			{QuestionID: "q2", SelectedOptionIDs: []string{"auth", "metrics"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("partial numbered reply is rejected", func(t *testing.T) {
		if got := parseQuestionAnswers(questions, "1: 2"); got != nil {
			t.Fatalf("expected nil for incomplete numbered reply, got %+v", got)
		}
	})

	t.Run("single free-text fallback", func(t *testing.T) {
		got := parseQuestionAnswers(questions, "Go with auth and metrics please")
		want := []interaction.Answer{
			{QuestionID: "q1", CustomText: "Go with auth and metrics please"},
			{QuestionID: "q2", CustomText: "Go with auth and metrics please"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestHandleInboundResolvesPendingQuestions(t *testing.T) {
	interactions := interaction.NewManager()
	ch := &recordingChannel{name: "qq", sent: make(chan string, 4)}
	service := New(nil, nil, nil, nil, nil, nil, nil, interactions, ch)

	questions := sampleSingleQuestion(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	inbound := channels.InboundMessage{Channel: "qq", ChatID: "chat-1", Content: "start"}
	reqCtx := interaction.WithReporter(ctx, func(event interaction.Event) {
		if event.Type == interaction.EventAskQuestions {
			service.beginQuestions(ctx, ch, inbound, event.Request)
		}
	})

	type result struct {
		answers []interaction.Answer
		err     error
	}
	done := make(chan result, 1)
	go func() {
		answers, err := interactions.RequestQuestions(reqCtx, 7, questions)
		done <- result{answers: answers, err: err}
	}()

	select {
	case prompt := <-ch.sent:
		if !strings.Contains(prompt, "Choose a database") {
			t.Fatalf("unexpected prompt: %q", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for questions prompt")
	}

	// Blank message should not consume the pending question.
	service.handleInbound(ctx, channels.InboundMessage{Channel: "qq", ChatID: "chat-1", Content: "   "})

	// Real reply should resolve RequestQuestions.
	service.handleInbound(ctx, channels.InboundMessage{Channel: "qq", ChatID: "chat-1", Content: "1, 3"})

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("RequestQuestions error: %v", res.err)
		}
		want := []interaction.Answer{{QuestionID: "q1", SelectedOptionIDs: []string{"pg", "redis"}}}
		if !reflect.DeepEqual(res.answers, want) {
			t.Fatalf("answers = %+v, want %+v", res.answers, want)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RequestQuestions to unblock")
	}
}

func TestClearPendingAndStopClearsQuestions(t *testing.T) {
	service := New(nil, nil, nil, nil, nil, nil, nil, interaction.NewManager())
	key := bindingKey("qq", "chat-2")
	service.pending[key] = pendingInteraction{
		kind:      interaction.EventAskQuestions,
		sessionID: 9,
		requestID: 1,
		questions: sampleSingleQuestion(false),
	}

	service.clearPending(key, 99) // different session should not clear
	if _, ok := service.pending[key]; !ok {
		t.Fatal("clearPending cleared entry for different session")
	}

	service.clearPending(key, 9)
	if _, ok := service.pending[key]; ok {
		t.Fatal("clearPending did not clear entry for matching session")
	}
}
