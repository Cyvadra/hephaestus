package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	serpapi "github.com/serpapi/serpapi-golang"
)

// APIKeyPool round-robins a set of provider API keys so a single bad key
// doesn't fail every request.
type APIKeyPool struct {
	keys    []string
	current atomic.Uint32
}

func NewAPIKeyPool(keys []string) *APIKeyPool { return &APIKeyPool{keys: keys} }

func (p *APIKeyPool) Next() (string, bool) {
	if len(p.keys) == 0 {
		return "", false
	}
	index := p.current.Add(1) - 1
	return p.keys[index%uint32(len(p.keys))], true
}

func (p *APIKeyPool) Len() int { return len(p.keys) }

// API-backed providers: brave, tavily, searxng. They share decodeSearch to
// turn a JSON response into structured results.

type braveSearch struct {
	client *http.Client
	keys   *APIKeyPool
}

func (braveSearch) Name() string { return "brave" }

func (p braveSearch) Search(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if p.keys.Len() == 0 {
		return nil, fmt.Errorf("Brave API key is not configured")
	}
	return rotateKeys(ctx, p.Name(), p.keys, func(key string) ([]SearchResult, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.search.brave.com/res/v1/web/search?q="+url.QueryEscape(query)+fmt.Sprintf("&count=%d", count), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Subscription-Token", key)
		return decodeSearch(p.client, req, "web.results", count)
	})
}

type tavilySearch struct {
	client *http.Client
	keys   *APIKeyPool
}

func (tavilySearch) Name() string { return "tavily" }

func (p tavilySearch) Search(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if p.keys.Len() == 0 {
		return nil, fmt.Errorf("Tavily API key is not configured")
	}
	return rotateKeys(ctx, p.Name(), p.keys, func(key string) ([]SearchResult, error) {
		payload, _ := json.Marshal(map[string]any{"api_key": key, "query": query, "max_results": count})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", strings.NewReader(string(payload)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return decodeSearch(p.client, req, "results", count)
	})
}

type serpapiSearch struct {
	keys      *APIKeyPool
	engine    string
	transport http.RoundTripper
}

func (serpapiSearch) Name() string { return "serpapi" }

func (p serpapiSearch) Search(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if p.keys.Len() == 0 {
		return nil, fmt.Errorf("SerpApi API key is not configured")
	}
	engine := strings.ToLower(strings.TrimSpace(p.engine))
	if engine == "" {
		engine = "google_light"
	}
	transport := p.transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	return rotateKeys(ctx, p.Name(), p.keys, func(key string) ([]SearchResult, error) {
		setting := serpapi.NewSerpApiClientSetting(key)
		setting.Engine = engine
		setting.Timeout = 15 * time.Second
		client := serpapi.NewClient(setting)
		client.HttpSearch.Transport = contextRoundTripper{ctx: ctx, next: transport}

		response, err := client.Search(serpapiParameters(engine, query))
		if err != nil {
			// The SDK turns SerpApi's "no matches" answer, e.g. "Google Light
			// hasn't returned any results for this query.", into an error.
			if strings.HasSuffix(strings.TrimSuffix(err.Error(), "."), " hasn't returned any results for this query") {
				return nil, nil
			}
			// Turn the SDK's status error into ours so rotateKeys sees a 429.
			// It carries no headers, so the fallback cooldown applies.
			var sdkErr *serpapi.HTTPError
			if errors.As(err, &sdkErr) {
				return nil, &httpStatusError{status: sdkErr.StatusCode}
			}
			return nil, err
		}
		return searchResults(response, "organic_results", count), nil
	})
}

// pauseIfRateLimited starts a cooldown for provider when err is a rate-limit
// response, honouring its Retry-After. The aggregator calls it on each Search
// result, so it covers every provider that reports a non-2xx answer as an
// *httpStatusError, which they all do.
func pauseIfRateLimited(provider string, err error) {
	var statusErr *httpStatusError
	if err != nil && errors.As(err, &statusErr) && statusErr.rateLimited() {
		sharedWebProviderQueues.cooldown(provider, providerCooldown(statusErr.retryAfter))
	}
}

// rotateKeys calls try with each key until one succeeds. The aggregator paced
// the first attempt; every later one is paced here so rotation cannot bypass
// the provider's rate limit, and is skipped if the provider is cooling down.
// Keys may belong to separate accounts, so a 429 on one key, whether a rate
// limit or a used-up quota, moves on to the next. Only when every key tried
// answered 429 is the provider paused: here, so that the cooldown is in place
// before rotateKeys returns, with the shortest Retry-After seen, since that
// is when the first key frees up. If any key failed another way, that error
// is returned instead, so the aggregator reports it and starts no cooldown.
// The start index is taken once, so concurrent searches advancing the shared
// counter cannot make one call retry a key it already tried.
func rotateKeys(ctx context.Context, provider string, keys *APIKeyPool, try func(key string) ([]SearchResult, error)) ([]SearchResult, error) {
	var lastErr error
	var rateLimited *httpStatusError
	start := keys.current.Add(1) - 1
	for attempt := range keys.Len() {
		if attempt > 0 {
			if err := sharedWebProviderQueues.waitUnlessCoolingDown(ctx, provider); err != nil {
				return nil, err
			}
		}
		key := keys.keys[(start+uint32(attempt))%uint32(len(keys.keys))]
		results, err := try(key)
		if err == nil {
			return results, nil
		}
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.rateLimited() {
			if rateLimited == nil || providerCooldown(statusErr.retryAfter) < providerCooldown(rateLimited.retryAfter) {
				rateLimited = statusErr
			}
			continue
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	pauseIfRateLimited(provider, rateLimited)
	return nil, rateLimited
}

func serpapiParameters(engine, query string) map[string]string {
	parameters := map[string]string{
		"engine":   engine,
		"q":        query,
		"location": "United Kingdom",
	}
	switch engine {
	case "google_light":
		parameters["gl"] = "uk"
		parameters["hl"] = "en"
	case "bing":
		parameters["cc"] = "gb"
		parameters["mkt"] = "en-GB"
	}
	return parameters
}

type contextRoundTripper struct {
	ctx  context.Context
	next http.RoundTripper
}

func (t contextRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.next.RoundTrip(request.Clone(t.ctx))
}

type searxngSearch struct {
	client  *http.Client
	baseURL string
}

func (searxngSearch) Name() string { return "searxng" }

func (p searxngSearch) Search(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if p.baseURL == "" {
		return nil, fmt.Errorf("SearXNG base URL is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/search?q="+url.QueryEscape(query)+"&format=json", nil)
	if err != nil {
		return nil, err
	}
	return decodeSearch(p.client, req, "results", count)
}

// decodeSearch fetches request and turns the JSON records at path into
// structured results, capped at count.
func decodeSearch(client *http.Client, request *http.Request, path string, count int) ([]SearchResult, error) {
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &httpStatusError{
			status:     response.StatusCode,
			retryAfter: parseRetryAfter(response.Header.Get("Retry-After")),
		}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return nil, fmt.Errorf("invalid JSON response: %w", err)
	}
	return searchResults(value, path, count), nil
}

// httpStatusError carries the status of a failed provider response. Callers
// use it to tell a rate limit from an outage instead of matching message text.
type httpStatusError struct {
	status     int
	retryAfter time.Duration
	// detail is the server's own explanation, when it gave one.
	detail string
}

func (e *httpStatusError) Error() string {
	message := fmt.Sprintf("server returned HTTP %d", e.status)
	if e.detail != "" {
		message += ": " + e.detail
	}
	if e.retryAfter > 0 {
		message += fmt.Sprintf(" (retry after %s)", e.retryAfter)
	}
	return message
}

func (e *httpStatusError) rateLimited() bool {
	return e.status == http.StatusTooManyRequests
}

// parseRetryAfter accepts both forms the HTTP spec allows: delay seconds and
// an HTTP-date. A missing, invalid or past value yields zero or less, which
// providerCooldown replaces with its fallback.
func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		// Clamp before multiplying: a huge value would overflow Duration
		// and wrap to a tiny pause. providerCooldown caps it further.
		const maxSeconds = 24 * 60 * 60
		if seconds > maxSeconds || (err != nil && !strings.HasPrefix(value, "-")) {
			seconds = maxSeconds
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return time.Until(at)
	}
	return 0
}

// providerCooldown converts a rate-limit response into the pause applied to
// the provider's queue. Without a usable Retry-After it falls back to a fixed
// pause; both are capped so a hostile or broken value cannot stall search.
func providerCooldown(retryAfter time.Duration) time.Duration {
	const (
		fallback = 30 * time.Second
		max      = 5 * time.Minute
	)
	if retryAfter <= 0 {
		retryAfter = fallback
	}
	if retryAfter > max {
		retryAfter = max
	}
	return retryAfter
}

func searchResults(value any, path string, count int) []SearchResult {
	items := lookupJSON(value, path)
	results := make([]SearchResult, 0, count)
	for _, item := range items {
		if len(results) >= count {
			break
		}
		record, ok := item.(map[string]any)
		if !ok {
			continue
		}
		r := SearchResult{
			Title:   stringValue(record, "title", "Title", "Text"),
			URL:     stringValue(record, "url", "link", "URL", "FirstURL"),
			Snippet: stringValue(record, "description", "content", "snippet", "Snippet"),
		}
		if r.Title != "" || r.URL != "" {
			results = append(results, r)
		}
	}
	return results
}

func lookupJSON(value any, path string) []any {
	current := value
	for _, part := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = object[part]
	}
	items, _ := current.([]any)
	return items
}

func stringValue(record map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := record[name].(string); ok {
			return value
		}
	}
	return ""
}
