package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
)

// fakeBackend serves model "m" over the chat protocol, answering with its
// name. started and release, when set, hold a completion open.
type fakeBackend struct {
	*httptest.Server
	discoveries      atomic.Int32
	auth             atomic.Value
	started, release chan struct{}
}

func newFakeBackend(t *testing.T, name string, hold bool) *fakeBackend {
	t.Helper()
	b := &fakeBackend{}
	if hold {
		b.started, b.release = make(chan struct{}), make(chan struct{})
	}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/models" {
			b.discoveries.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		b.auth.Store(r.Header.Get("Authorization"))
		if hold {
			close(b.started)
			<-b.release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": name}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(b.Close)
	return b
}

// newStalledBackend closes discovering when asked for its models, and answers
// with models once release is closed.
func newStalledBackend(t *testing.T, models string) (server *httptest.Server, discovering, release chan struct{}) {
	t.Helper()
	discovering, release = make(chan struct{}), make(chan struct{})
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(discovering)
		<-release
		_, _ = w.Write([]byte(models))
	}))
	t.Cleanup(server.Close)
	return server, discovering, release
}

func ask(c *Client) (string, error) {
	resp, err := c.Call(context.Background(), registry.Identity{PreferredModel: "m"}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "hi"}}, nil)
	if err != nil {
		return "", err
	}
	return resp.Content(), nil
}

// waitForSwitch waits until requests no longer go to previous.
func waitForSwitch(t *testing.T, c *Client, previous route) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); c.active() == previous; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("providers did not take effect")
		}
	}
}

func TestUseProvidersSwitchesWithoutDisturbingRequests(t *testing.T) {
	t.Setenv("HEPHAESTUS_TEST_API_KEY", "new-key")
	official := newFakeBackend(t, "official", false)
	before := newFakeBackend(t, "before", true)
	after := newFakeBackend(t, "after", false)
	client := NewWithBaseURL("k", official.URL)
	client.UseProviders([]registry.LLMProvider{{Name: "before", Enabled: true, Protocol: "openai", BaseURL: before.URL}})

	type answer struct {
		text string
		err  error
	}
	inFlight := make(chan answer, 1)
	go func() {
		text, err := ask(client)
		inFlight <- answer{text, err}
	}()
	select {
	case <-before.started:
	case <-time.After(10 * time.Second):
		t.Fatal("request did not start")
	}

	next := []registry.LLMProvider{{Name: "after", Enabled: true, Protocol: "openai", BaseURL: after.URL, APIKeyEnv: "HEPHAESTUS_TEST_API_KEY"}}
	previous := client.active()
	client.UseProviders(next)
	waitForSwitch(t, client, previous)
	if got, err := ask(client); err != nil || got != "after" || after.auth.Load() != "Bearer new-key" {
		t.Fatalf("after switch: %q, %v, auth %v", got, err, after.auth.Load())
	}
	close(before.release)
	if got := <-inFlight; got.err != nil || got.text != "before" {
		t.Fatalf("in-flight request: %+v", got)
	}

	// An unrelated configuration edit must not repeat model discovery.
	client.UseProviders(next)
	if _, err := ask(client); err != nil || after.discoveries.Load() != 1 {
		t.Fatalf("discoveries = %d, err = %v", after.discoveries.Load(), err)
	}

	// Disabling it returns to the environment's backend.
	client.UseProviders(nil)
	if got, err := ask(client); err != nil || got != "official" {
		t.Fatalf("after disabling: %q, %v", got, err)
	}
}

func TestSlowProviderDoesNotHoldUpRequests(t *testing.T) {
	official := newFakeBackend(t, "official", false)
	slow, discovering, release := newStalledBackend(t, `{"data":[]}`)
	client := NewWithBaseURL("k", official.URL)
	client.UseProviders(nil) // startup
	previous := client.active()
	client.UseProviders([]registry.LLMProvider{{Name: "slow", Enabled: true, Protocol: "anthropic", BaseURL: slow.URL}})
	<-discovering
	done := make(chan error, 1)
	go func() { _, err := ask(client); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("request waited for the new provider's discovery")
	}
	close(release)
	waitForSwitch(t, client, previous)
	if got, err := ask(client); err != nil || got != "official" {
		t.Fatalf("after switch: %q, %v", got, err)
	}
}

func TestSupersededProvidersNeverTakeEffect(t *testing.T) {
	official := newFakeBackend(t, "official", false)
	slow, discovering, release := newStalledBackend(t, `{"data":[{"id":"m"}]}`)
	client := NewWithBaseURL("k", official.URL)
	client.UseProviders(nil)
	client.UseProviders([]registry.LLMProvider{{Name: "slow", Enabled: true, Protocol: "openai", BaseURL: slow.URL}})
	<-discovering
	client.UseProviders(nil)
	close(release)
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if client.active().client != client.ds4 {
			t.Fatal("a disabled provider took effect")
		}
	}
}

func TestProviderDefaultModelServesRequestsWithoutModel(t *testing.T) {
	t.Setenv("HEPHAESTUS_TEST_API_KEY", "k")
	gateway := newFakeBackend(t, "gateway", false) // offers only "m"
	client := New("k")
	client.UseProviders([]registry.LLMProvider{{Name: "g", Enabled: true, Protocol: "deepseek", BaseURL: gateway.URL, APIKeyEnv: "HEPHAESTUS_TEST_API_KEY", DefaultModel: "m"}})
	if got, err := client.RawCall(context.Background(), "s", "u", 10); err != nil || got != "gateway" {
		t.Fatalf("internal call = %q, %v", got, err)
	}
	resp, err := client.Call(context.Background(), registry.Identity{}, []store.ChatMessage{{Role: ds4.RoleUser, Content: "hi"}}, nil)
	if err != nil || resp.Content() != "gateway" {
		t.Fatalf("identity without model: %v", err)
	}
}
