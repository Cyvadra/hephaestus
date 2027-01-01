// Package llm adapts the platform's Identity config and ChatMessage history
// onto github.com/Cyvadra/ds4's DeepSeek chat-completions client. It is the
// only package that imports ds4 directly.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Cyvadra/ds4"
	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/netproxy"
	"github.com/Cyvadra/hephaestus/internal/registry"
	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

const continuationMaxTokens = 8192

// DefaultStreamIdleTimeout bounds how long a streaming response may go
// without delivering a chunk before it is aborted.
const DefaultStreamIdleTimeout = 120 * time.Second

// DefaultMaxRetries is the number of additional attempts a request gets when
// its connection cannot be established (reset, refused, broken pipe, temporary
// DNS failure, or TLS handshake timeout) or the provider returns a retryable
// HTTP status (429, 500, 503, 529). Dial and response-header timeouts are not
// retried. A stream that hits its idle timeout is retried only if it has not
// delivered any chunk.
const DefaultMaxRetries = 2

// maxRetryDelay is the longest ds4 waits before retrying a request, including
// a Retry-After hint.
const maxRetryDelay = 30 * time.Second

// discoveryBackoff is the wait before the first model discovery retry. It
// doubles for each further one.
const discoveryBackoff = 500 * time.Millisecond

type idleResetKey struct{}

// attemptTransport restarts the stream idle timer carried by a request's
// context for every HTTP attempt, so failed attempts and the waits between
// them do not use up the time the next attempt has to deliver data.
//
// It also retries model discovery, which ds4 sends once, outside its own
// retry budget.
type attemptTransport struct {
	base       http.RoundTripper
	maxRetries *atomic.Int32
}

func (t attemptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/models") {
		return t.attempt(req)
	}
	for n := 0; ; n++ {
		resp, err := t.attempt(req)
		if n >= int(t.maxRetries.Load()) || !isRetryableDiscovery(req.Context(), resp, err) {
			return resp, err
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(discoveryBackoff << n):
		}
	}
}

// isRetryableDiscovery matches the failures ds4 retries for model requests.
func isRetryableDiscovery(ctx context.Context, resp *http.Response, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable, 529:
			return true
		}
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return !dnsErr.IsNotFound && (dnsErr.IsTemporary || dnsErr.IsTimeout)
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (t attemptTransport) attempt(req *http.Request) (*http.Response, error) {
	reset, ok := req.Context().Value(idleResetKey{}).(func(extra time.Duration))
	if !ok {
		return t.base.RoundTrip(req)
	}
	reset(0)
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		// Allow for the wait before a retry, but keep the timer running: it
		// also bounds reading the error body.
		reset(maxRetryDelay)
	}
	return resp, err
}

var (
	errStreamFinished   = errors.New("llm: stream finished")
	errStreamDegenerate = errors.New("llm: stream degenerate")
)

// ErrStreamIdle reports that a streaming response stopped delivering chunks
// for longer than the client's idle timeout while its connection stayed open.
var ErrStreamIdle = errors.New("llm: stream idle timeout")

// Client wraps a ds4.Client with Identity-aware request building.
type Client struct {
	// ds4 talks to the backends the constructors configured.
	ds4 *ds4.Client
	// override replaces ds4 while a configured provider is enabled. Requests
	// under way keep the client they started with.
	override atomic.Pointer[route]
	// base is what the constructors configured, for UseProviders to build on.
	base backends
	// providersMu serializes UseProviders and guards the fields below. target
	// is what override is, or is about to be, built from; nil means none.
	providersMu  sync.Mutex
	target       *backends
	providersSet bool // UseProviders has been called
	// httpClient is shared by every ds4 client built, so replacing one does
	// not strand its idle connections.
	httpClient *http.Client
	// maxRetries bounds the retries of silent streams. It is shared with the
	// transport of ds4's HTTP client, which applies it to model discovery.
	maxRetries *atomic.Int32
	guard      GuardConfig
	// streamIdle is the per-chunk idle limit for streamed responses. Zero
	// means DefaultStreamIdleTimeout; negative disables the watchdog.
	streamIdle time.Duration
}

// WithStreamIdleTimeout sets how long a streamed response may stay silent
// before it is aborted with ErrStreamIdle. Zero restores the default and a
// negative value disables the watchdog.
func (c *Client) WithStreamIdleTimeout(d time.Duration) *Client {
	c.streamIdle = d
	return c
}

// WithMaxRetries sets how many additional times a request is retried after a
// retryable HTTP status or a transient failure while the connection is being
// established, or after a stream stays idle without delivering any chunk. Zero
// or a negative value disables retries. A stream that has delivered a chunk is
// never retried.
func (c *Client) WithMaxRetries(n int) *Client {
	if n < 0 {
		n = 0
	}
	c.ds4.WithRetry(n)
	c.maxRetries.Store(int32(n))
	return c
}

func (c *Client) streamIdleTimeout() time.Duration {
	if c.streamIdle == 0 {
		return DefaultStreamIdleTimeout
	}
	return c.streamIdle
}

// WithGuard sets the runaway-output policy applied to every streamed
// response. The zero GuardConfig (what a Client starts with) already means
// "enabled with package defaults", so this is only needed to retune or
// disable the guard.
func (c *Client) WithGuard(cfg GuardConfig) *Client {
	c.guard = cfg
	return c
}

var (
	maxTokensRangePattern = regexp.MustCompile(`(?i)valid range of max_tokens is\s*\[\s*\d+\s*,\s*(\d+)\s*\]`)
)

// newClient creates a Client whose ds4 client has every provider pinned to the
// wire protocol hephaestus expects. ds4 defaults to ProtocolAuto, which
// probes Anthropic and Responses endpoints on first use; these callers (and
// their configured endpoints) speak the protocols they were set up for, so
// probing would add failing requests and delay.
//
// Every backend shares one HTTP client, whose proxy policy (netproxy.Func)
// reaches DeepSeek's official API directly and sends the local and Anthropic
// backends through the environment's proxy. Its other settings mirror ds4's
// default transport. ds4's retry budget is enabled by default so a transient
// connection reset, TLS handshake timeout, or retryable HTTP status while
// establishing a request does not fail the turn; streams that have already
// opened are not retried.
func newClient(apiKey string) *Client {
	retries := &atomic.Int32{}
	retries.Store(DefaultMaxRetries)
	httpClient := &http.Client{Transport: attemptTransport{maxRetries: retries, base: &http.Transport{
		Proxy: netproxy.Func,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
	}}}
	client := &Client{base: backends{officialKey: apiKey}, httpClient: httpClient, maxRetries: retries}
	client.ds4 = client.build(client.base)
	return client
}

// New creates a Client authenticated with apiKey.
func New(apiKey string) *Client {
	return newClient(apiKey)
}

// NewWithLocalModel creates a Client that also routes model names advertised
// by a local OpenAI-compatible endpoint to that endpoint.
func NewWithLocalModel(apiKey, localURL, localAPIKey string) *Client {
	client := newClient(apiKey)
	if localURL != "" {
		client.base.localURL, client.base.localKey = localURL, localAPIKey
		client.ds4 = client.build(client.base)
	}
	return client
}

// WithAnthropic adds an Anthropic Messages API backend at url (excluding the
// /v1 segment) to model routing. It is a no-op when url is empty. models, when
// non-empty, registers model names instead of discovering them.
func (c *Client) WithAnthropic(url, apiKey, workspace string, models []string) *Client {
	if url == "" {
		return c
	}
	c.base.anthropicURL, c.base.anthropicKey = url, apiKey
	c.base.anthropicWorkspace, c.base.anthropicModels = workspace, models
	c.ds4 = c.build(c.base)
	return c
}

// NewWithBaseURL creates a Client authenticated with apiKey that sends
// requests to baseURL instead of the provider default. It exists for
// self-hosted endpoints and for tests that point at a stub server.
func NewWithBaseURL(apiKey, baseURL string) *Client {
	client := newClient(apiKey)
	client.base.officialURL = baseURL
	client.ds4 = client.build(client.base)
	return client
}

// Call sends messages (in order) to the model configured by identity,
// optionally offering toolset, and returns the raw ds4 response.
//
// messages must already include every system/injected/impression/history
// entry the caller wants in context; Call does not add anything beyond
// identity's own system prompt and injected messages.
func (c *Client) Call(ctx context.Context, identity registry.Identity, messages []store.ChatMessage, toolset []toolkit.Tool) (*ds4.ChatResponse, error) {
	builder, err := c.buildChat(ctx, identity, messages, toolset)
	if err != nil {
		return nil, err
	}
	resp, err := builder.DoWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("llm: chat completion: %w", err)
	}
	return resp, nil
}

// CallWithoutThinking sends the same identity configuration and message
// context as Call, but disables thinking and tools for a structured side call.
func (c *Client) CallWithoutThinking(ctx context.Context, identity registry.Identity, messages []store.ChatMessage) (string, error) {
	identity.ReasoningEffort = registry.ReasoningNone
	builder, err := c.buildChat(ctx, identity, messages, nil)
	if err != nil {
		return "", err
	}
	resp, err := builder.DoWithContext(ctx)
	if err != nil {
		return "", fmt.Errorf("llm: chat completion without thinking: %w", err)
	}
	return resp.Content(), nil
}

// StreamDelta is a normalized incremental update surfaced by CallStream.
type StreamDelta struct {
	Content          string
	ReasoningContent string
	ToolCalls        []ToolCallDelta
}

// IncompleteResponseError retains the response assembled before a streaming
// request ended unsuccessfully, allowing callers to persist visible output.
type IncompleteResponseError struct {
	Message ds4.Message
	Err     error
}

func (e *IncompleteResponseError) Error() string { return e.Err.Error() }

func (e *IncompleteResponseError) Unwrap() error { return e.Err }

// ToolCallDelta is the provider-independent incremental portion of a tool
// call. Arguments may arrive over multiple deltas for the same Index.
type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
}

// CallStream behaves like Call but streams content/reasoning deltas to
// onDelta as they arrive. It still returns the same synthesized
// *ds4.ChatResponse shape Call returns (by accumulating every streamed
// chunk, including tool_calls keyed by their index), so callers such as the
// tool loop don't need to special-case streaming vs non-streaming responses.
func (c *Client) CallStream(ctx context.Context, identity registry.Identity, messages []store.ChatMessage, toolset []toolkit.Tool, onDelta func(StreamDelta)) (*ds4.ChatResponse, error) {
	builder, err := c.buildChat(ctx, identity, messages, toolset)
	if err != nil {
		return nil, err
	}
	return c.stream(ctx, builder, onDelta)
}

// ContinueStream expands an assistant message using ds4's chat prefix-
// completion API. messages must exclude prefix, which is appended as the
// final assistant response before Continue marks it as the request prefix.
// DeepSeek offers this only over Chat Completions, which ds4 then uses.
// The provider rejects function calls with prefixes, so tools are disabled
// for this continuation request only. Its beta endpoint also rejects prior
// tool-call messages, so those history entries are excluded for this request.
// Thinking is disabled because the prefix's original reasoning is immutable.
func (c *Client) ContinueStream(ctx context.Context, identity registry.Identity, messages []store.ChatMessage, prefix store.ChatMessage, onDelta func(StreamDelta)) (*ds4.ChatResponse, error) {
	identity.ReasoningEffort = registry.ReasoningNone
	if identity.MaxTokens == 0 || identity.MaxTokens > continuationMaxTokens {
		identity.MaxTokens = continuationMaxTokens
	}
	builder, err := c.buildChat(ctx, identity, withoutToolCalls(messages), nil)
	if err != nil {
		return nil, err
	}
	builder.AppendResponse(&ds4.ChatResponse{Choices: []ds4.Choice{{Message: store2ds4(prefix)}}}).Continue(0)
	return c.stream(ctx, builder, onDelta)
}

func withoutToolCalls(messages []store.ChatMessage) []store.ChatMessage {
	out := make([]store.ChatMessage, 0, len(messages))
	for _, message := range messages {
		if message.Role == ds4.RoleTool || len(message.ToolCalls) > 0 {
			continue
		}
		out = append(out, message)
	}
	return out
}

// stream runs a streamed request, sending it again if it goes idle before its
// first chunk. Nothing has reached the caller then, so a retry cannot repeat
// output.
func (c *Client) stream(ctx context.Context, builder *ds4.ChatBuilder, onDelta func(StreamDelta)) (*ds4.ChatResponse, error) {
	var retries int
	if c.maxRetries != nil {
		retries = int(c.maxRetries.Load())
	}
	for n := 0; ; n++ {
		received := false
		resp, err := c.streamOnce(ctx, builder, onDelta, &received)
		if n >= retries || received || ctx.Err() != nil || !errors.Is(err, ErrStreamIdle) {
			return resp, err
		}
		log.Printf("llm: retrying silent stream (%d of %d)", n+1, retries)
	}
}

// streamOnce makes one streamed request and sets received once a chunk arrives.
func (c *Client) streamOnce(ctx context.Context, builder *ds4.ChatBuilder, onDelta func(StreamDelta), received *bool) (*ds4.ChatResponse, error) {
	// A provider or proxy can stop sending while keeping the connection
	// open; without this watchdog the read blocks forever and the run never
	// finishes. The timer is reset on every chunk, so it bounds silence, not
	// total duration. It also covers the wait for the first chunk, starting
	// over with each attempt when the request is retried.
	streamCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	resetIdle := func() {}
	if idle := c.streamIdleTimeout(); idle > 0 {
		timer := time.AfterFunc(idle, func() {
			cancel(fmt.Errorf("%w: no data for %s", ErrStreamIdle, idle))
		})
		defer timer.Stop()
		resetIdle = func() { timer.Reset(idle) }
		streamCtx = context.WithValue(streamCtx, idleResetKey{}, func(extra time.Duration) {
			timer.Reset(idle + extra)
		})
	}

	var content, reasoning strings.Builder
	toolCalls := map[int]*ds4.ToolCall{}
	var toolCallOrder []int
	finishReason := ""

	// Each streamed channel is guarded independently: a model can degenerate
	// in its reasoning while its visible content is still fine.
	contentGuard := newRepetitionGuard(c.guard, channelContent, true)
	reasoningGuard := newRepetitionGuard(c.guard, channelReasoning, true)
	toolGuards := map[int]*repetitionGuard{}
	var degenerate *DegenerateOutputError

	err := builder.StreamWithContext(streamCtx, func(chunk ds4.ChatStreamChunk) error {
		*received = true
		resetIdle()
		finished := false
		for _, choice := range chunk.Choices {
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.ReasoningContent)
			if degenerate == nil {
				degenerate = contentGuard.Append(choice.Delta.Content)
			}
			if degenerate == nil {
				degenerate = reasoningGuard.Append(choice.Delta.ReasoningContent)
			}
			delta := StreamDelta{Content: choice.Delta.Content, ReasoningContent: choice.Delta.ReasoningContent}
			for _, tc := range choice.Delta.ToolCalls {
				existing, ok := toolCalls[tc.Index]
				if !ok {
					existing = &ds4.ToolCall{}
					toolCalls[tc.Index] = existing
					toolCallOrder = append(toolCallOrder, tc.Index)
					guard := newRepetitionGuard(c.guard, channelToolArguments, false)
					guard.toolIndex = tc.Index
					toolGuards[tc.Index] = guard
				}
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Type != "" {
					existing.Type = tc.Type
				}
				if tc.Function.Name != "" {
					existing.Function.Name = tc.Function.Name
				}
				existing.Function.Arguments += tc.Function.Arguments
				if degenerate == nil {
					degenerate = toolGuards[tc.Index].Append(tc.Function.Arguments)
				}
				delta.ToolCalls = append(delta.ToolCalls, ToolCallDelta{
					Index:     tc.Index,
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
			// Abort before emitting: the delta that tripped the guard is part
			// of the degenerate span, so subscribers should never see it.
			if degenerate != nil {
				return errStreamDegenerate
			}
			if onDelta != nil && (delta.Content != "" || delta.ReasoningContent != "" || len(delta.ToolCalls) > 0) {
				onDelta(delta)
			}
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
				finished = true
			}
		}
		// finish_reason is the protocol-level terminal signal. Do not wait for
		// a trailing [DONE] marker or EOF: some OpenAI-compatible servers leave
		// the SSE connection open after sending the complete final chunk.
		if finished {
			return errStreamFinished
		}
		return nil
	})
	if errors.Is(err, errStreamFinished) || errors.Is(err, errStreamDegenerate) {
		err = nil
	}
	if cause := context.Cause(streamCtx); err != nil && ctx.Err() == nil && errors.Is(cause, ErrStreamIdle) {
		log.Printf("llm: aborted stream: %v", cause)
		err = cause
	}

	contentText := content.String()
	reasoningText := reasoning.String()
	// Drop the degenerate tail so it is neither shown to the user nor
	// replayed into the provider as context on the next turn.
	if degenerate != nil {
		// The pipeline reports a truncated turn as a completed-but-incomplete
		// one, so this log is the only operator-visible signal that a response
		// was cut short and why.
		log.Printf("llm: aborted stream: %v", degenerate)
		switch degenerate.Channel {
		case channelContent:
			contentText = truncateChannel(contentText, degenerate.Offset)
		case channelReasoning:
			reasoningText = truncateChannel(reasoningText, degenerate.Offset)
		case channelToolArguments:
			if call, ok := toolCalls[degenerate.ToolIndex]; ok {
				call.Function.Arguments = truncateChannel(call.Function.Arguments, degenerate.Offset)
			}
		}
	}

	sort.Ints(toolCallOrder)
	calls := make([]ds4.ToolCall, 0, len(toolCallOrder))
	for _, idx := range toolCallOrder {
		calls = append(calls, *toolCalls[idx])
	}
	message := ds4.Message{
		Role:             ds4.RoleAssistant,
		Content:          contentText,
		ReasoningContent: reasoningText,
		ToolCalls:        calls,
	}
	if degenerate != nil {
		return nil, &IncompleteResponseError{
			Message: message,
			Err:     fmt.Errorf("llm: stream chat completion: %w", degenerate),
		}
	}
	if err != nil {
		return nil, &IncompleteResponseError{
			Message: message,
			Err:     fmt.Errorf("llm: stream chat completion: %w", err),
		}
	}

	return &ds4.ChatResponse{
		Choices: []ds4.Choice{{
			Message:      message,
			FinishReason: finishReason,
		}},
	}, nil
}

// buildChat constructs the shared ChatBuilder state for both Call and
// CallStream from an Identity, its history, and its available tools.
func (c *Client) buildChat(ctx context.Context, identity registry.Identity, messages []store.ChatMessage, toolset []toolkit.Tool) (*ds4.ChatBuilder, error) {
	builder := c.active().chat(identity.PreferredModel)

	builder.System(identity.SystemPrompt)
	for _, m := range identity.InjectedMessages {
		builder.AddMessage(ds4.Message{Role: m.Role, Content: m.Content})
	}
	for _, m := range withoutOrphanToolResults(messages) {
		msg := store2ds4(m)
		if len(m.ToolImages) > 0 && string(m.ToolImages) != "null" {
			// A bad stored image must not poison every later request in the
			// session, so it is replaced with a text note instead of failing.
			var images []media.ToolImage
			var decodeErr error
			if m.Role != ds4.RoleTool {
				decodeErr = errors.New("images require a tool-role message")
			} else if err := json.Unmarshal(m.ToolImages, &images); err != nil {
				decodeErr = fmt.Errorf("decode tool images: %w", err)
			}
			if decodeErr != nil {
				log.Printf("llm: dropping tool images for call %q: %v", m.ToolCallID, decodeErr)
				msg.Content += "\n[image omitted: stored image data is invalid]"
				images = nil
			}
			for _, img := range images {
				if err := img.ValidateHeader(); err != nil {
					log.Printf("llm: dropping tool image for call %q: %v", m.ToolCallID, err)
					msg.Content += "\n[image omitted: stored image data is invalid]"
					continue
				}
				msg = msg.WithImages(ds4.ImageBase64(img.Data, img.MIME))
			}
		}
		builder.AddMessage(msg)
	}

	applyThinking(builder, identity.ReasoningEffort)

	if identity.MaxTokens > 0 {
		builder.MaxTokens(identity.MaxTokens)
	}
	if identity.Temperature != nil {
		builder.Temperature(*identity.Temperature)
	}
	if identity.TopP != nil {
		builder.TopP(*identity.TopP)
	}

	for _, t := range toolset {
		description := t.Description()
		// Tools that carry a concrete example (input + response data) get it
		// appended to their description whenever they are registered to a
		// request, so the model sees a real usage pair up front.
		if example, ok := t.(toolkit.Example); ok {
			if text := example.Example(); text != "" {
				description += "\n\nExample:\n" + text
			}
		}
		builder.Tool(ds4.NewFunction(t.Name(), description, t.Parameters()))
	}

	if err := addFinalUserImages(ctx, builder, messages); err != nil {
		return nil, err
	}
	return builder, nil
}

func withoutOrphanToolResults(messages []store.ChatMessage) []store.ChatMessage {
	out := make([]store.ChatMessage, 0, len(messages))
	pending := map[string]struct{}{}
	for _, message := range messages {
		switch message.Role {
		case ds4.RoleAssistant:
			pending = map[string]struct{}{}
			var calls []ds4.ToolCall
			if err := json.Unmarshal(message.ToolCalls, &calls); err == nil {
				for _, call := range calls {
					if call.ID != "" {
						pending[call.ID] = struct{}{}
					}
				}
			}
		case ds4.RoleTool:
			if _, ok := pending[message.ToolCallID]; !ok {
				continue
			}
			delete(pending, message.ToolCallID)
		default:
			pending = map[string]struct{}{}
		}
		out = append(out, message)
	}
	return out
}

func addFinalUserImages(ctx context.Context, builder *ds4.ChatBuilder, messages []store.ChatMessage) error {
	if len(messages) == 0 {
		return nil
	}
	final := messages[len(messages)-1]
	if final.Role != ds4.RoleUser {
		return nil
	}
	workspace, ok := toolkit.WorkspaceFromContext(ctx)
	for _, attachment := range final.Attachments {
		if attachment.Kind != store.MessageAttachmentVisualInput {
			continue
		}
		if !ok {
			return fmt.Errorf("llm: read visual upload %q: workspace is unavailable", attachment.Name)
		}
		path, err := resolveVisualUpload(workspace, attachment.Path)
		if err != nil {
			return fmt.Errorf("llm: read visual upload %q: %w", attachment.Name, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("llm: read visual upload %q: %w", attachment.Name, err)
		}
		if !media.SupportedVisual(attachment.MIME) {
			return fmt.Errorf("llm: visual upload %q has unsupported MIME type %q", attachment.Name, attachment.MIME)
		}
		builder.WithImageBase64(data, attachment.MIME, ds4.ImageDetailOriginal)
	}
	return nil
}

func resolveVisualUpload(workspace, relativePath string) (string, error) {
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	if filepath.IsAbs(relativePath) {
		return "", fmt.Errorf("attachment path must be relative")
	}
	candidate := filepath.Join(root, filepath.FromSlash(relativePath))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("attachment path escapes workspace")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("attachment path is not a regular file")
	}
	return resolved, nil
}

// RawCall issues a direct chat completion outside of any Identity/Concierge,
// for platform-internal callers (e.g. compression) that need their own
// private system/user prompts. Thinking is left disabled since these calls
// are structured, single-shot text transforms rather than conversation.
func (c *Client) RawCall(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	resp, err := c.rawCall(ctx, systemPrompt, userPrompt, maxTokens)
	if maxAllowed, ok := maxTokensUpperBound(err, maxTokens); ok {
		resp, err = c.rawCall(ctx, systemPrompt, userPrompt, maxAllowed)
	}
	if err != nil {
		return "", fmt.Errorf("llm: raw call: %w", err)
	}
	return resp.Content(), nil
}

func (c *Client) rawCall(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (*ds4.ChatResponse, error) {
	return c.active().chat("").
		Thinking(false).
		System(systemPrompt).
		User(userPrompt).
		MaxTokens(maxTokens).
		DoWithContext(ctx)
}

// maxTokensUpperBound returns the provider-reported maximum only for a 400
// max_tokens range error and only when it lowers the original request.
func maxTokensUpperBound(err error, requested int) (int, bool) {
	var apiErr *ds4.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		return 0, false
	}

	matches := maxTokensRangePattern.FindStringSubmatch(apiErr.Message)
	if len(matches) != 2 {
		return 0, false
	}
	maxAllowed, parseErr := strconv.Atoi(matches[1])
	if parseErr != nil || maxAllowed < 1 || maxAllowed >= requested {
		return 0, false
	}
	return maxAllowed, true
}

// applyThinking maps the platform's "none"/"low"/"high"/"max" reasoning
// effort onto ds4's Thinking toggle plus ReasoningEffort field. "none" is an
// alias for disabled thinking with no effort field sent at all.
func applyThinking(b *ds4.ChatBuilder, effort string) {
	if effort == "" || effort == registry.ReasoningNone {
		b.Thinking(false)
		return
	}
	b.Thinking(true)
	b.ReasoningEffort(effort)
}

// objectArguments returns arguments as a JSON object. The Messages API carries
// them as one, so a call cut off while it was generated would otherwise fail
// every later request of its session.
func objectArguments(arguments string) string {
	var object map[string]json.RawMessage
	if strings.TrimSpace(arguments) == "" || json.Unmarshal([]byte(arguments), &object) == nil && object != nil {
		return arguments
	}
	wrapped, _ := json.Marshal(map[string]string{"invalid_arguments": arguments})
	return string(wrapped)
}

func store2ds4(m store.ChatMessage) ds4.Message {
	msg := ds4.Message{
		Role:             m.Role,
		Content:          m.Content,
		ReasoningContent: m.ReasoningContent,
		ToolCallID:       m.ToolCallID,
	}
	// A tool-calling reasoning sequence must replay the full assistant
	// message, tool_calls included, or the API can reject the next call.
	if len(m.ToolCalls) > 0 {
		_ = json.Unmarshal(m.ToolCalls, &msg.ToolCalls)
		for i := range msg.ToolCalls {
			msg.ToolCalls[i].Function.Arguments = objectArguments(msg.ToolCalls[i].Function.Arguments)
		}
	}
	return msg
}
