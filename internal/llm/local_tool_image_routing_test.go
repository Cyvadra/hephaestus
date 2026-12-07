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
	"sync/atomic"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
)

func TestLocalToolImagesPreserveModelAndBackend(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	imageBytes := buf.Bytes()
	payload, err := json.Marshal([]media.ToolImage{{Data: imageBytes, MIME: "image/png", Width: 2, Height: 3}})
	if err != nil {
		t.Fatal(err)
	}
	for _, stream := range []bool{false, true} {
		for _, history := range []bool{false, true} {
			name := map[bool]string{false: "call", true: "stream"}[stream] + "/" + map[bool]string{false: "immediate", true: "history"}[history]
			t.Run(name, func(t *testing.T) {
				var officialCalls atomic.Int32
				official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/models" {
						_, _ = io.WriteString(w, `{"data":[{"id":"deepseek-flash"}]}`)
						return
					}
					officialCalls.Add(1)
					http.Error(w, "unexpected official completion", http.StatusInternalServerError)
				}))
				defer official.Close()
				var localCalls atomic.Int32
				local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/models" {
						_, _ = io.WriteString(w, `{"data":[{"id":"local-vision"}]}`)
						return
					}
					localCalls.Add(1)
					if r.URL.Path != "/chat/completions" {
						t.Errorf("unexpected path %s", r.URL.Path)
					}
					if got := r.Header.Get("Authorization"); got != "Bearer local-key" {
						t.Errorf("authorization = %q", got)
					}
					body, readErr := io.ReadAll(r.Body)
					if readErr != nil {
						t.Error(readErr)
						return
					}
					var request struct {
						Model  string `json:"model"`
						Stream bool   `json:"stream"`
					}
					if err := json.Unmarshal(body, &request); err != nil {
						t.Error(err)
						return
					}
					if request.Model != "local-vision" || request.Stream != stream {
						t.Errorf("request model=%q stream=%t", request.Model, request.Stream)
					}
					if !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(imageBytes))) || !bytes.Contains(body, []byte("call-image")) {
						t.Error("tool image or association missing")
					}
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					} else {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
					}
				}))
				defer local.Close()
				client := NewWithLocalModel("official-key", local.URL, "local-key")
				client.ds4.WithBaseURL(official.URL)
				identity := registry.Identity{PreferredModel: "local-vision"}
				messages := []store.ChatMessage{{Role: "user", Content: "inspect"}, {Role: "assistant", ToolCalls: []byte(`[{"id":"call-image","type":"function","function":{"name":"view_image","arguments":"{}"}}]`)}, {Role: "tool", ToolCallID: "call-image", Content: "image", ToolImages: payload}}
				if history {
					messages = append(messages, store.ChatMessage{Role: "assistant", Content: "seen"}, store.ChatMessage{Role: "user", Content: "recall"})
				}
				if stream {
					_, err = client.CallStream(context.Background(), identity, messages, nil, func(StreamDelta) {})
				} else {
					_, err = client.Call(context.Background(), identity, messages, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := localCalls.Load(); got != 1 {
					t.Errorf("local completions = %d", got)
				}
				if got := officialCalls.Load(); got != 0 {
					t.Errorf("official completions = %d", got)
				}
			})
		}
	}
}
