package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func healthVersion(t *testing.T, client *http.Client, addr string) string {
	t.Helper()
	response, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer response.Body.Close()
	var body struct{ Version string }
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	return body.Version
}

func TestStopPublicHandsAddressToNewProcess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serve := func(version string, public net.Listener) *Server {
		srv := New(newAuthService(t), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		srv.SetVersion(version)
		control, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv.engine.GET("/slow", func(c *gin.Context) {
			time.Sleep(500 * time.Millisecond)
			c.String(http.StatusOK, version)
		})
		go func() { _ = srv.Serve(ctx, public, control) }()
		return srv
	}

	oldListener, err := ListenShared("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("ListenShared old: %v", err)
	}
	addr := oldListener.Addr().String()
	old := serve("old", oldListener)
	newListener, err := ListenShared(addr, "")
	if err != nil {
		t.Fatalf("ListenShared new on the old address: %v", err)
	}
	serve("new", newListener)

	// Pin a keep-alive connection to the old process, like a frontend proxy
	// reusing its connection pool.
	var pinned *http.Client
	for attempt := 0; attempt < 50 && pinned == nil; attempt++ {
		candidate := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
		if healthVersion(t, candidate, addr) == "old" {
			pinned = candidate
		}
	}
	if pinned == nil {
		t.Fatal("old process never served while sharing the address")
	}

	// A request in flight on the old process when it hands over completes.
	slowDone := make(chan string, 1)
	go func() {
		response, err := pinned.Get("http://" + addr + "/slow")
		if err != nil {
			slowDone <- "error: " + err.Error()
			return
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		slowDone <- string(body)
	}()
	time.Sleep(200 * time.Millisecond)
	old.StopPublic()

	select {
	case result := <-slowDone:
		if result != "old" {
			t.Fatalf("in-flight request on old process: %s", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight request on old process never finished")
	}
	// After it, even the pinned keep-alive client reaches the new process:
	// the old one closed that connection instead of reusing it.
	for attempt := 0; attempt < 20; attempt++ {
		if version := healthVersion(t, pinned, addr); version != "new" {
			t.Fatalf("request %d after StopPublic served by %q", attempt, version)
		}
	}
}
