package chat

import (
	"fmt"
	"strings"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/agent"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/transform"
)

const (
	// userMessagesMaxUnits caps the user messages copied into a checkpoint.
	// userMessagesWindowShare and userMessagesSpanShare lower the cap for small
	// windows and for spans that are mostly user text, which must still shrink.
	userMessagesMaxUnits    = 20_000
	userMessagesWindowShare = 20
	userMessagesSpanShare   = 4
	// userMessageMaxBytes and userMessageMinBytes bound one copied message.
	userMessageMaxBytes = 12_000
	userMessageMinBytes = 300
)

type userMessage struct {
	id       uint
	steering bool
	text     string
}

// userMessagesIn returns what the user wrote in span, oldest first. That
// includes instructions sent during a run, which are stored in tool results,
// but not the user-role messages that the platform generates.
func userMessagesIn(span []store.ChatMessage) []userMessage {
	var out []userMessage
	for _, m := range span {
		switch m.Role {
		case ds4.RoleUser:
			if text := strings.TrimSpace(m.Content); text != "" && !agent.IsGeneratedUserMessage(text) {
				out = append(out, userMessage{id: m.ID, text: text})
			}
		case ds4.RoleTool:
			for _, text := range m.Steering {
				if text = strings.TrimSpace(text); text != "" {
					out = append(out, userMessage{id: m.ID, steering: true, text: text})
				}
			}
		}
	}
	return out
}

// copyUserMessages sets the user messages of span that a checkpoint carries,
// given the history it replaces. The model writing a summary drops some of
// them, more with every compaction, so they are copied from the stored history
// each time. Those that do not fit are left to the summary: when the model
// would not see one in input, because an earlier checkpoint covers it, its text
// is passed along.
func copyUserMessages(span []store.ChatMessage, prior []transform.Message, input []transform.CompressMessage, windowTokens int) transform.CompressContext {
	messages := userMessagesIn(span)
	if len(messages) == 0 {
		return transform.CompressContext{}
	}
	budget := userMessagesMaxUnits
	if windowTokens > 0 {
		budget = min(budget, windowTokens/userMessagesWindowShare)
	}
	entries, whole := fitUserMessages(messages, min(budget, transform.CheckpointLimit(prior, input)/userMessagesSpanShare))
	around := transform.CompressContext{UserMessages: strings.Join(entries, "\n\n")}

	inInput := make(map[string]bool, len(input))
	for _, m := range input {
		inInput[m.Role+"\n"+m.Content] = true
	}
	shown := make(map[uint]bool, len(span))
	for _, m := range span {
		shown[m.ID] = inInput[m.Role+"\n"+m.Content]
	}
	var hidden []userMessage
	for i, m := range messages {
		if whole[i] {
			continue
		}
		around.PartialUserMessages = true
		if !shown[m.id] {
			hidden = append(hidden, m)
		}
	}
	if len(hidden) > 0 {
		entries, _ := fitUserMessages(hidden, budget)
		around.UncopiedMessages = strings.Join(entries, "\n\n")
	}
	return around
}

// fitUserMessages renders messages within budget and reports which of them are
// included whole. Long messages are shortened first; the oldest are left out
// only when that is not enough.
func fitUserMessages(messages []userMessage, budget int) (entries []string, whole []bool) {
	for limit := userMessageMaxBytes; ; limit = max(limit/2, userMessageMinBytes) {
		entries = make([]string, len(messages))
		whole = make([]bool, len(messages))
		total := 0
		for i, m := range messages {
			entries[i] = renderUserMessage(m, limit)
			whole[i] = len(m.text) <= limit
			total += transform.EstimateLength(entries[i])
		}
		if total > budget && limit > userMessageMinBytes {
			continue
		}
		omitted := 0
		for ; total > budget && omitted < len(entries); omitted++ {
			total -= transform.EstimateLength(entries[omitted])
			whole[omitted] = false
		}
		if omitted == len(entries) {
			return nil, whole
		}
		if omitted > 0 {
			entries[omitted-1] = fmt.Sprintf("[%d earlier user message(s) omitted for length]", omitted)
			entries = entries[omitted-1:]
		}
		return entries, whole
	}
}

func renderUserMessage(m userMessage, limit int) string {
	label := fmt.Sprintf("message %d", m.id)
	if m.steering {
		label += ", sent while the assistant was working"
	}
	text := m.text
	if len(text) > limit {
		text = transform.LimitTextBytes(text, limit)
		label += ", shortened"
	}
	return "[" + label + "]\n" + text
}
