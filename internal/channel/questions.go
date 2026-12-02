package channel

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/Cyvadra/hephaestus/internal/interaction"
)

var numberedQuestionLine = regexp.MustCompile(`^(?:[Qq]\s*)?(\d+)\s*[:：.、)\-]\s*(.+)$`)

func formatQuestionsPrompt(questions []interaction.Question) string {
	if len(questions) == 0 {
		return ""
	}
	var b strings.Builder
	if len(questions) == 1 {
		q := questions[0]
		b.WriteString(q.Prompt)
		if q.MultiSelect {
			b.WriteString(" (multi-select)")
		}
		for i, opt := range q.Options {
			fmt.Fprintf(&b, "\n%d. %s", i+1, opt.Title)
			if opt.Description != "" {
				b.WriteString(" — " + opt.Description)
			}
		}
		if q.MultiSelect {
			b.WriteString("\n\nReply with option numbers (e.g. 1, 2) or your own answer. Send /stop to cancel.")
		} else {
			b.WriteString("\n\nReply with an option number (e.g. 1) or your own answer. Send /stop to cancel.")
		}
		return b.String()
	}

	for qi, q := range questions {
		if qi > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Q%d. %s", qi+1, q.Prompt)
		if q.MultiSelect {
			b.WriteString(" (multi-select)")
		}
		for oi, opt := range q.Options {
			fmt.Fprintf(&b, "\n  %d. %s", oi+1, opt.Title)
			if opt.Description != "" {
				b.WriteString(" — " + opt.Description)
			}
		}
	}
	b.WriteString("\n\nReply with one line per question (or \"1: ...\"), using option numbers or your own answer. Send /stop to cancel.")
	return b.String()
}

func parseQuestionAnswers(questions []interaction.Question, reply string) []interaction.Answer {
	trimmed := strings.TrimSpace(reply)
	if len(questions) == 0 {
		return nil
	}
	if len(questions) == 1 {
		return []interaction.Answer{parseSingleAnswer(questions[0], trimmed)}
	}

	lines := nonEmptyLines(trimmed)
	answers := make([]interaction.Answer, len(questions))
	filled := make([]bool, len(questions))

	// Try explicit numbered prefixes (e.g. "1: ...", "Q1. ...").
	matchedPrefixed := false
	for _, line := range lines {
		m := numberedQuestionLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		idx, err := strconv.Atoi(m[1])
		if err != nil || idx < 1 || idx > len(questions) {
			continue
		}
		answers[idx-1] = parseSingleAnswer(questions[idx-1], m[2])
		filled[idx-1] = true
		matchedPrefixed = true
	}

	// If no numbered prefixes matched and line count matches question count, map 1-to-1.
	if !matchedPrefixed && len(lines) == len(questions) {
		for i, q := range questions {
			answers[i] = parseSingleAnswer(q, lines[i])
			filled[i] = true
		}
	}

	// A reply that numbers some questions but skips others is incomplete,
	// not free-form: return nil so validation fails and the user is asked
	// again, instead of feeding the raw reply to the skipped questions.
	if matchedPrefixed {
		for i := range questions {
			if !filled[i] {
				return nil
			}
		}
	}

	// Fallback for an unstructured reply: give every question the full text.
	for i, q := range questions {
		if !filled[i] {
			answers[i] = interaction.Answer{
				QuestionID: q.ID,
				CustomText: trimmed,
			}
		}
	}
	return answers
}

func parseSingleAnswer(q interaction.Question, text string) interaction.Answer {
	trimmed := strings.TrimSpace(text)
	if ids, ok := parseOptionIndices(q, trimmed); ok {
		return interaction.Answer{
			QuestionID:        q.ID,
			SelectedOptionIDs: ids,
		}
	}
	for _, opt := range q.Options {
		if strings.EqualFold(trimmed, opt.ID) || strings.EqualFold(trimmed, opt.Title) {
			return interaction.Answer{
				QuestionID:        q.ID,
				SelectedOptionIDs: []string{opt.ID},
			}
		}
	}
	return interaction.Answer{
		QuestionID: q.ID,
		CustomText: trimmed,
	}
}

func parseOptionIndices(q interaction.Question, text string) ([]string, bool) {
	tokens := strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
	})
	if len(tokens) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(tokens))
	ids := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		idx, err := strconv.Atoi(tok)
		if err != nil || idx < 1 || idx > len(q.Options) {
			return nil, false
		}
		optID := q.Options[idx-1].ID
		if _, dup := seen[optID]; dup {
			continue
		}
		seen[optID] = struct{}{}
		ids = append(ids, optID)
	}
	if len(ids) > 1 && !q.MultiSelect {
		return nil, false
	}
	return ids, true
}

func nonEmptyLines(text string) []string {
	raw := strings.Split(text, "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}
