package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

const (
	defaultStreamIdleTimeout = 5 * time.Minute
	maxLocalRefusedAttempts  = 2
)

// defaultHTTPCli is used when Driver.Client is nil. It bounds connection setup
// and response headers without setting a total Client.Timeout so long streaming
// and reasoning turns are governed by stream idle/stall detection instead.
var defaultHTTPCli = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
	CheckRedirect: withinServer,
}

// withinServer follows a redirect only on the server the request was meant for, or to its encrypted address. net/http forwards every header but the standard credentials to another host, which would hand it x-api-key and the headers of a model or an MCP server.
func withinServer(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if !strings.EqualFold(first.Host, req.URL.Host) || first.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("the server redirects to another address: %s", req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

type streamStallError struct {
	after time.Duration
}

func (e *streamStallError) Error() string {
	return fmt.Sprintf("model stream stalled with no progress for %s", e.after.Round(time.Millisecond))
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type chatToolCall struct {
	ID        string
	Name      string
	Arguments string
}

type chatUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	CachedTokens     int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	CostUSD          float64
	HasCost          bool
}

type chatResponse struct {
	Message      map[string]any
	Items        []map[string]any
	Text         string
	Thinking     string
	ToolCalls    []chatToolCall
	Usage        chatUsage
	FinishReason string
	Refusal      string
	WireBody     []byte
	// SteerEnds holds 1-based offsets inside Items immediately following each
	// user item accepted mid-stream via OpenAI Responses WebSocket steering.
	SteerEnds []int
}

type apiError struct {
	Status     int
	Body       string
	Code       string
	Detail     string
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.Detail != "" {
		if e.Status > 0 {
			return fmt.Sprintf("HTTP %d: %s", e.Status, e.Detail)
		}
		return e.Detail
	}
	if e.Status > 0 {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return "model request failed"
}

var (
	reOverflow     = regexp.MustCompile(`(?i)context[_ ](?:length|window).*(?:exceed|limit)|exceeds.*context (?:window|length)|maximum context|prompt (?:is )?too long|input token count.*exceeds|maximum prompt length|exceeded model token limit|context window exceeds|reduce the length of the messages|exceeds the available context size|exceeded the model's context size`)
	reRate         = regexp.MustCompile(`(?i)rate limit|too many requests|throttl`)
	reUnpaired     = regexp.MustCompile("(?i)`tool_use` ids were found without `tool_result` blocks|No tool output found for function call|must be followed by tool messages responding to each|number of function response parts|not the same number of function calls and responses")
	reToolPairErr  = regexp.MustCompile("(?i)no tool call found for function call output|unexpected .*`?tool_use_id`?.*`?tool_result`?|tool_result.*without.*tool_use|messages with role ['\"]?tool['\"]? must be a response to a prec?ee?ding message with ['\"]?tool_calls['\"]?|tool_call_id.*not found|did not have response messages|unmatched tool|tool_use_id.*does not match|corresponding.*(?:tool_use|tool_call)")
	reImageErr     = regexp.MustCompile(`(?i)(?:image_url|input_image).*(?:not supported|unsupported|invalid|only supported)|(?:does not|doesn't|do not|not)\s+support.*(?:image|vision|multimodal)|(?:invalid|unsupported|corrupt|malformed|cannot decode|could not process|failed to process|unable to process).*(?:image|base64.*image|image_url|media_type)|image(?:s|\s+input)?.*(?:too large|exceeds.*(?:size|dimension|pixel|limit)|not supported|unsupported|invalid format|media_?type|cannot be processed|could not be processed)|(?:multimodal|vision).*(?:not supported|unsupported)`)
	reReasoningErr = regexp.MustCompile(`(?i)(?:invalid|corrupt|missing|malformed|expired|unsupported|unexpected|cannot|could not|failed to).*(?:redacted_thinking|reasoning_content|reasoning_details|thought_signature|reasoning\s+(?:item|block)|thinking\s+block|signature.*thinking)|(?:redacted_thinking|reasoning_content|reasoning_details|thought_signature|thinking\s+block).*(?:invalid|corrupt|missing|malformed|expired|unsupported|unexpected|required|cannot be modified|not allowed|must be)|(?:messages|input)(?:\[\d+\]|\.\d+).*(?:thinking|reasoning)|decrypt.*encrypted_content|encrypted_content.*decrypt|(?:invalid|corrupt|malformed|expired).*encrypted_content|thinking.*(?:block|blocks).*(?:modified|cannot|invalid|must|signature)|reasoning.*(?:item|block|content|details).*(?:invalid|unsupported|rejected|unexpected)`)
	reMsgPath      = regexp.MustCompile(`(?i)\b(?:messages|input)(?:\[\d+\]|\.\d+)(?:\.content)?(?:\s|:|$)`)
	reSchema       = regexp.MustCompile(`(?i)\b(?:missing field|invalid type|unknown variant|unknown field)\b`)
)

var nonRetryableCodes = map[string]bool{
	"insufficient_quota":         true,
	"quota_exceeded":             true,
	"usage_limit_reached":        true,
	"billing_hard_limit_reached": true,
	"invalid_api_key":            true,
	"authentication_error":       true,
	"permission_error":           true,
	"invalid_request_error":      true,
	"context_length_exceeded":    true,
	"model_not_found":            true,
	"content_policy_violation":   true,
}

func (e *apiError) isOverflow() bool {
	if reRate.MatchString(e.Body) {
		return false
	}
	return e.Status == http.StatusRequestEntityTooLarge ||
		e.Code == "context_length_exceeded" ||
		reOverflow.MatchString(e.Body)
}

func (e *apiError) rejectsTranscriptEdit() bool {
	if e.isOverflow() {
		return false
	}
	if e.Status == http.StatusBadRequest {
		return true
	}
	if e.Status == http.StatusUnprocessableEntity {
		return reMsgPath.MatchString(e.Detail) && reSchema.MatchString(e.Detail)
	}
	if e.Status == http.StatusOK && (e.Code == "validation_error" || e.Code == "invalid_request_error") {
		low := strings.ToLower(e.Detail)
		return strings.Contains(low, "no tool call found for function call output") || reUnpaired.MatchString(e.Detail)
	}
	return false
}

func (e *apiError) isSelfHealableStatus() bool {
	if e.Status != http.StatusBadRequest && e.Status != http.StatusUnprocessableEntity && e.Status != http.StatusOK {
		return false
	}
	if e.isOverflow() || reRate.MatchString(e.Body) {
		return false
	}
	switch e.Code {
	case "insufficient_quota", "quota_exceeded", "usage_limit_reached", "billing_hard_limit_reached",
		"invalid_api_key", "authentication_error", "permission_error", "rate_limit_error",
		"model_not_found", "content_policy_violation", "overloaded_error":
		return false
	}
	return true
}

func (e *apiError) isToolPairError() bool {
	if !e.isSelfHealableStatus() {
		return false
	}
	return reUnpaired.MatchString(e.Body) || reToolPairErr.MatchString(e.Body) ||
		reUnpaired.MatchString(e.Detail) || reToolPairErr.MatchString(e.Detail)
}

func (e *apiError) isImageError() bool {
	if !e.isSelfHealableStatus() {
		return false
	}
	return reImageErr.MatchString(e.Body) || reImageErr.MatchString(e.Detail)
}

func (e *apiError) isReasoningError() bool {
	if !e.isSelfHealableStatus() {
		return false
	}
	return reReasoningErr.MatchString(e.Body) || reReasoningErr.MatchString(e.Detail)
}

func (e *apiError) retryable() bool {
	if e.Code != "" && nonRetryableCodes[e.Code] {
		return false
	}
	if e.isOverflow() {
		return false
	}
	switch e.Code {
	case "overloaded_error", "rate_limit_error", "api_error", "server_error", "service_unavailable":
		return true
	}
	if e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout || e.Status >= 500 {
		return true
	}
	return false
}

type modelKey struct {
	endpoint string
	model    string
}

// thinkingOff reports whether an effort asks for no thinking at all, which is not the same as no effort.
func thinkingOff(effort string) bool {
	e := strings.ToLower(strings.TrimSpace(effort))
	return e == "off" || e == "none"
}

// thinkingKey is where a client notes that a model refused an effort. Off has a place of its own: a model that cannot stop thinking may still take levels.
func thinkingKey(key modelKey, effort string) modelKey {
	if thinkingOff(effort) {
		key.model += "\x00off"
	}
	return key
}

func modelCapabilityKey(m ModelConfig) modelKey {
	return modelKey{
		endpoint: m.endpoint(),
		model:    strings.TrimSpace(m.Model),
	}
}

type chatClient struct {
	httpClient        *http.Client
	streamIdleTimeout time.Duration

	mu                     sync.Mutex
	noStreamOptions        map[modelKey]bool
	noReasoningEffort      map[modelKey]bool
	noServiceTier          map[modelKey]bool
	useMaxCompletionTokens map[modelKey]bool
	noMaxTokens            map[modelKey]bool
	noCacheControl         map[modelKey]bool
}

var _ apiProvider = (*chatClient)(nil)

func (c *chatClient) API() API { return APIChat }

func (c *chatClient) Complete(ctx context.Context, req chatRequest) (*chatResponse, error) {
	return c.complete(ctx, req)
}

func (c *chatClient) idleTimeout() time.Duration {
	if c.streamIdleTimeout > 0 {
		return c.streamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

func (c *chatClient) streamOptionsDisabled(m ModelConfig) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noStreamOptions[modelCapabilityKey(m)]
}

func (c *chatClient) disableStreamOptions(m ModelConfig) {
	c.mu.Lock()
	if c.noStreamOptions == nil {
		c.noStreamOptions = map[modelKey]bool{}
	}
	c.noStreamOptions[modelCapabilityKey(m)] = true
	c.mu.Unlock()
}

func (c *chatClient) reasoningEffortDisabled(m ModelConfig, effort string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noReasoningEffort[thinkingKey(modelCapabilityKey(m), effort)]
}

func (c *chatClient) disableReasoningEffort(m ModelConfig, effort string) {
	c.mu.Lock()
	if c.noReasoningEffort == nil {
		c.noReasoningEffort = map[modelKey]bool{}
	}
	c.noReasoningEffort[thinkingKey(modelCapabilityKey(m), effort)] = true
	c.mu.Unlock()
}

func (c *chatClient) serviceTierDisabled(m ModelConfig) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noServiceTier[modelCapabilityKey(m)]
}

func (c *chatClient) disableServiceTier(m ModelConfig) {
	c.mu.Lock()
	if c.noServiceTier == nil {
		c.noServiceTier = map[modelKey]bool{}
	}
	c.noServiceTier[modelCapabilityKey(m)] = true
	c.mu.Unlock()
}

func (c *chatClient) maxCompletionTokensPreferred(m ModelConfig) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.useMaxCompletionTokens[modelCapabilityKey(m)]
}

func (c *chatClient) preferMaxCompletionTokens(m ModelConfig) {
	c.mu.Lock()
	if c.useMaxCompletionTokens == nil {
		c.useMaxCompletionTokens = map[modelKey]bool{}
	}
	c.useMaxCompletionTokens[modelCapabilityKey(m)] = true
	c.mu.Unlock()
}

func (c *chatClient) maxTokensDisabled(m ModelConfig) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noMaxTokens[modelCapabilityKey(m)]
}

func (c *chatClient) disableMaxTokens(m ModelConfig) {
	c.mu.Lock()
	if c.noMaxTokens == nil {
		c.noMaxTokens = map[modelKey]bool{}
	}
	c.noMaxTokens[modelCapabilityKey(m)] = true
	c.mu.Unlock()
}

func (c *chatClient) cacheControlDisabled(m ModelConfig) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noCacheControl[modelCapabilityKey(m)]
}

func (c *chatClient) disableCacheControl(m ModelConfig) {
	c.mu.Lock()
	if c.noCacheControl == nil {
		c.noCacheControl = map[modelKey]bool{}
	}
	c.noCacheControl[modelCapabilityKey(m)] = true
	c.mu.Unlock()
}

type chatRequest struct {
	Model           ModelConfig
	System          string
	Items           []map[string]any
	Tools           []toolDef
	Effort          string
	Tier            string
	SessionID       string
	WorkDir         string
	SessionDir      string
	RequestEnds     []int
	OnText          func(delta string)
	OnThink         func(delta string)
	OnSteerAccepted func(p agent.Prompt)
	OnSteerRejected func(p agent.Prompt)
}

func (c *chatClient) complete(ctx context.Context, req chatRequest) (*chatResponse, error) {
	ep := req.Model.endpoint()
	return completeWithRetry(ctx, ep, req,
		func(ctx context.Context, attemptReq chatRequest) (*chatResponse, error) {
			return c.completeOnce(ctx, attemptReq)
		},
		func(ae *apiError) bool {
			low := strings.ToLower(ae.Body)
			if !c.streamOptionsDisabled(req.Model) && strings.Contains(low, "stream_options") {
				c.disableStreamOptions(req.Model)
				return true
			}
			if !c.serviceTierDisabled(req.Model) && strings.TrimSpace(req.Tier) != "" && strings.Contains(low, "service_tier") {
				c.disableServiceTier(req.Model)
				return true
			}
			if req.Model.MaxTokens > 0 && !c.maxTokensDisabled(req.Model) {
				if !c.maxCompletionTokensPreferred(req.Model) && strings.Contains(low, "max_completion_tokens") {
					c.preferMaxCompletionTokens(req.Model)
					return true
				}
				if strings.Contains(low, "max_tokens") || strings.Contains(low, "max_completion_tokens") {
					c.disableMaxTokens(req.Model)
					return true
				}
			}
			if !c.cacheControlDisabled(req.Model) && isOpenRouterAnthropic(req.Model) && strings.Contains(low, "cache_control") {
				c.disableCacheControl(req.Model)
				return true
			}
			if !c.reasoningEffortDisabled(req.Model, req.Effort) && strings.TrimSpace(req.Effort) != "" && !ae.isReasoningError() && mentionsThinkingParam(low) {
				c.disableReasoningEffort(req.Model, req.Effort)
				return true
			}
			return false
		},
	)
}

func mentionsThinkingParam(low string) bool {
	for _, kw := range []string{"reasoning_effort", "enable_thinking", "reasoning_split", "prompt_mode", "thinking", "reasoning"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

type chatVendor string

const (
	vendorOpenAI     chatVendor = "openai"
	vendorOpenRouter chatVendor = "openrouter"
	vendorDeepSeek   chatVendor = "deepseek"
	vendorQwen       chatVendor = "qwen"
	vendorKimi       chatVendor = "kimi"
	vendorGLM        chatVendor = "glm"
	vendorMiniMax    chatVendor = "minimax"
	vendorGemini     chatVendor = "gemini"
	vendorGrok       chatVendor = "grok"
	vendorGroq       chatVendor = "groq"
	vendorMistral    chatVendor = "mistral"
	vendorDoubao     chatVendor = "doubao"
	vendorOllama     chatVendor = "ollama"
)

func detectChatVendor(provider, baseURL, model string) chatVendor {
	prov := strings.ToLower(strings.TrimSpace(provider))
	host := ""
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	m := strings.ToLower(strings.TrimSpace(model))
	baseModel := m
	if idx := strings.LastIndex(baseModel, "/"); idx >= 0 {
		baseModel = baseModel[idx+1:]
	}

	switch {
	case prov == "ollama":
		// It takes the same field for whatever model it runs.
		return vendorOllama
	case strings.Contains(host, "openrouter.ai") || strings.Contains(prov, "openrouter"):
		return vendorOpenRouter
	case strings.Contains(host, "groq.com") || prov == "groq":
		return vendorGroq
	case strings.Contains(host, "generativelanguage.googleapis.com") || strings.Contains(prov, "gemini") || strings.Contains(prov, "google") || strings.HasPrefix(baseModel, "gemini-"):
		return vendorGemini
	case strings.Contains(host, "api.x.ai") || strings.Contains(prov, "xai") || strings.Contains(prov, "grok") || strings.HasPrefix(baseModel, "grok-"):
		return vendorGrok
	case strings.Contains(host, "deepseek") || strings.Contains(prov, "deepseek") || strings.HasPrefix(baseModel, "deepseek-"):
		return vendorDeepSeek
	case strings.Contains(host, "dashscope") || strings.Contains(prov, "qwen") || strings.Contains(prov, "dashscope") || strings.HasPrefix(baseModel, "qwen") || strings.HasPrefix(baseModel, "qwq"):
		return vendorQwen
	case strings.Contains(host, "moonshot") || strings.Contains(prov, "kimi") || strings.Contains(prov, "moonshot") || strings.HasPrefix(baseModel, "kimi") || strings.HasPrefix(baseModel, "moonshot"):
		return vendorKimi
	case strings.Contains(host, "bigmodel.cn") || strings.Contains(host, "z.ai") || strings.Contains(prov, "glm") || strings.Contains(prov, "zhipu") || strings.HasPrefix(baseModel, "glm-"):
		return vendorGLM
	case strings.Contains(host, "minimax") || strings.Contains(prov, "minimax") || strings.HasPrefix(baseModel, "minimax"):
		return vendorMiniMax
	case strings.Contains(host, "mistral.ai") || strings.Contains(prov, "mistral") || strings.HasPrefix(baseModel, "mistral") || strings.HasPrefix(baseModel, "magistral"):
		return vendorMistral
	case strings.Contains(host, "volces.com") || strings.Contains(prov, "doubao") || strings.Contains(prov, "volcengine") || strings.HasPrefix(baseModel, "doubao-"):
		return vendorDoubao
	default:
		return vendorOpenAI
	}
}

func applyChatThinkingDialect(payload map[string]any, mc ModelConfig, effort string) {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" {
		return
	}
	off := thinkingOff(e)
	vendor := detectChatVendor(mc.Provider, mc.BaseURL, mc.Model)
	m := strings.ToLower(strings.TrimSpace(mc.Model))
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}

	switch vendor {
	case vendorOpenRouter:
		if off {
			payload["reasoning"] = map[string]any{"enabled": false}
		} else {
			payload["reasoning"] = map[string]any{"effort": e}
		}
	case vendorDeepSeek:
		if off {
			payload["thinking"] = map[string]any{"type": "disabled"}
		} else {
			payload["thinking"] = map[string]any{"type": "enabled"}
		}
	case vendorQwen:
		payload["enable_thinking"] = !off
	case vendorKimi:
		if off {
			payload["thinking"] = map[string]any{"type": "disabled"}
		} else {
			payload["thinking"] = map[string]any{"type": "enabled"}
		}
	case vendorGLM:
		if off {
			payload["thinking"] = map[string]any{"type": "disabled"}
		} else {
			payload["thinking"] = map[string]any{"type": "enabled"}
		}
	case vendorMiniMax:
		if !off {
			payload["reasoning_split"] = true
		}
	case vendorGemini:
		mapped := e
		switch e {
		case "off", "none":
			mapped = "none"
		case "max", "xhigh":
			mapped = "high"
		}
		payload["reasoning_effort"] = mapped
	case vendorGrok:
		if strings.HasPrefix(m, "grok-3-mini") && !off {
			if e == "low" || e == "minimal" {
				payload["reasoning_effort"] = "low"
			} else {
				payload["reasoning_effort"] = "high"
			}
		}
	case vendorGroq:
		if off {
			payload["reasoning_effort"] = "none"
		} else {
			payload["reasoning_effort"] = e
		}
	case vendorMistral:
		if strings.HasPrefix(m, "magistral") {
			if !off {
				payload["prompt_mode"] = "reasoning"
			}
		} else if !off {
			payload["reasoning_effort"] = e
		}
	case vendorDoubao:
		if off {
			payload["thinking"] = map[string]any{"type": "disabled"}
		} else {
			payload["reasoning_effort"] = e
		}
	default:
		if off {
			// Many of these models think unless they are told not to. One that does not know the word refuses it and is asked again without.
			e = "none"
		}
		payload["reasoning_effort"] = e
	}
}

func isOpenRouter(mc ModelConfig) bool {
	if strings.Contains(strings.ToLower(strings.TrimSpace(mc.Provider)), "openrouter") {
		return true
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(mc.BaseURL)), "openrouter.ai")
}

func isOpenRouterAnthropic(mc ModelConfig) bool {
	if !isOpenRouter(mc) {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mc.Model)), "anthropic/")
}

func attachChatCacheControl(msg map[string]any) bool {
	if msg == nil {
		return false
	}
	cc := map[string]any{"type": "ephemeral"}
	switch content := msg["content"].(type) {
	case string:
		if strings.TrimSpace(content) == "" {
			return false
		}
		msg["content"] = []any{
			map[string]any{
				"type":          "text",
				"text":          content,
				"cache_control": cc,
			},
		}
		return true
	case []any:
		for i := len(content) - 1; i >= 0; i-- {
			part, ok := content[i].(map[string]any)
			if !ok {
				continue
			}
			typ, _ := part["type"].(string)
			switch typ {
			case "text":
				if txt, _ := part["text"].(string); strings.TrimSpace(txt) == "" {
					continue
				}
				cp := deepCloneMap(part)
				cp["cache_control"] = cc
				parts := append([]any(nil), content...)
				parts[i] = cp
				msg["content"] = parts
				return true
			case "image_url":
				cp := deepCloneMap(part)
				cp["cache_control"] = cc
				parts := append([]any(nil), content...)
				parts[i] = cp
				msg["content"] = parts
				return true
			}
		}
	}
	return false
}

func (c *chatClient) completeOnce(ctx context.Context, req chatRequest) (*chatResponse, error) {
	openRouter := isOpenRouter(req.Model)
	injectORCache := openRouter && isOpenRouterAnthropic(req.Model) && !c.cacheControlDisabled(req.Model)

	messages := make([]map[string]any, 0, len(req.Items)+1)
	if strings.TrimSpace(req.System) != "" {
		sysMsg := map[string]any{
			"role":    "system",
			"content": req.System,
		}
		if injectORCache {
			attachChatCacheControl(sysMsg)
		}
		messages = append(messages, sysMsg)
	}
	normItems := normalizeSendItemsWithScope(req.Items, req.WorkDir, req.SessionDir)
	if injectORCache {
		for i := len(normItems) - 1; i >= 0; i-- {
			if attachChatCacheControl(normItems[i]) {
				break
			}
		}
	}
	messages = append(messages, normItems...)

	payload := map[string]any{
		"model":    strings.TrimSpace(req.Model.Model),
		"messages": messages,
		"stream":   true,
	}
	if !c.streamOptionsDisabled(req.Model) {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			}
		}
		payload["tools"] = tools
	}
	if !c.reasoningEffortDisabled(req.Model, req.Effort) {
		applyChatThinkingDialect(payload, req.Model, req.Effort)
	}
	if tier := strings.TrimSpace(req.Tier); tier != "" && !c.serviceTierDisabled(req.Model) {
		payload["service_tier"] = tier
	}
	if req.Model.MaxTokens > 0 && !c.maxTokensDisabled(req.Model) {
		if c.maxCompletionTokensPreferred(req.Model) {
			payload["max_completion_tokens"] = req.Model.MaxTokens
		} else {
			payload["max_tokens"] = req.Model.MaxTokens
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, req.Model.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	if openRouter && strings.TrimSpace(req.SessionID) != "" && !hasHeader(req.Model.Headers, "x-session-id") {
		httpReq.Header.Set("x-session-id", strings.TrimSpace(req.SessionID))
	}
	if key := strings.TrimSpace(req.Model.APIKey); key != "" && !hasHeader(req.Model.Headers, "Authorization") {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	applyCustomHeaders(httpReq.Header, req.Model.Headers)

	client := c.httpClient
	if client == nil {
		client = defaultHTTPCli
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, parseAPIError(resp.StatusCode, string(raw), resp.Header.Get("Retry-After"))
	}

	var parsed *chatResponse
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return nil, err
		}
		parsed, err = parseJSONCompletion(raw, req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	} else {
		parsed, err = readSSECompletion(ctx, resp.Body, reqCancel, c.idleTimeout(), req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	}
	parsed.WireBody = body
	return parsed, nil
}

type callSlot struct {
	id       string
	name     string
	args     strings.Builder
	extras   map[string]any
	fnExtras map[string]any
}

func mergeVendorExtras(dst map[string]any, src map[string]any, skip map[string]bool) map[string]any {
	for k, v := range src {
		if skip[k] {
			continue
		}
		if dst == nil {
			dst = map[string]any{}
		}
		if subSrc, ok := v.(map[string]any); ok {
			if subDst, ok := dst[k].(map[string]any); ok {
				dst[k] = mergeVendorExtras(subDst, subSrc, nil)
				continue
			}
			dst[k] = deepCloneMap(subSrc)
			continue
		}
		dst[k] = deepCloneAny(v)
	}
	return dst
}

var (
	toolCallStdKeys = map[string]bool{"index": true, "id": true, "type": true, "function": true}
	toolFnStdKeys   = map[string]bool{"name": true, "arguments": true}
)

func readSSECompletion(ctx context.Context, r io.ReadCloser, cancelReq context.CancelFunc, idleTimeout time.Duration, onThink, onText func(string)) (*chatResponse, error) {
	if idleTimeout <= 0 {
		idleTimeout = defaultStreamIdleTimeout
	}
	watch := newStreamWatchdog(ctx, idleTimeout, func() {
		if cancelReq != nil {
			cancelReq()
		}
		_ = r.Close()
	})
	defer watch.stop()

	var (
		content          strings.Builder
		reasoning        strings.Builder
		reasoningDetails []map[string]any
		msgExtras        map[string]any
		calls            = map[int]*callSlot{}
		usage            chatUsage
		finishReason     string
		refusal          strings.Builder
		sawEvent         bool
		rawFallback      bytes.Buffer
	)

	br := bufio.NewReaderSize(r, 64*1024)
	var dataLines []string
	flush := func() (done bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		data := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if data == "" {
			return false, nil
		}
		if data == "[DONE]" {
			watch.kick()
			return true, nil
		}
		sawEvent = true
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, nil
		}
		if errObj, ok := chunk["error"]; ok && errObj != nil {
			watch.kick()
			raw, _ := json.Marshal(map[string]any{"error": errObj})
			return false, parseAPIError(http.StatusOK, string(raw), "")
		}
		progressed := false
		if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
			usage = parseUsage(u)
			progressed = true
		}
		choices, _ := chunk["choices"].([]any)
		for _, chAny := range choices {
			ch, _ := chAny.(map[string]any)
			if ch == nil {
				continue
			}
			if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
				finishReason = fr
				progressed = true
			}
			delta, _ := ch["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			if rf, ok := delta["refusal"].(string); ok && rf != "" {
				refusal.WriteString(rf)
				progressed = true
			}
			if rd, ok := delta["reasoning_details"].([]any); ok && len(rd) > 0 {
				reasoningDetails = mergeReasoningDetails(reasoningDetails, rd)
				progressed = true
			}
			for _, extraKey := range []string{"extra_content", "thought_signature"} {
				if v, ok := delta[extraKey]; ok && v != nil {
					msgExtras = mergeVendorExtras(msgExtras, map[string]any{extraKey: v}, nil)
					progressed = true
				}
			}
			if piece := firstString(delta["reasoning_content"], delta["reasoning"]); piece != "" {
				reasoning.WriteString(piece)
				progressed = true
				if onThink != nil {
					onThink(piece)
				}
			}
			if piece, ok := delta["content"].(string); ok && piece != "" {
				content.WriteString(piece)
				progressed = true
				if onText != nil {
					onText(piece)
				}
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, tcAny := range tcs {
					tc, _ := tcAny.(map[string]any)
					if tc == nil {
						continue
					}
					idx := len(calls)
					if n, ok := jsonInt(tc["index"]); ok {
						idx = n
					}
					slot := calls[idx]
					if slot == nil {
						slot = &callSlot{}
						calls[idx] = slot
					}
					if id, ok := tc["id"].(string); ok && id != "" {
						slot.id = id
						progressed = true
					}
					prevExtraLen := len(slot.extras)
					slot.extras = mergeVendorExtras(slot.extras, tc, toolCallStdKeys)
					if len(slot.extras) != prevExtraLen {
						progressed = true
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && name != "" {
							slot.name += name
							progressed = true
						}
						if args, ok := fn["arguments"].(string); ok && args != "" {
							slot.args.WriteString(args)
							progressed = true
						}
						slot.fnExtras = mergeVendorExtras(slot.fnExtras, fn, toolFnStdKeys)
					}
				}
			}
		}
		if progressed {
			watch.kick()
		}
		return false, nil
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if !sawEvent && rawFallback.Len() < 1<<20 {
				rawFallback.WriteString(line)
			}
			switch {
			case trimmed == "":
				done, ferr := flush()
				if ferr != nil {
					return nil, ferr
				}
				if done {
					goto assembled
				}
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " "))
			case strings.HasPrefix(trimmed, ":"):
				// SSE comment / keep-alive; intentionally does not reset stall timer.
			default:
				if !sawEvent {
					watch.kick()
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if watch.stalled() {
				return nil, &streamStallError{after: idleTimeout}
			}
			if errors.Is(err, io.EOF) {
				if _, ferr := flush(); ferr != nil {
					return nil, ferr
				}
				break
			}
			return nil, err
		}
	}

assembled:
	// Some servers send plain JSON without Content-Type: application/json.
	if !sawEvent && rawFallback.Len() > 0 {
		raw := bytes.TrimSpace(rawFallback.Bytes())
		if len(raw) > 0 && raw[0] == '{' {
			return parseJSONCompletion(raw, onThink, onText)
		}
	}

	return buildChatResponse(content.String(), reasoning.String(), reasoningDetails, msgExtras, calls, usage, finishReason, refusal.String()), nil
}

func parseJSONCompletion(raw []byte, onThink, onText func(string)) (*chatResponse, error) {
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("unexpected response: %w", err)
	}
	if errObj, ok := data["error"]; ok && errObj != nil {
		return nil, parseAPIError(http.StatusOK, string(raw), "")
	}
	choices, _ := data["choices"].([]any)
	if len(choices) == 0 {
		return nil, errors.New("the model response has no choices")
	}
	ch, _ := choices[0].(map[string]any)
	msg, _ := ch["message"].(map[string]any)
	if msg == nil {
		return nil, errors.New("the model response has no message")
	}
	text := contentText(msg["content"])
	think := firstString(msg["reasoning_content"], msg["reasoning"])
	if think != "" && onThink != nil {
		onThink(think)
	}
	if text != "" && onText != nil {
		onText(text)
	}
	var details []map[string]any
	if rd, ok := msg["reasoning_details"].([]any); ok {
		details = mergeReasoningDetails(nil, rd)
	}
	var msgExtras map[string]any
	for _, extraKey := range []string{"extra_content", "thought_signature"} {
		if v, ok := msg[extraKey]; ok && v != nil {
			msgExtras = mergeVendorExtras(msgExtras, map[string]any{extraKey: v}, nil)
		}
	}
	calls := map[int]*callSlot{}
	if tcs, ok := msg["tool_calls"].([]any); ok {
		for i, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			if tc == nil {
				continue
			}
			slot := &callSlot{}
			if id, ok := tc["id"].(string); ok {
				slot.id = id
			}
			slot.extras = mergeVendorExtras(slot.extras, tc, toolCallStdKeys)
			if fn, ok := tc["function"].(map[string]any); ok {
				slot.name, _ = fn["name"].(string)
				if args, ok := fn["arguments"].(string); ok {
					slot.args.WriteString(args)
				}
				slot.fnExtras = mergeVendorExtras(slot.fnExtras, fn, toolFnStdKeys)
			}
			calls[i] = slot
		}
	}
	u, _ := data["usage"].(map[string]any)
	finishReason, _ := ch["finish_reason"].(string)
	refusal, _ := msg["refusal"].(string)
	return buildChatResponse(text, think, details, msgExtras, calls, parseUsage(u), finishReason, refusal), nil
}

func buildChatResponse(text, think string, reasoningDetails []map[string]any, msgExtras map[string]any, rawCalls map[int]*callSlot, usage chatUsage, finishReason, refusal string) *chatResponse {
	// Sort tool calls by index so multi-call turns preserve order.
	indices := make([]int, 0, len(rawCalls))
	for idx := range rawCalls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	var (
		calls       []chatToolCall
		msgToolCall []any
	)
	for _, idx := range indices {
		slot := rawCalls[idx]
		id := slot.id
		if id == "" {
			id = fmt.Sprintf("call_%d", idx)
		}
		args := slot.args.String()
		if args == "" {
			args = "{}"
		}
		calls = append(calls, chatToolCall{ID: id, Name: slot.name, Arguments: args})
		fnObj := map[string]any{
			"name":      slot.name,
			"arguments": args,
		}
		for k, v := range slot.fnExtras {
			fnObj[k] = v
		}
		tcObj := map[string]any{
			"id":       id,
			"type":     "function",
			"function": fnObj,
		}
		for k, v := range slot.extras {
			tcObj[k] = v
		}
		msgToolCall = append(msgToolCall, tcObj)
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": text,
	}
	if len(msgToolCall) > 0 {
		msg["tool_calls"] = msgToolCall
	}
	if think != "" {
		msg["reasoning_content"] = think
	}
	if len(reasoningDetails) > 0 {
		arr := make([]any, len(reasoningDetails))
		for i, d := range reasoningDetails {
			arr[i] = d
		}
		msg["reasoning_details"] = arr
	}
	for k, v := range msgExtras {
		msg[k] = v
	}
	if refusal == "" && finishReason == "content_filter" {
		refusal = "content_filter"
	}
	return &chatResponse{
		Message:      msg,
		Items:        []map[string]any{msg},
		Text:         text,
		Thinking:     think,
		ToolCalls:    calls,
		Usage:        usage,
		FinishReason: finishReason,
		Refusal:      refusal,
	}
}

func (c *chatClient) BuildUserItem(text string, images []agent.Image) map[string]any {
	return buildUserItem(text, images)
}

func (c *chatClient) BuildHarnessItem(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

func (c *chatClient) AppendToolResult(items []map[string]any, callID, output string) []map[string]any {
	return append(items, map[string]any{
		"role":         "tool",
		"tool_call_id": callID,
		"content":      output,
	})
}

func (c *chatClient) PairOpenCalls(items []map[string]any) ([]map[string]any, int) {
	answered := map[string]bool{}
	for _, it := range items {
		if it["role"] == "tool" {
			if id, ok := it["tool_call_id"].(string); ok {
				answered[id] = true
			}
		}
	}
	added := 0
	var repaired []map[string]any
	for _, it := range items {
		repaired = append(repaired, it)
		if it["role"] != "assistant" {
			continue
		}
		tcs, _ := it["tool_calls"].([]any)
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			id, _ := tc["id"].(string)
			if id == "" || answered[id] {
				continue
			}
			repaired = append(repaired, map[string]any{
				"role":         "tool",
				"tool_call_id": id,
				"content":      noToolResultNote,
			})
			answered[id] = true
			added++
		}
	}
	return repaired, added
}

// RepairToolPairs drops dangling or duplicate tool messages and fills in
// synthetic error results immediately after any assistant tool_calls lacking one.
func (c *chatClient) RepairToolPairs(items []map[string]any) ([]map[string]any, int) {
	var (
		out       = make([]map[string]any, 0, len(items))
		openOrder []string
		openSet   = map[string]bool{}
		changes   int
	)
	flushOpen := func() {
		for _, id := range openOrder {
			if !openSet[id] {
				continue
			}
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": id,
				"content":      noToolResultNote,
			})
			delete(openSet, id)
			changes++
		}
		openOrder = nil
	}

	for _, it := range items {
		role, _ := it["role"].(string)
		if role == "tool" {
			id, _ := it["tool_call_id"].(string)
			if id != "" && openSet[id] {
				out = append(out, deepCloneMap(it))
				delete(openSet, id)
				continue
			}
			changes++
			continue
		}

		flushOpen()
		cp := deepCloneMap(it)
		out = append(out, cp)
		if role == "assistant" {
			if tcs, ok := cp["tool_calls"].([]any); ok {
				for _, tcAny := range tcs {
					tc, _ := tcAny.(map[string]any)
					id, _ := tc["id"].(string)
					if id == "" || openSet[id] {
						continue
					}
					openSet[id] = true
					openOrder = append(openOrder, id)
				}
			}
		}
	}
	flushOpen()
	return out, changes
}

// StripImages replaces inline image parts in Chat Completions messages with a
// plain-text placeholder.
func (c *chatClient) StripImages(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, len(items))
	stripped := 0
	for i, it := range items {
		cp := deepCloneMap(it)
		if parts, ok := cp["content"].([]any); ok {
			for j, pAny := range parts {
				pm, ok := pAny.(map[string]any)
				if !ok {
					continue
				}
				switch pm["type"] {
				case "image_url", "input_image", "image":
					parts[j] = map[string]any{"type": "text", "text": imageOmittedPlaceholder}
					stripped++
				}
			}
			cp["content"] = parts
		}
		out[i] = cp
	}
	return out, stripped
}

// StripReasoning removes reasoning fields, thought signatures, and thinking
// content blocks from Chat Completions messages.
func (c *chatClient) StripReasoning(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, len(items))
	stripped := 0
	for i, it := range items {
		cp := deepCloneMap(it)
		for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details", "thought_signature", "extra_content"} {
			if _, exists := cp[k]; exists {
				delete(cp, k)
				stripped++
			}
		}
		if tcs, ok := cp["tool_calls"].([]any); ok {
			for _, tcAny := range tcs {
				tc, ok := tcAny.(map[string]any)
				if !ok {
					continue
				}
				for _, k := range []string{"thought_signature", "extra_content"} {
					if _, exists := tc[k]; exists {
						delete(tc, k)
						stripped++
					}
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					for _, k := range []string{"thought_signature", "extra_content"} {
						if _, exists := fn[k]; exists {
							delete(fn, k)
							stripped++
						}
					}
				}
			}
		}
		if parts, ok := cp["content"].([]any); ok {
			kept := make([]any, 0, len(parts))
			for _, pAny := range parts {
				if pm, ok := pAny.(map[string]any); ok {
					switch pm["type"] {
					case "reasoning", "thinking", "redacted_thinking":
						stripped++
						continue
					}
				}
				kept = append(kept, pAny)
			}
			cp["content"] = kept
		}
		out[i] = cp
	}
	return out, stripped
}

func (c *chatClient) PrepareCompaction(items []map[string]any, keepTokens int64) *compactionPlan {
	return prepareCompaction(items, keepTokens)
}

func (c *chatClient) SerializeForSummary(items []map[string]any) string {
	return serializeForSummary(items)
}

func (c *chatClient) ImageHint(transcriptPath string) string {
	return fmt.Sprintf("To view an image, add it as an image_url part to %s; you will see it on the next turn.", transcriptPath)
}

func parseUsage(u map[string]any) chatUsage {
	if len(u) == 0 {
		return chatUsage{}
	}
	out := chatUsage{
		PromptTokens:     jsonInt64(u["prompt_tokens"]),
		CompletionTokens: jsonInt64(u["completion_tokens"]),
	}
	if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
		out.CachedTokens = jsonInt64(pd["cached_tokens"])
		if cw := jsonInt64(pd["cache_write_tokens"]); cw > 0 {
			out.CacheWriteTokens = cw
		}
	}
	if out.CachedTokens == 0 {
		out.CachedTokens = jsonInt64(u["prompt_cache_hit_tokens"])
	}
	if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
		out.ReasoningTokens = jsonInt64(cd["reasoning_tokens"])
	}
	if cost, ok := jsonFloat64(u["cost"]); ok && cost >= 0 {
		out.CostUSD = cost
		out.HasCost = true
	}
	return out
}

func mergeReasoningDetails(acc []map[string]any, incoming []any) []map[string]any {
	for _, raw := range incoming {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		idx, hasIdx := jsonInt(m["index"])
		if hasIdx && idx >= 0 && idx < len(acc) {
			dst := acc[idx]
			for k, v := range m {
				if k == "index" {
					continue
				}
				if s, ok := v.(string); ok {
					if prev, ok := dst[k].(string); ok {
						dst[k] = prev + s
						continue
					}
				}
				dst[k] = v
			}
			continue
		}
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		acc = append(acc, cp)
	}
	return acc
}

// normalizeSendItems converts transcript items into clean OpenAI Chat
// Completions messages, repairing shorthand image/text part shapes the model
// may have written when editing transcript.json.
func normalizeSendItems(items []map[string]any) []map[string]any {
	return normalizeSendItemsWithScope(items, "", "")
}

func normalizeSendItemsWithScope(items []map[string]any, workDir, sessionDir string) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		cp := make(map[string]any, len(item))
		for k, v := range item {
			cp[k] = v
		}
		if parts, ok := cp["content"].([]any); ok {
			norm := make([]any, 0, len(parts))
			for _, p := range parts {
				norm = append(norm, normalizePartWithScope(p, workDir, sessionDir))
			}
			cp["content"] = norm
		}
		out = append(out, cp)
	}
	return out
}

func normalizePartWithScope(p any, workDir, sessionDir string) any {
	m, ok := p.(map[string]any)
	if !ok {
		return p
	}
	kind, _ := m["type"].(string)
	switch kind {
	case "input_text", "output_text":
		if text, ok := m["text"].(string); ok {
			return map[string]any{"type": "text", "text": text}
		}
	case "image_url", "input_image", "image":
		u := extractImageURLWithScope(m, workDir, sessionDir)
		if u != "" {
			return map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}}
		}
		return map[string]any{"type": "text", "text": "[image unavailable]"}
	}
	return m
}

func extractImageURLWithScope(m map[string]any, workDir, sessionDir string) string {
	raw := rawImageURL(m)
	if raw == "" {
		return ""
	}
	return resolveImageURLForSession(raw, workDir, sessionDir)
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		if secs > 0 {
			return time.Duration(secs * float64(time.Second))
		}
		return 0
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func isLoopbackEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func isConnRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "connection refused") || strings.Contains(low, "actively refused")
}

func parseAPIError(status int, body, retryAfter string) *apiError {
	ae := &apiError{
		Status:     status,
		Body:       body,
		RetryAfter: parseRetryAfter(retryAfter, time.Now()),
	}
	var parsed any
	if json.Unmarshal([]byte(strings.TrimSpace(body)), &parsed) == nil {
		if arr, ok := parsed.([]any); ok && len(arr) > 0 {
			parsed = arr[0]
		}
		if obj, ok := parsed.(map[string]any); ok {
			inner := obj
			if e, ok := obj["error"].(map[string]any); ok {
				inner = e
			} else if s, ok := obj["error"].(string); ok && strings.TrimSpace(s) != "" {
				ae.Detail = strings.TrimSpace(s)
			}
			if code, ok := inner["code"].(string); ok {
				ae.Code = code
			} else if typ, ok := inner["type"].(string); ok {
				ae.Code = typ
			}
			if ae.Detail == "" {
				for _, k := range []string{"message", "detail", "error_description"} {
					if s, ok := inner[k].(string); ok && strings.TrimSpace(s) != "" {
						ae.Detail = strings.TrimSpace(s)
						break
					}
				}
			}
		}
	}
	if ae.Detail == "" {
		text, _ := truncateRunes(strings.TrimSpace(body), 400)
		ae.Detail = text
	}
	return ae
}

func retryBackoff(attempt int) time.Duration {
	base := 250 * time.Millisecond
	wait := float64(base) * math.Pow(2, float64(attempt))
	jitter := 0.9 + rand.Float64()*0.2
	return min(time.Duration(wait*jitter), 15*time.Second)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func firstString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

func jsonInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}

func jsonFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func contentText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, part := range x {
			if m, ok := part.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		return b.String()
	}
	return ""
}
