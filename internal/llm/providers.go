package llm

import (
	"log"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/registry"
)

// warmupTimeout bounds each backend's model discovery, retries included, before
// a changed set of providers takes over.
const warmupTimeout = 10 * time.Second

// backends holds the settings of ds4's three provider slots.
type backends struct {
	// officialURL is the deepseek backend. It speaks the Anthropic Messages
	// API when empty (DeepSeek's own) or ending in /anthropic, and Chat
	// Completions otherwise.
	officialURL, officialKey   string
	localURL, localKey         string
	anthropicURL, anthropicKey string
	anthropicWorkspace         string
	anthropicModels            []string
	// defaultModel serves requests that name no model; empty means ds4's.
	defaultModel string
}

// route is a ds4 client with the model for requests that name none.
type route struct {
	client       *ds4.Client
	defaultModel string
}

// chat starts a request for model, or for the default model when it is empty.
func (r route) chat(model string) *ds4.ChatBuilder {
	if model == "" {
		model = r.defaultModel
	}
	if model == "" {
		model = ds4.ModelDeepSeekV4Flash
	}
	return r.client.Chat().Model(model)
}

// build returns a ds4 client for b with this Client's transport and retries.
func (c *Client) build(b backends) *ds4.Client {
	official := ds4.ProtocolChat
	if b.officialURL == "" || strings.HasSuffix(strings.TrimRight(b.officialURL, "/"), "/anthropic") {
		official = ds4.ProtocolAnthropic
	}
	client := ds4.New(b.officialKey).
		WithRetry(int(c.maxRetries.Load())).
		WithHTTPClient(c.httpClient).
		WithOfficialProtocol(official).
		WithLocalProtocol(ds4.ProtocolChat).
		WithAnthropicProtocol(ds4.ProtocolAnthropic).
		WithLocalURL(b.localURL).
		WithLocalKey(b.localKey).
		WithAnthropicURL(b.anthropicURL).
		WithAnthropicKey(b.anthropicKey).
		WithAnthropicWorkspace(b.anthropicWorkspace).
		WithAnthropicModels(b.anthropicModels...)
	if b.officialURL != "" { // empty keeps ds4's default
		client.WithBaseURL(b.officialURL)
	}
	return client
}

// active returns the route for a new request.
func (c *Client) active() route {
	if override := c.override.Load(); override != nil {
		return *override
	}
	return route{client: c.ds4}
}

// UseProviders routes subsequent requests through providers, all enabled. Each
// replaces the whole backend the constructors configured for its protocol;
// protocols without one keep theirs. Requests under way are unaffected, and
// nothing changes when the resulting backends are the same, so that unrelated
// configuration edits do not repeat model discovery.
//
// The first call, made at startup, takes effect at once. Later ones first
// discover the new backends' models in the background while requests stay on the
// previous ones, so an unreachable server cannot hold up requests to others.
// Returning to the constructors' backends is always immediate.
func (c *Client) UseProviders(providers []registry.LLMProvider) {
	next := c.base
	for _, p := range providers {
		key := p.APIKey()
		if key == "" && p.APIKeyEnv != "" {
			log.Printf("llm: provider %q: %s is not set; requests are sent without a key", p.Name, p.APIKeyEnv)
		}
		switch p.Protocol {
		case registry.ProtocolDeepSeek:
			next.officialURL, next.officialKey = p.BaseURL, key
			next.defaultModel = p.DefaultModel
		case registry.ProtocolOpenAI:
			next.localURL, next.localKey = p.BaseURL, key
		case registry.ProtocolAnthropic:
			next.anthropicURL, next.anthropicKey = p.BaseURL, key
			next.anthropicWorkspace, next.anthropicModels = p.Workspace, p.Models
		}
	}

	c.providersMu.Lock()
	defer c.providersMu.Unlock()
	startup := !c.providersSet
	c.providersSet = true
	if len(providers) == 0 {
		c.target = nil
		c.override.Store(nil)
		return
	}
	if c.target != nil && reflect.DeepEqual(next, *c.target) {
		return
	}
	target := &next
	c.target = target
	client := c.build(next)
	replacement := &route{client: client, defaultModel: next.defaultModel}
	if startup {
		c.override.Store(replacement)
		return
	}
	go func() {
		// The timeout must not outlive discovery: it would also cut off
		// streams. Nothing else uses client yet, so swapping is safe.
		client.WithHTTPClient(&http.Client{Transport: c.httpClient.Transport, Timeout: warmupTimeout})
		if err := client.Ping(); err != nil {
			log.Printf("llm: model discovery after a provider change: %v", err)
		}
		client.WithHTTPClient(c.httpClient)
		c.providersMu.Lock()
		defer c.providersMu.Unlock()
		// A later change may have replaced this one meanwhile.
		if c.target == target {
			c.override.Store(replacement)
		}
	}()
}
