package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/interaction"
	"github.com/gin-gonic/gin"
)

func TestPeerInteractionLocalManagerAndAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	m := interaction.NewManager()
	s := &Server{engine: gin.New(), peerToken: "secret"}
	s.SetPeerInteractions(m)
	s.registerPeerRoutes()
	call := func(method, token string, body any) *httptest.ResponseRecorder {
		var data bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&data).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "/internal/peer/sessions/7/interaction", &data)
		req.Header.Set(PeerTokenHeader, token)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		s.engine.ServeHTTP(out, req)
		return out
	}
	if out := call(http.MethodGet, "", nil); out.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", out.Code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ready := make(chan interaction.Request, 1)
	done := make(chan error, 1)
	go func() {
		done <- m.RequestPermission(interaction.WithReporter(ctx, func(e interaction.Event) { ready <- e.Request }), 7, "Run", "details")
	}()
	req := <-ready
	out := call(http.MethodGet, "secret", nil)
	var pending PeerPendingInteraction
	if err := json.Unmarshal(out.Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	if !pending.Pending || pending.Request.ID != req.ID {
		t.Fatalf("pending: %+v", pending)
	}
	if out := call(http.MethodPost, "secret", PeerInteractionRequest{Operation: "respond", Approved: true}); out.Code != http.StatusNoContent {
		t.Fatalf("respond: %d %s", out.Code, out.Body.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		op := "set"
		if enabled {
			op = "enable"
		}
		out := call(http.MethodPost, "secret", PeerInteractionRequest{Operation: op, Enabled: enabled})
		if out.Code != http.StatusNoContent || m.AutoApprove(7) != enabled {
			t.Fatalf("policy: %d", out.Code)
		}
	}
	out = call(http.MethodPost, "secret", PeerInteractionRequest{Operation: "respond"})
	var failure PeerError
	_ = json.Unmarshal(out.Body.Bytes(), &failure)
	if failure.Code != PeerErrInteractionNoPending {
		t.Fatalf("sentinel: %+v", failure)
	}
}
