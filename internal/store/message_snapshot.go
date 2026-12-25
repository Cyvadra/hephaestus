package store

import (
	"encoding/json"
	"gorm.io/datatypes"
)

// MessageSnapshot is internal replay serialization. Public ChatMessage JSON
// intentionally omits images and steering; durable seeds must opt into preserving them.
type MessageSnapshot struct {
	ChatMessage
	ToolImages datatypes.JSON `json:"tool_images,omitempty"`
	Steering   []string       `json:"steering,omitempty"`
}

func MarshalMessageSnapshot(messages []ChatMessage) ([]byte, error) {
	snapshots := make([]MessageSnapshot, len(messages))
	for i, m := range messages {
		snapshots[i] = MessageSnapshot{ChatMessage: m, ToolImages: m.ToolImages, Steering: m.Steering}
	}
	return json.Marshal(snapshots)
}
func UnmarshalMessageSnapshot(data []byte) ([]ChatMessage, error) {
	var snapshots []MessageSnapshot
	if err := json.Unmarshal(data, &snapshots); err != nil {
		return nil, err
	}
	messages := make([]ChatMessage, len(snapshots))
	for i, s := range snapshots {
		messages[i] = s.ChatMessage
		messages[i].ToolImages = s.ToolImages
		messages[i].Steering = s.Steering
	}
	return messages, nil
}
