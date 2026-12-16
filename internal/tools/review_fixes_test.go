package tools

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/notify"
)

// A provider in a rate-limit cooldown is skipped, not waited on, so it
// cannot hold back the other providers' results.
func TestWebSearchSkipsProviderInCooldown(t *testing.T) {
	cooling := &stubProvider{name: "review-cooling"}
	working := &stubProvider{name: "review-working", results: []SearchResult{{Title: "hit", URL: "https://example.com"}}}
	sharedWebProviderQueues.cooldown(cooling.Name(), time.Minute)
	tool := &WebSearchTool{fixed: []Provider{cooling, working}, random: &stubRandom{}}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	providers, _, err := tool.search(ctx, "q")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(providers) != 1 || providers[0] != "review-working" || cooling.calls != 0 {
		t.Fatalf("providers=%v cooling calls=%d", providers, cooling.calls)
	}
}

// The error must not say every provider failed when some answered empty.
func TestWebSearchErrorDistinguishesEmptyFromFailed(t *testing.T) {
	empty := &stubProvider{name: "review-empty"}
	failing := &stubProvider{name: "review-failing", err: errors.New("down")}
	tool := &WebSearchTool{fixed: []Provider{empty, failing}, random: &stubRandom{}}
	_, _, err := tool.search(context.Background(), "q")
	if err == nil || strings.Contains(err.Error(), "all providers failed") || !strings.Contains(err.Error(), "review-empty") {
		t.Fatalf("err = %v", err)
	}
}

// A SerpApi 429, which the SDK reports as its own error type, is recognized
// as a rate limit: once every key has answered 429, a cooldown starts.
func TestSerpAPISearchTreats429AsRateLimit(t *testing.T) {
	queues := useTestQueues(t)
	requests := 0
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return stubResponse(http.StatusTooManyRequests, `{"error":"rate limited"}`), nil
	})
	provider := serpapiSearch{keys: NewAPIKeyPool([]string{"a", "b"}), transport: transport}
	_, err := provider.Search(context.Background(), "q", 5)
	var statusErr *httpStatusError
	if !errors.As(err, &statusErr) || !statusErr.rateLimited() {
		t.Fatalf("error = %v, want a rate-limit httpStatusError", err)
	}
	if requests != 2 || !queues.coolingDown("serpapi") {
		t.Fatalf("requests=%d cooling=%v, want 2 and true", requests, queues.coolingDown("serpapi"))
	}
}

// A cooldown that starts while a search waits for its pacing slot must end
// the wait at once rather than hold it for the whole pause.
func TestWaitUnlessCoolingDownStopsWhenCooldownStartsWhileQueued(t *testing.T) {
	queues := newWebProviderQueuesWithInterval(100 * time.Millisecond)
	ctx := context.Background()
	if err := queues.wait(ctx, "brave"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- queues.waitUnlessCoolingDown(ctx, "brave") }()
	time.Sleep(20 * time.Millisecond) // the second request is now pacing
	queues.cooldown("brave", time.Minute)
	select {
	case err := <-done:
		if !errors.Is(err, errProviderCoolingDown) {
			t.Fatalf("err = %v, want errProviderCoolingDown", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued request was held for the cooldown")
	}
}

// Skipping a provider during its cooldown sends no request, so it must not
// raise a failure warning on every search.
func TestWebSearchCooldownSkipDoesNotWarn(t *testing.T) {
	queues := useTestQueues(t)
	queues.cooldown("review-cooling", time.Minute)
	notifier := notify.New("")
	tool := &WebSearchTool{
		fixed: []Provider{
			&stubProvider{name: "review-cooling"},
			&stubProvider{name: "review-working", results: []SearchResult{{Title: "Hit", URL: "https://example.test"}}},
		},
		random:   &stubRandom{},
		notifier: notifier,
	}
	if result := tool.Execute(context.Background(), map[string]any{"query": "q"}); result.IsError {
		t.Fatalf("search failed: %+v", result)
	}
	if warnings := notifier.Recent(); len(warnings) != 0 {
		t.Fatalf("cooldown skip raised warnings: %+v", warnings)
	}
}

// SearXNG has no keys to rotate, but its 429 must still pause it.
func TestWebSearchPausesRateLimitedSearXNG(t *testing.T) {
	queues := useTestQueues(t)
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		response := stubResponse(http.StatusTooManyRequests, "")
		response.Header.Set("Retry-After", "120")
		return response, nil
	})
	searxng := searxngSearch{client: &http.Client{Transport: transport}, baseURL: "https://searx.test"}
	working := &stubProvider{name: "review-working", results: []SearchResult{{Title: "Hit", URL: "https://example.test"}}}
	tool := &WebSearchTool{fixed: []Provider{searxng, working}, random: &stubRandom{}}
	if _, _, err := tool.search(context.Background(), "q"); err != nil {
		t.Fatalf("search: %v", err)
	}
	paused := time.Until(time.Unix(0, queues.queueFor("searxng").pausedUntil.Load()))
	if paused < 115*time.Second || paused > 120*time.Second {
		t.Fatalf("searxng paused for %v, want the 120s Retry-After", paused)
	}
}

// Each call tries every key once even if other searches advance the counter.
func TestRotateKeysTriesEveryKeyDespiteConcurrentUse(t *testing.T) {
	keys := NewAPIKeyPool([]string{"bad", "good"})
	var tried []string
	results, err := rotateKeys(context.Background(), "review-rotation", keys, func(key string) ([]SearchResult, error) {
		tried = append(tried, key)
		keys.Next() // another search takes a key meanwhile
		if key == "bad" {
			return nil, errors.New("invalid key")
		}
		return []SearchResult{{Title: "ok"}}, nil
	})
	if err != nil || len(results) != 1 || len(tried) != 2 {
		t.Fatalf("tried=%v err=%v", tried, err)
	}
}

func TestParseRetryAfterDoesNotOverflow(t *testing.T) {
	for _, value := range []string{"18446744074", "99999999999999999999999"} {
		if got := providerCooldown(parseRetryAfter(value)); got != 5*time.Minute {
			t.Fatalf("%s: cooldown %v, want 5m", value, got)
		}
	}
}
