package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// API identifies the wire protocol spoken to a model endpoint.
type API string

const (
	// APIChat is the OpenAI-compatible Chat Completions API (the default when empty).
	APIChat API = "openai-chat"
	// APIResponses is the native OpenAI Responses API (HTTP SSE and WebSocket).
	APIResponses API = "openai-responses"
	// APIAnthropic is the native Anthropic Messages API.
	APIAnthropic API = "anthropic"
	// APIGateway routes automatically by model name: claude-* -> anthropic,
	// gemini-* -> openai-chat, everything else -> openai-responses.
	APIGateway API = "gateway"
)

// DefaultAnthropicBaseURL is used when an Anthropic ModelConfig leaves BaseURL empty.
const DefaultAnthropicBaseURL = "https://api.anthropic.com"

// resolveAPI resolves a configured API and model name into one of the three
// concrete wire protocols (APIChat, APIResponses, APIAnthropic).
func resolveAPI(api API, model string) API {
	switch API(strings.ToLower(strings.TrimSpace(string(api)))) {
	case APIResponses:
		return APIResponses
	case APIAnthropic:
		return APIAnthropic
	case APIGateway:
		return routeGatewayAPI(model)
	case "", APIChat:
		return APIChat
	default:
		return APIChat
	}
}

func routeGatewayAPI(model string) API {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	if strings.HasPrefix(m, "claude-") || strings.Contains(m, ".claude-") {
		return APIAnthropic
	}
	if strings.HasPrefix(m, "gemini-") {
		return APIChat
	}
	return APIResponses
}

const imageOmittedPlaceholder = "[image omitted: rejected by model API]"

// apiProvider abstracts the wire protocol and native transcript format so
// session, transcript, compaction, and prompt stay decoupled from any single API.
type apiProvider interface {
	API() API
	Complete(ctx context.Context, req chatRequest) (*chatResponse, error)
	BuildUserItem(text string, images []agent.Image) map[string]any
	BuildHarnessItem(text string) map[string]any
	AppendToolResult(items []map[string]any, callID, output string) []map[string]any
	PairOpenCalls(items []map[string]any) ([]map[string]any, int)
	RepairToolPairs(items []map[string]any) ([]map[string]any, int)
	StripImages(items []map[string]any) ([]map[string]any, int)
	StripReasoning(items []map[string]any) ([]map[string]any, int)
	PrepareCompaction(items []map[string]any, keepTokens int64) *compactionPlan
	SerializeForSummary(items []map[string]any) string
	ImageHint(transcriptPath string) string
}

// sessionUUID derives a deterministic RFC 4122 UUID string from a session cursor
// for providers (such as OpenAI Responses) that expect a UUID session_id header.
func sessionUUID(cursor string) string {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("agio-session:" + cursor))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// providerSet holds per-session protocol clients so capability caches (such as
// 400 parameter fallbacks and WebSocket downgrades) persist across turns.
type providerSet struct {
	chat      *chatClient
	responses *responsesClient
	anthropic *anthropicClient
}

func newProviderSet(httpCli *http.Client, idleTimeout time.Duration) *providerSet {
	return &providerSet{
		chat: &chatClient{
			httpClient:        httpCli,
			streamIdleTimeout: idleTimeout,
		},
		responses: &responsesClient{
			httpClient:        httpCli,
			streamIdleTimeout: idleTimeout,
		},
		anthropic: &anthropicClient{
			httpClient:        httpCli,
			streamIdleTimeout: idleTimeout,
		},
	}
}

func (p *providerSet) configure(httpCli *http.Client, idleTimeout time.Duration) {
	if p.chat == nil {
		p.chat = &chatClient{}
	}
	if p.responses == nil {
		p.responses = &responsesClient{}
	}
	if p.anthropic == nil {
		p.anthropic = &anthropicClient{}
	}
	p.chat.httpClient = httpCli
	p.chat.streamIdleTimeout = idleTimeout
	p.responses.httpClient = httpCli
	p.responses.streamIdleTimeout = idleTimeout
	p.anthropic.httpClient = httpCli
	p.anthropic.streamIdleTimeout = idleTimeout
}

func (p *providerSet) forAPI(api API) apiProvider {
	switch resolveAPI(api, "") {
	case APIResponses:
		if p.responses == nil {
			p.responses = &responsesClient{}
		}
		return p.responses
	case APIAnthropic:
		if p.anthropic == nil {
			p.anthropic = &anthropicClient{}
		}
		return p.anthropic
	default:
		if p.chat == nil {
			p.chat = &chatClient{}
		}
		return p.chat
	}
}

func providerForAPI(api API) apiProvider {
	switch resolveAPI(api, "") {
	case APIResponses:
		return &responsesClient{}
	case APIAnthropic:
		return &anthropicClient{}
	default:
		return &chatClient{}
	}
}

func applyCustomHeaders(h http.Header, headers map[string]string) {
	for k, v := range headers {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		h.Set(k, v)
	}
}

func hasHeader(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return true
		}
	}
	return false
}

// completeWithRetry runs a streaming model request with bounded exponential
// backoff, loopback fast-fail, and protocol-specific HTTP 400 degradation.
// It never silently retries once partial text or thinking has been streamed.
func completeWithRetry(
	ctx context.Context,
	endpoint string,
	req chatRequest,
	doOnce func(context.Context, chatRequest) (*chatResponse, error),
	onBadRequest func(*apiError) bool,
) (*chatResponse, error) {
	const maxRetries = 4
	local := isLoopbackEndpoint(endpoint)
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var emitted bool
		attemptReq := req
		if req.OnText != nil {
			attemptReq.OnText = func(delta string) {
				emitted = true
				req.OnText(delta)
			}
		}
		if req.OnThink != nil {
			attemptReq.OnThink = func(delta string) {
				emitted = true
				req.OnThink(delta)
			}
		}

		resp, err := doOnce(ctx, attemptReq)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if emitted {
			return nil, err
		}

		var ae *apiError
		if errors.As(err, &ae) {
			if ae.Status == http.StatusBadRequest && onBadRequest != nil && onBadRequest(ae) {
				attempt--
				continue
			}
			if !ae.retryable() {
				return nil, ae
			}
		} else if local && isConnRefused(err) && attempt+1 >= maxLocalRefusedAttempts {
			return nil, err
		}
		lastErr = err
		if attempt == maxRetries {
			break
		}
		wait := retryBackoff(attempt)
		if ae != nil && ae.RetryAfter > 0 {
			wait = min(ae.RetryAfter, 30*time.Second)
		}
		if err := sleepContext(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// streamWatchdog aborts a streaming read if ctx is cancelled or if no
// meaningful progress arrives within idleTimeout.
type streamWatchdog struct {
	stalledFlag atomic.Bool
	resetCh     chan struct{}
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func newStreamWatchdog(ctx context.Context, idleTimeout time.Duration, onCancel func()) *streamWatchdog {
	if idleTimeout <= 0 {
		idleTimeout = defaultStreamIdleTimeout
	}
	w := &streamWatchdog{
		resetCh: make(chan struct{}, 1),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	go func() {
		defer close(w.doneCh)
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-w.stopCh:
				return
			case <-ctx.Done():
				if onCancel != nil {
					onCancel()
				}
				return
			case <-w.resetCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				w.stalledFlag.Store(true)
				if onCancel != nil {
					onCancel()
				}
				return
			}
		}
	}()
	return w
}

func (w *streamWatchdog) kick() {
	select {
	case w.resetCh <- struct{}{}:
	default:
	}
}

func (w *streamWatchdog) stalled() bool { return w.stalledFlag.Load() }

func (w *streamWatchdog) stop() {
	close(w.stopCh)
	<-w.doneCh
}

func itemsToRawMessages(items []map[string]any) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(items))
	for i, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			return nil, err
		}
		out[i] = json.RawMessage(b)
	}
	return out, nil
}

func rawMessagesToItems(raw []json.RawMessage) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		var m map[string]any
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, err
		}
		if m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}
