package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	serpapi "github.com/serpapi/serpapi-golang"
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

// A SerpApi 429 must start a cooldown and stop rotation.
func TestRotateKeysTreatsSerpApi429AsRateLimit(t *testing.T) {
	keys := NewAPIKeyPool([]string{"a", "b"})
	provider := "review-serpapi"
	calls := 0
	_, err := rotateKeys(context.Background(), provider, keys, func(string) ([]SearchResult, error) {
		calls++
		var sdkErr *serpapi.HTTPError = &serpapi.HTTPError{StatusCode: 429}
		var converted error = sdkErr
		if errors.As(converted, &sdkErr) {
			converted = &httpStatusError{status: sdkErr.StatusCode}
		}
		return nil, converted
	})
	if err == nil || calls != 1 || !sharedWebProviderQueues.coolingDown(provider) {
		t.Fatalf("err=%v calls=%d cooling=%v", err, calls, sharedWebProviderQueues.coolingDown(provider))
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
