package tools

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Cyvadra/hephaestus/internal/llm"
	"github.com/Cyvadra/hephaestus/internal/notify"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
	"github.com/Cyvadra/hephaestus/internal/transform"
	"golang.org/x/net/publicsuffix"
)

const (
	providerResultLimit = 10
	finalResultLimit    = 7
	// defaultWebSearchSummaryChars caps the LLM-condensed digest returned to
	// the calling agent when summarization is enabled.
	defaultWebSearchSummaryChars = 4_000
)

var (
	blockedSearchDomains = []string{"taobao", "alibaba", "aliyun", "zhihu.com", "csdn.net", "weibo.com"}
	hanText              = regexp.MustCompile(`\p{Han}`)
	letterText           = regexp.MustCompile(`\pL`)
)

// SearchResult is one structured web-search hit. Providers return these;
// the tool renders them uniformly for the LLM.
type SearchResult struct {
	Title   string
	URL     string
	Snippet string
}

// Provider is a single web-search backend. Providers are thin adapters over
// an HTTP API or a page scrape and return structured results; formatting is
// the tool's job, not the provider's.
type Provider interface {
	// Name identifies the provider in results and error messages.
	Name() string
	// Search returns up to count structured results for query.
	Search(ctx context.Context, query string, count int) ([]SearchResult, error)
}

// RenderSearchResults formats structured hits the same way regardless of
// which provider produced them.
func RenderSearchResults(providerNames []string, query string, results []SearchResult) string {
	providers := strings.Join(providerNames, ", ")
	if len(results) == 0 {
		return fmt.Sprintf("No results for: %s (via %s)", query, providers)
	}
	lines := []string{fmt.Sprintf("Results for: %s (via %s)", query, providers)}
	for i, r := range results {
		lines = append(lines, fmt.Sprintf("%d. %s\n   %s", i+1, r.Title, r.URL))
		if r.Snippet != "" {
			lines = append(lines, "   "+r.Snippet)
		}
	}
	return strings.Join(lines, "\n")
}

// WebSearchConfig configures providers. When DeepSeekAPIKey is set, DeepSeek
// search is the always-on provider; otherwise the scraped DuckDuckGo and Sogou
// pair is used.
type WebSearchConfig struct {
	DeepSeekAPIKey                           string
	DeepSeekBaseURL                          string
	SearXNGBaseURL                           string
	SerpAPIEngine                            string
	BraveAPIKeys, TavilyAPIKeys, SerpAPIKeys []string
	Notifier                                 *notify.Notifier
	// LLMClient, when set, enables LLM condensation of result lists: rendered
	// results over SummaryMaxChars are condensed before being returned to the
	// calling agent. When nil, results are returned as-is.
	LLMClient       *llm.Client
	SummaryMaxChars int
}

type searchRandom interface {
	Float64() float64
	IntN(int) int
	Shuffle(int, func(int, int))
}

type lockedRandom struct {
	mu     sync.Mutex
	random *rand.Rand
}

func newLockedRandom() *lockedRandom {
	seed := uint64(time.Now().UnixNano())
	return &lockedRandom{random: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func (r *lockedRandom) Float64() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.random.Float64()
}

func (r *lockedRandom) IntN(limit int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.random.IntN(limit)
}

func (r *lockedRandom) Shuffle(count int, swap func(int, int)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.random.Shuffle(count, swap)
}

// WebSearchTool selects provider groups for each request, searches the
// selected providers concurrently, then filters and samples their results.
type WebSearchTool struct {
	fixed           []Provider
	primary         []Provider
	occasional      []Provider
	random          searchRandom
	summaryMaxChars int
	summarizer      summarizeFunc
	notifier        *notify.Notifier
}

// NewWebSearchTool builds the provider groups used for per-request selection.
// DeepSeek (or DuckDuckGo and Sogou without a key) is always present;
// other API-backed providers are optional.
func NewWebSearchTool(config WebSearchConfig) *WebSearchTool {
	client := &http.Client{Timeout: 15 * time.Second}
	tool := &WebSearchTool{
		random:   newLockedRandom(),
		notifier: config.Notifier,
	}
	if key := strings.TrimSpace(config.DeepSeekAPIKey); key != "" {
		baseURL := strings.TrimRight(strings.TrimSpace(config.DeepSeekBaseURL), "/")
		tool.fixed = []Provider{deepseekSearch{client: client, apiKey: key, baseURL: baseURL}}
	} else {
		tool.fixed = []Provider{
			duckDuckGoSearch{client: client},
			sogouSearch{client: client, endpoint: "https://wap.sogou.com/web/searchList.jsp", pace: func(ctx context.Context) error {
				return sharedWebProviderQueues.wait(ctx, "sogou")
			}},
		}
	}
	if len(config.BraveAPIKeys) > 0 {
		tool.primary = append(tool.primary, braveSearch{client: client, keys: NewAPIKeyPool(config.BraveAPIKeys)})
	}
	if len(config.TavilyAPIKeys) > 0 {
		tool.primary = append(tool.primary, tavilySearch{client: client, keys: NewAPIKeyPool(config.TavilyAPIKeys)})
	}
	if len(config.SerpAPIKeys) > 0 {
		tool.occasional = append(tool.occasional, serpapiSearch{keys: NewAPIKeyPool(config.SerpAPIKeys), engine: config.SerpAPIEngine})
	}
	if base := strings.TrimRight(strings.TrimSpace(config.SearXNGBaseURL), "/"); base != "" {
		tool.occasional = append(tool.occasional, searxngSearch{client: client, baseURL: base})
	}
	tool.summaryMaxChars = config.SummaryMaxChars
	if tool.summaryMaxChars <= 0 {
		tool.summaryMaxChars = defaultWebSearchSummaryChars
	}
	if config.LLMClient != nil {
		llmClient := config.LLMClient
		tool.summarizer = func(ctx context.Context, text string, maxOutputLen int) (string, error) {
			return transform.SummarizeSearchResults(ctx, llmClient, text, maxOutputLen)
		}
	}
	return tool
}

func (WebSearchTool) Name() string { return "web_search" }
func (WebSearchTool) Description() string {
	return "Searches multiple web providers concurrently and returns up to seven diverse results."
}
func (WebSearchTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"query": map[string]any{"type": "string"},
	}, "required": []string{"query"}}
}
func (t *WebSearchTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" {
		return t.errorResult("query is required")
	}
	providers, results, err := t.search(ctx, query)
	if err != nil {
		if errors.Is(err, errNoResults) {
			return toolkit.NewToolResult(fmt.Sprintf("web_search: no results for query %q", query))
		}
		return t.errorResult(err.Error())
	}
	rendered := RenderSearchResults(providers, query, results)
	// Condense the ranked results with the LLM when enabled. Summarization is
	// best-effort: on any failure we degrade to the raw rendered list so the
	// calling agent still receives the links.
	if t.summarizer != nil && len([]rune(rendered)) > t.summaryMaxChars {
		if summary, summaryErr := t.summarizer(ctx, rendered, t.summaryMaxChars); summaryErr == nil {
			return toolkit.SilentResult(summary)
		} else {
			t.warnFailure(query, "summarization failed: "+summaryErr.Error())
		}
	}
	return toolkit.SilentResult(rendered)
}

func (t *WebSearchTool) errorResult(message string) *toolkit.ToolResult {
	if t.notifier != nil {
		t.notifier.Error("web_search: %s", message)
	}
	return toolkit.ErrorResult("web_search: " + message)
}

type providerResponse struct {
	name    string
	results []SearchResult
	err     error
}

// errNoResults reports that every provider answered and none found anything:
// a normal outcome of the query, not a provider failure.
var errNoResults = errors.New("no results")

// errProviderCoolingDown marks a provider skipped during a rate-limit pause.
var errProviderCoolingDown = errors.New("rate limited, cooling down")

// selectedProviders applies the request-level selection policy: all fixed
// providers, one configured primary, and occasionally one configured extra.
func (t *WebSearchTool) selectedProviders() []Provider {
	providers := append([]Provider(nil), t.fixed...)
	if len(t.primary) > 0 {
		providers = append(providers, t.primary[t.random.IntN(len(t.primary))])
	}
	if len(t.occasional) > 0 && t.random.Float64() < 0.4 {
		providers = append(providers, t.occasional[t.random.IntN(len(t.occasional))])
	}
	return providers
}

// search queries the selected providers concurrently. Individual provider
// failures are tolerated as long as at least one provider yields usable hits.
func (t *WebSearchTool) search(ctx context.Context, query string) ([]string, []SearchResult, error) {
	providers := t.selectedProviders()
	responses := make([]providerResponse, len(providers))
	var wait sync.WaitGroup
	for index, provider := range providers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			// Skip a provider in a rate-limit cooldown rather than holding
			// every other provider's results until the pause ends.
			if sharedWebProviderQueues.coolingDown(provider.Name()) {
				responses[index] = providerResponse{name: provider.Name(), err: errProviderCoolingDown}
				return
			}
			if err := sharedWebProviderQueues.waitUnlessCoolingDown(ctx, provider.Name()); err != nil {
				responses[index] = providerResponse{name: provider.Name(), err: err}
				return
			}
			results, err := provider.Search(ctx, query, providerResultLimit)
			pauseIfRateLimited(provider.Name(), err)
			responses[index] = providerResponse{name: provider.Name(), results: results, err: err}
		}()
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		t.warnFailure(query, err.Error())
		return nil, nil, err
	}

	var failures []string
	var successfulProviders []string
	var aggregated []SearchResult
	var empty []string
	for _, response := range responses {
		if response.err != nil {
			// The 429 that started a cooldown was already reported; skips
			// during it send no request, so they are not new failures.
			if !errors.Is(response.err, errProviderCoolingDown) {
				t.warnProviderFailure(query, response.name, response.err.Error())
			}
			failures = append(failures, fmt.Sprintf("%s: %v", response.name, response.err))
			continue
		}
		if len(response.results) == 0 {
			empty = append(empty, response.name) // answered with nothing: not a failure
			continue
		}
		successfulProviders = append(successfulProviders, response.name)
		aggregated = append(aggregated, response.results[:min(len(response.results), providerResultLimit)]...)
	}
	if len(aggregated) == 0 {
		if len(failures) == 0 {
			return nil, nil, errNoResults
		}
		if len(empty) > 0 {
			return nil, nil, fmt.Errorf("no results from %s; failed: %s", strings.Join(empty, ", "), strings.Join(failures, "; "))
		}
		return nil, nil, fmt.Errorf("all providers failed: %s", strings.Join(failures, "; "))
	}

	filtered := filterSearchResults(aggregated, t.random)
	if len(filtered) == 0 {
		t.warnFailure(query, "all search results were filtered")
		return nil, nil, fmt.Errorf("all search results were filtered")
	}
	return successfulProviders, selectSearchResults(filtered, t.random), nil
}

func (t *WebSearchTool) warnProviderFailure(query, provider, reason string) {
	if t.notifier != nil {
		t.notifier.Warn("web_search: provider %s failed for query %q: %s", provider, query, reason)
	}
}

func (t *WebSearchTool) warnFailure(query, reason string) {
	if t.notifier != nil {
		t.notifier.Warn("web_search: query %q failed: %s", query, reason)
	}
}

// filterSearchResults randomizes provider precedence, removes blocked or
// duplicate URLs, and limits each registrable root domain to two results.
func filterSearchResults(results []SearchResult, random searchRandom) []SearchResult {
	shuffled := append([]SearchResult(nil), results...)
	random.Shuffle(len(shuffled), func(first, second int) { shuffled[first], shuffled[second] = shuffled[second], shuffled[first] })
	seenURLs := make(map[string]bool)
	domainCounts := make(map[string]int)
	filtered := make([]SearchResult, 0, len(shuffled))
	for _, result := range shuffled {
		canonicalURL, hostname, ok := canonicalSearchURL(result.URL)
		if !ok || blockedSearchDomain(hostname) || seenURLs[canonicalURL] {
			continue
		}
		rootDomain := hostname
		if registrable, err := publicsuffix.EffectiveTLDPlusOne(hostname); err == nil {
			rootDomain = registrable
		}
		if domainCounts[rootDomain] >= 2 {
			continue
		}
		seenURLs[canonicalURL] = true
		domainCounts[rootDomain]++
		filtered = append(filtered, result)
	}
	return filtered
}

// canonicalSearchURL removes query parameters and fragments for deduplication
// while preserving path identity and returning a normalized hostname.
func canonicalSearchURL(rawURL string) (string, string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", "", false
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	hostname := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	return parsed.String(), hostname, true
}

func blockedSearchDomain(hostname string) bool {
	for _, blocked := range blockedSearchDomains {
		if strings.Contains(hostname, blocked) {
			return true
		}
	}
	return false
}

type searchLanguage int

const (
	searchEnglish searchLanguage = iota
	searchOther
	searchChinese
)

// inferSearchLanguage uses title and snippet scripts as a lightweight signal:
// Han text is Chinese, non-ASCII letters are other languages, and the rest English.
func inferSearchLanguage(result SearchResult) searchLanguage {
	text := result.Title + " " + result.Snippet
	if hanText.MatchString(text) {
		return searchChinese
	}
	for _, letter := range letterText.FindAllString(text, -1) {
		if []rune(letter)[0] > 127 {
			return searchOther
		}
	}
	return searchEnglish
}

// selectSearchResults shuffles each language group, applies the 3:2:2 quota,
// then fills shortages from all remaining results up to the final limit.
func selectSearchResults(results []SearchResult, random searchRandom) []SearchResult {
	groups := map[searchLanguage][]SearchResult{}
	for _, result := range results {
		language := inferSearchLanguage(result)
		groups[language] = append(groups[language], result)
	}
	for language := range groups {
		group := groups[language]
		random.Shuffle(len(group), func(first, second int) { group[first], group[second] = group[second], group[first] })
	}

	quotas := []struct {
		language searchLanguage
		count    int
	}{{searchEnglish, 3}, {searchOther, 2}, {searchChinese, 2}}
	selected := make([]SearchResult, 0, min(finalResultLimit, len(results)))
	var remaining []SearchResult
	for _, quota := range quotas {
		group := groups[quota.language]
		take := min(quota.count, len(group))
		selected = append(selected, group[:take]...)
		remaining = append(remaining, group[take:]...)
	}
	random.Shuffle(len(remaining), func(first, second int) { remaining[first], remaining[second] = remaining[second], remaining[first] })
	selected = append(selected, remaining[:min(finalResultLimit-len(selected), len(remaining))]...)

	return selected
}
