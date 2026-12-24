package chatrun

import (
	"maps"

	"github.com/Cyvadra/hephaestus/internal/store"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Origin is the external chat a run belongs to, kept in its request.
type Origin struct {
	Channel string
	ChatID  string
}

const (
	requestChannel = "channel"
	requestChatID  = "chat_id"
)

// Request returns the request fields recording o together with text.
func (o Origin) Request(text string) map[string]any {
	return map[string]any{"text": text, requestChannel: o.Channel, requestChatID: o.ChatID}
}

// Relay wraps the execution of an automatic turn so that its output reaches
// the chat it originated from.
type Relay func(sessionID uint, origin Origin, execute Execute) Execute

// SetRelay registers the relay for automatic turns before serving.
func (s *Service) SetRelay(relay Relay) { s.relay = relay }

// automaticTurn reports whether a run starts without a new user request: goal
// continuations, completion deliveries, and leftover steering.
func automaticTurn(kind store.ChatRunKind, request map[string]any, sourceRunID uint) bool {
	return kind == store.ChatRunGoalContinue || kind == store.ChatRunSubagentResume ||
		sourceRunID != 0 || request["steering_fallback"] == true
}

// inheritOrigin copies the origin of the turn an automatic run follows. A turn
// started elsewhere, such as in the web UI, ends the chain, so its follow-ups
// stay out of the external chat.
func inheritOrigin(tx *gorm.DB, run *store.ChatRun) (Origin, bool, error) {
	var previous []store.ChatRun
	if err := tx.Select("id", "request").Where("session_id = ? AND kind <> ?", run.SessionID, store.ChatRunSummarize).
		Order("id desc").Limit(1).Find(&previous).Error; err != nil || len(previous) == 0 {
		return Origin{}, false, err
	}
	request := previous[0].Request.Data()
	channel, _ := request[requestChannel].(string)
	chatID, _ := request[requestChatID].(string)
	if channel == "" || chatID == "" {
		return Origin{}, false, nil
	}
	inherited := maps.Clone(run.Request.Data())
	if inherited == nil {
		inherited = map[string]any{}
	}
	inherited[requestChannel], inherited[requestChatID] = channel, chatID
	run.Request = datatypes.NewJSONType(inherited)
	return Origin{Channel: channel, ChatID: chatID}, true, nil
}
