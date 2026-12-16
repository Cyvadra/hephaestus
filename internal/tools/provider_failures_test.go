package tools

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/notify"
)

// Keys can belong to separate accounts, so one key's 429 (a rate limit or a
// used-up quota) must not stop the next key from answering or pause the
// provider.
func TestRotateKeysMovesPastRateLimitedKey(t *testing.T) {
	queues := useTestQueues(t)
	keys := NewAPIKeyPool([]string{"exhausted", "healthy"})
	results, err := rotateKeys(context.Background(), "review-accounts", keys, func(key string) ([]SearchResult, error) {
		if key == "exhausted" {
			return nil, &httpStatusError{status: http.StatusTooManyRequests}
		}
		return []SearchResult{{Title: "ok"}}, nil
	})
	if err != nil || len(results) != 1 {
		t.Fatalf("results=%v err=%v", results, err)
	}
	if queues.coolingDown("review-accounts") {
		t.Fatal("provider paused although a key answered")
	}
}

// When every key is rate limited the provider pauses until the first key
// frees up, so the shortest Retry-After wins.
func TestRotateKeysPausesWhenEveryKeyIsRateLimited(t *testing.T) {
	queues := useTestQueues(t)
	keys := NewAPIKeyPool([]string{"a", "b"})
	waits := map[string]time.Duration{"a": 200 * time.Second, "b": 90 * time.Second}
	_, err := rotateKeys(context.Background(), "review-all-limited", keys, func(key string) ([]SearchResult, error) {
		return nil, &httpStatusError{status: http.StatusTooManyRequests, retryAfter: waits[key]}
	})
	var statusErr *httpStatusError
	if !errors.As(err, &statusErr) || !statusErr.rateLimited() {
		t.Fatalf("err = %v, want a rate-limit httpStatusError", err)
	}
	paused := time.Until(time.Unix(0, queues.queueFor("review-all-limited").pausedUntil.Load()))
	if paused < 85*time.Second || paused > 90*time.Second {
		t.Fatalf("paused for %v, want the shortest Retry-After, 90s", paused)
	}
}

// A key that failed another way is reported, and with one key still
// unthrottled the provider is not paused, even by the aggregator.
func TestRotateKeysReportsOtherFailureOverRateLimit(t *testing.T) {
	queues := useTestQueues(t)
	keys := NewAPIKeyPool([]string{"limited", "revoked"})
	_, err := rotateKeys(context.Background(), "review-mixed", keys, func(key string) ([]SearchResult, error) {
		if key == "limited" {
			return nil, &httpStatusError{status: http.StatusTooManyRequests}
		}
		return nil, &httpStatusError{status: http.StatusUnauthorized}
	})
	pauseIfRateLimited("review-mixed", err)
	var statusErr *httpStatusError
	if !errors.As(err, &statusErr) || statusErr.status != http.StatusUnauthorized {
		t.Fatalf("err = %v, want the 401", err)
	}
	if queues.coolingDown("review-mixed") {
		t.Fatal("provider paused although one key was not rate limited")
	}
}

// DeepSeek's 429 must pause it like any other provider, and its error keeps
// the API's message.
func TestDeepSeekRateLimitStartsCooldown(t *testing.T) {
	queues := useTestQueues(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached"}}`))
	}))
	defer server.Close()
	provider := deepseekSearch{client: server.Client(), apiKey: "k", baseURL: server.URL}
	tool := &WebSearchTool{fixed: []Provider{provider}, random: &stubRandom{}}
	_, _, err := tool.search(context.Background(), "q")
	if err == nil || !strings.Contains(err.Error(), "Rate limit reached") {
		t.Fatalf("err = %v, want the API's message", err)
	}
	if !queues.coolingDown("deepseek") {
		t.Fatal("deepseek not paused after a 429")
	}
}

// A scraper's 429 pauses it too.
func TestScraperRateLimitStartsCooldown(t *testing.T) {
	queues := useTestQueues(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	provider := sogouSearch{client: server.Client(), endpoint: server.URL}
	tool := &WebSearchTool{fixed: []Provider{provider}, random: &stubRandom{}}
	_, _, _ = tool.search(context.Background(), "q")
	if !queues.coolingDown("sogou") {
		t.Fatal("sogou not paused after a 429")
	}
}

// A page the scraper cannot parse, such as an anti-bot page, is a failure
// that is warned about, not a search with no results.
func TestScraperUnrecognizedPageIsWarnedFailure(t *testing.T) {
	useTestQueues(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html><body>" + strings.Repeat(" ", 300) + "Please complete the captcha</body></html>"))
	}))
	defer server.Close()
	for _, provider := range []Provider{
		sogouSearch{client: server.Client(), endpoint: server.URL},
		duckDuckGoSearch{client: &http.Client{Transport: redirectTo(server.URL)}},
	} {
		if _, err := provider.Search(context.Background(), "q", 5); !errors.Is(err, errUnrecognizedPage) {
			t.Fatalf("%s: err = %v, want errUnrecognizedPage", provider.Name(), err)
		}
	}

	notifier := notify.New("")
	tool := &WebSearchTool{fixed: []Provider{sogouSearch{client: server.Client(), endpoint: server.URL}}, random: &stubRandom{}, notifier: notifier}
	result := tool.Execute(context.Background(), map[string]any{"query": "q"})
	if !result.IsError {
		t.Fatalf("result = %q, want an error", result.ContentForLLM())
	}
	if len(notifier.Recent()) == 0 {
		t.Fatal("unrecognized page raised no warning")
	}
}

// A search cooldown on DeepSeek must not hold page fetches through DeepSeek.
func TestWebFetchIgnoresSearchCooldown(t *testing.T) {
	queues := useTestQueues(t)
	queues.cooldown("deepseek", time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target, _ := url.Parse("https://example.test")
	if _, err := (&WebFetchTool{}).fetch(ctx, namedFetchProvider{name: "deepseek"}, target); err != nil {
		t.Fatalf("fetch: %v", err)
	}
}

type namedFetchProvider struct{ name string }

func (p namedFetchProvider) Name() string { return p.name }
func (namedFetchProvider) Fetch(context.Context, *url.URL) (string, error) {
	return "page", nil
}

// redirectTo sends every request to base, keeping path and query.
func redirectTo(base string) roundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		target, _ := url.Parse(base)
		clone := request.Clone(request.Context())
		clone.URL.Scheme, clone.URL.Host = target.Scheme, target.Host
		clone.Host = target.Host
		return http.DefaultTransport.RoundTrip(clone)
	}
}
