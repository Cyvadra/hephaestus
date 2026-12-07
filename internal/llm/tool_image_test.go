package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
)

func TestToolImageTransportAndHistory(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	img := media.ToolImage{Data: b.Bytes(), MIME: "image/png", Width: 2, Height: 3}
	payload, _ := json.Marshal([]media.ToolImage{img})
	for _, anthropic := range []bool{false, true} {
		for _, later := range []bool{false, true} {
			t.Run(strings.Join([]string{map[bool]string{false: "chat", true: "anthropic"}[anthropic], map[bool]string{false: "immediate", true: "history"}[later]}, "/"), func(t *testing.T) {
				var body []byte
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/models" {
						_, _ = io.WriteString(w, `{"data":[{"id":"deepseek-flash"}]}`)
						return
					}
					body, _ = io.ReadAll(r.Body)
					if anthropic {
						_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"image-model","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
					} else {
						_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
					}
				}))
				defer server.Close()
				client := NewWithBaseURL("test", server.URL)
				identity := registry.Identity{}
				if anthropic {
					client.WithAnthropic(server.URL, "test", "", []string{"image-model"})
					identity.PreferredModel = "image-model"
				}
				messages := []store.ChatMessage{{Role: "user", Content: "inspect"}, {Role: "assistant", ToolCalls: []byte(`[{"id":"call-image","type":"function","function":{"name":"view_image","arguments":"{}"}},{"id":"call-text","type":"function","function":{"name":"echo","arguments":"{}"}}]`)}, {Role: "tool", ToolCallID: "call-image", Content: "image", ToolImages: payload}, {Role: "tool", ToolCallID: "call-text", Content: "text"}}
				if later {
					messages = append(messages, store.ChatMessage{Role: "assistant", Content: "seen"}, store.ChatMessage{Role: "user", Content: "recall"})
				}
				if _, err := client.Call(context.Background(), identity, messages, nil); err != nil {
					t.Fatal(err)
				}
				encoded := base64.StdEncoding.EncodeToString(img.Data)
				if !bytes.Contains(body, []byte(encoded)) || !bytes.Contains(body, []byte("image/png")) || bytes.Count(body, []byte(encoded)) != 1 {
					t.Fatal("missing or duplicated image on wire")
				}
				if !bytes.Contains(body, []byte("call-image")) {
					t.Fatal("tool association missing")
				}
				messages[2].ToolImages = []byte(`[{"data":"bad"}]`)
				if _, err := client.Call(context.Background(), identity, messages, nil); err != nil {
					t.Fatalf("malformed stored image must not fail the request: %v", err)
				}
				if !bytes.Contains(body, []byte("image omitted")) {
					t.Fatal("malformed stored image should be replaced with a note")
				}
				messages[2].ToolCallID = "orphan"
				if _, err := client.Call(context.Background(), identity, messages, nil); err != nil {
					t.Fatalf("orphan should be filtered: %v", err)
				}
			})
		}
	}
}
