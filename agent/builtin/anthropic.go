package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

const defaultAnthropicVersion = "2023-06-01"

type anthropicCap struct {
	noOutputConfig     bool
	noAdaptiveThinking bool
	noThinking         bool
	noThinkingOff      bool
	noCacheControl     bool
}

type anthropicClient struct {
	httpClient        *http.Client
	streamIdleTimeout time.Duration

	mu   sync.Mutex
	caps map[modelKey]anthropicCap
}

var _ apiProvider = (*anthropicClient)(nil)

func (c *anthropicClient) API() API { return APIAnthropic }

func (c *anthropicClient) idleTimeout() time.Duration {
	if c.streamIdleTimeout > 0 {
		return c.streamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

func anthropicEndpoint(m ModelConfig) string {
	base := strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if base == "" {
		base = DefaultAnthropicBaseURL
	}
	if strings.HasSuffix(base, "/v1/messages") || strings.HasSuffix(base, "/messages") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/messages"
	}
	return base + "/v1/messages"
}

func anthropicModelKey(m ModelConfig) modelKey {
	return modelKey{
		endpoint: anthropicEndpoint(m),
		model:    strings.TrimSpace(m.Model),
	}
}

func (c *anthropicClient) capFor(key modelKey) anthropicCap {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps[key]
}

func (c *anthropicClient) updateCap(key modelKey, fn func(*anthropicCap)) {
	c.mu.Lock()
	if c.caps == nil {
		c.caps = map[modelKey]anthropicCap{}
	}
	cap := c.caps[key]
	fn(&cap)
	c.caps[key] = cap
	c.mu.Unlock()
}

func defaultAnthropicMaxTokens(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	if strings.Contains(m, "claude-3-5") || strings.Contains(m, "claude-3.5") || strings.HasPrefix(m, "claude-3-opus") || strings.HasPrefix(m, "claude-3-sonnet") || strings.HasPrefix(m, "claude-3-haiku") {
		return 8192
	}
	return 16384
}

func mapAnthropicEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "minimal":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "max", "xhigh":
		return "max"
	default:
		return strings.ToLower(strings.TrimSpace(effort))
	}
}

func anthropicBudgetForEffort(effort string, maxTokens int) int {
	budget := 8192
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "minimal":
		budget = 2048
	case "medium":
		budget = 4096
	case "high":
		budget = 8192
	case "max", "xhigh":
		budget = 12288
	}
	if maxTokens > 0 && budget >= maxTokens {
		budget = max(maxTokens/2, 1024)
	}
	if budget < 1024 {
		budget = 1024
	}
	return budget
}

func (c *anthropicClient) Complete(ctx context.Context, req chatRequest) (*chatResponse, error) {
	ep := anthropicEndpoint(req.Model)
	key := anthropicModelKey(req.Model)

	return completeWithRetry(ctx, ep, req,
		func(ctx context.Context, attemptReq chatRequest) (*chatResponse, error) {
			return c.completeOnce(ctx, ep, key, attemptReq)
		},
		func(ae *apiError) bool {
			return c.handleBadRequest(key, req, ae)
		},
	)
}

func (c *anthropicClient) handleBadRequest(key modelKey, req chatRequest, ae *apiError) bool {
	low := strings.ToLower(ae.Body)
	cap := c.capFor(key)

	if !cap.noCacheControl && strings.Contains(low, "cache_control") {
		c.updateCap(key, func(cp *anthropicCap) { cp.noCacheControl = true })
		return true
	}

	effort := strings.ToLower(strings.TrimSpace(req.Effort))
	if effort == "" || ae.isReasoningError() {
		return false
	}
	if thinkingOff(effort) {
		if cap.noThinkingOff || !strings.Contains(low, "thinking") {
			return false
		}
		c.updateCap(key, func(cp *anthropicCap) { cp.noThinkingOff = true })
		return true
	}

	mentionsOutputCfg := strings.Contains(low, "output_config") || strings.Contains(low, "effort")
	mentionsAdaptive := strings.Contains(low, "adaptive")
	mentionsThinking := strings.Contains(low, "thinking") || strings.Contains(low, "budget_tokens")

	if !cap.noOutputConfig && mentionsOutputCfg && !mentionsAdaptive && !mentionsThinking {
		c.updateCap(key, func(cp *anthropicCap) { cp.noOutputConfig = true })
		return true
	}
	if !cap.noAdaptiveThinking && mentionsAdaptive {
		c.updateCap(key, func(cp *anthropicCap) {
			cp.noAdaptiveThinking = true
			if mentionsOutputCfg {
				cp.noOutputConfig = true
			}
		})
		return true
	}
	if !cap.noOutputConfig && mentionsOutputCfg {
		c.updateCap(key, func(cp *anthropicCap) { cp.noOutputConfig = true })
		return true
	}
	if !cap.noThinking && mentionsThinking {
		c.updateCap(key, func(cp *anthropicCap) {
			cp.noThinking = true
			cp.noAdaptiveThinking = true
			cp.noOutputConfig = true
		})
		return true
	}
	return false
}

func (c *anthropicClient) completeOnce(ctx context.Context, ep string, key modelKey, req chatRequest) (*chatResponse, error) {
	maxTokens := req.Model.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens(req.Model.Model)
	}
	cap := c.capFor(key)
	messages, itemToMsg := normalizeAnthropicMessagesWithScope(req.Items, req.WorkDir, req.SessionDir)

	payload := map[string]any{
		"model":      strings.TrimSpace(req.Model.Model),
		"messages":   messages,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	sys := strings.TrimSpace(req.System)
	if !cap.noCacheControl {
		msgBudget := 3
		if sys != "" {
			payload["system"] = []any{
				map[string]any{
					"type":          "text",
					"text":          sys,
					"cache_control": map[string]any{"type": "ephemeral"},
				},
			}
		}
		applyAnthropicCacheBreakpoints(messages, itemToMsg, req.RequestEnds, msgBudget)
	} else if sys != "" {
		payload["system"] = sys
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": t.Parameters,
			}
		}
		payload["tools"] = tools
	}

	effort := strings.ToLower(strings.TrimSpace(req.Effort))
	if thinkingOff(effort) {
		if !cap.noThinkingOff {
			payload["thinking"] = map[string]any{"type": "disabled"}
		}
	} else if effort != "" {
		if !cap.noThinking {
			if !cap.noAdaptiveThinking {
				payload["thinking"] = map[string]any{"type": "adaptive"}
				if !cap.noOutputConfig {
					payload["output_config"] = map[string]any{"effort": mapAnthropicEffort(effort)}
				}
			} else if maxTokens > 1024 {
				payload["thinking"] = map[string]any{
					"type":          "enabled",
					"budget_tokens": anthropicBudgetForEffort(effort, maxTokens),
				}
			}
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ep, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	if !hasHeader(req.Model.Headers, "anthropic-version") {
		httpReq.Header.Set("anthropic-version", defaultAnthropicVersion)
	}
	if apiKey := strings.TrimSpace(req.Model.APIKey); apiKey != "" &&
		!hasHeader(req.Model.Headers, "Authorization") &&
		!hasHeader(req.Model.Headers, "x-api-key") {
		httpReq.Header.Set("x-api-key", apiKey)
	}
	applyCustomHeaders(httpReq.Header, req.Model.Headers)

	cli := c.httpClient
	if cli == nil {
		cli = defaultHTTPCli
	}
	resp, err := cli.Do(httpReq)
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
		parsed, err = parseAnthropicJSON(raw, req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	} else {
		parsed, err = readAnthropicSSE(ctx, resp.Body, reqCancel, c.idleTimeout(), req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	}
	parsed.WireBody = body
	return parsed, nil
}

// sendKeepalive replays a previous Anthropic wire request body with stream=false
// and max_tokens=1 to keep prompt cache entries warm during long shell commands.
func (c *anthropicClient) sendKeepalive(ctx context.Context, mc ModelConfig, wireBody []byte) (*chatResponse, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(wireBody, &raw); err != nil {
		return nil, err
	}
	raw["stream"] = json.RawMessage("false")
	raw["max_tokens"] = json.RawMessage("1")
	body, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicEndpoint(mc), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if !hasHeader(mc.Headers, "anthropic-version") {
		httpReq.Header.Set("anthropic-version", defaultAnthropicVersion)
	}
	if apiKey := strings.TrimSpace(mc.APIKey); apiKey != "" &&
		!hasHeader(mc.Headers, "Authorization") &&
		!hasHeader(mc.Headers, "x-api-key") {
		httpReq.Header.Set("x-api-key", apiKey)
	}
	applyCustomHeaders(httpReq.Header, mc.Headers)

	cli := c.httpClient
	if cli == nil {
		cli = defaultHTTPCli
	}
	resp, err := cli.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		errRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, parseAPIError(resp.StatusCode, string(errRaw), resp.Header.Get("Retry-After"))
	}
	respRaw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return parseAnthropicJSON(respRaw, nil, nil)
}

func applyAnthropicCacheBreakpoints(messages []map[string]any, itemToMsg []int, requestEnds []int, maxBreakpoints int) {
	if len(messages) == 0 || maxBreakpoints <= 0 {
		return
	}
	selected := map[int]bool{}
	placed := 0
	mark := func(msgIdx int) bool {
		if placed >= maxBreakpoints || msgIdx < 0 || msgIdx >= len(messages) || selected[msgIdx] {
			return false
		}
		if attachAnthropicCacheControl(messages[msgIdx]) {
			selected[msgIdx] = true
			placed++
			return true
		}
		return false
	}

	// Always try to place a breakpoint on the latest cacheable message first.
	for i := len(messages) - 1; i >= 0; i-- {
		if mark(i) {
			break
		}
	}

	// Fill remaining rolling breakpoints from the most recent recorded request ends.
	for i := len(requestEnds) - 1; i >= 0 && placed < maxBreakpoints; i-- {
		endIdx := requestEnds[i]
		if endIdx < 0 || endIdx >= len(itemToMsg) {
			continue
		}
		mIdx := itemToMsg[endIdx]
		for mIdx < 0 && endIdx > 0 {
			endIdx--
			mIdx = itemToMsg[endIdx]
		}
		if mIdx >= 0 {
			mark(mIdx)
		}
	}
}

func attachAnthropicCacheControl(msg map[string]any) bool {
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
			b, ok := content[i].(map[string]any)
			if !ok {
				continue
			}
			if !isAnthropicBlockCacheable(b) {
				continue
			}
			cp := deepCloneMap(b)
			cp["cache_control"] = cc
			blocks := append([]any(nil), content...)
			blocks[i] = cp
			msg["content"] = blocks
			return true
		}
	}
	return false
}

func isAnthropicBlockCacheable(b map[string]any) bool {
	typ, _ := b["type"].(string)
	switch typ {
	case "text":
		txt, _ := b["text"].(string)
		return strings.TrimSpace(txt) != ""
	case "image", "document", "tool_use", "tool_result":
		return true
	default:
		// thinking and redacted_thinking cannot carry cache_control.
		return false
	}
}

type anthropicBlockSlot struct {
	typ       string
	text      strings.Builder
	thinking  strings.Builder
	signature strings.Builder
	data      string // redacted_thinking
	toolID    string
	toolName  string
	toolInput map[string]any
	inputJSON strings.Builder
}

func readAnthropicSSE(ctx context.Context, r io.ReadCloser, cancelReq context.CancelFunc, idleTimeout time.Duration, onThink, onText func(string)) (*chatResponse, error) {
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
		blocks       = map[int]*anthropicBlockSlot{}
		usage        chatUsage
		rawInputTok  int64
		finishReason string
		refusal      string
		sawEvent     bool
		rawFallback  bytes.Buffer
	)

	ensureBlock := func(idx int) *anthropicBlockSlot {
		b := blocks[idx]
		if b == nil {
			b = &anthropicBlockSlot{}
			blocks[idx] = b
		}
		return b
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var (
		eventName string
		dataLines []string
	)

	flush := func() (done bool, err error) {
		if len(dataLines) == 0 {
			eventName = ""
			return false, nil
		}
		data := strings.TrimSpace(strings.Join(dataLines, "\n"))
		evName := eventName
		dataLines = dataLines[:0]
		eventName = ""
		if data == "" {
			return false, nil
		}
		var ev map[string]any
		if uerr := json.Unmarshal([]byte(data), &ev); uerr != nil {
			return false, nil
		}
		sawEvent = true
		typ, _ := ev["type"].(string)
		if typ == "" {
			typ = evName
		}

		switch typ {
		case "ping":
			// Anthropic keep-alive ping: intentionally does NOT reset stall timer.
			return false, nil

		case "error":
			watch.kick()
			raw, _ := json.Marshal(ev)
			return false, parseAPIError(http.StatusOK, string(raw), "")

		case "message_start":
			watch.kick()
			if msg, ok := ev["message"].(map[string]any); ok {
				if u, ok := msg["usage"].(map[string]any); ok {
					rawInputTok = jsonInt64(u["input_tokens"])
					usage.CachedTokens = jsonInt64(u["cache_read_input_tokens"])
					usage.CacheWriteTokens = jsonInt64(u["cache_creation_input_tokens"])
					usage.PromptTokens = rawInputTok + usage.CachedTokens + usage.CacheWriteTokens
					if outTok := jsonInt64(u["output_tokens"]); outTok > 0 {
						usage.CompletionTokens = outTok
					}
					if cost, ok := jsonFloat64(u["cost"]); ok && cost >= 0 {
						usage.CostUSD = cost
						usage.HasCost = true
					}
				}
			}
			return false, nil

		case "content_block_start":
			watch.kick()
			idx, ok := jsonInt(ev["index"])
			if !ok {
				idx = len(blocks)
			}
			cb, _ := ev["content_block"].(map[string]any)
			if cb == nil {
				return false, nil
			}
			slot := ensureBlock(idx)
			slot.typ, _ = cb["type"].(string)
			switch slot.typ {
			case "text":
				if txt, ok := cb["text"].(string); ok && txt != "" {
					slot.text.WriteString(txt)
					if onText != nil {
						onText(txt)
					}
				}
			case "thinking":
				if thk, ok := cb["thinking"].(string); ok && thk != "" {
					slot.thinking.WriteString(thk)
					if onThink != nil {
						onThink(thk)
					}
				}
				if sig, ok := cb["signature"].(string); ok && sig != "" {
					slot.signature.WriteString(sig)
				}
			case "redacted_thinking":
				if d, ok := cb["data"].(string); ok {
					slot.data = d
				}
			case "tool_use":
				slot.toolID, _ = cb["id"].(string)
				slot.toolName, _ = cb["name"].(string)
				if inp, ok := cb["input"].(map[string]any); ok && len(inp) > 0 {
					slot.toolInput = deepCloneMap(inp)
				}
			}
			return false, nil

		case "content_block_delta":
			idx, ok := jsonInt(ev["index"])
			if !ok {
				idx = max(len(blocks)-1, 0)
			}
			delta, _ := ev["delta"].(map[string]any)
			if delta == nil {
				return false, nil
			}
			slot := ensureBlock(idx)
			progressed := false
			switch delta["type"] {
			case "text_delta":
				if txt, ok := delta["text"].(string); ok && txt != "" {
					if slot.typ == "" {
						slot.typ = "text"
					}
					slot.text.WriteString(txt)
					progressed = true
					if onText != nil {
						onText(txt)
					}
				}
			case "thinking_delta":
				if thk, ok := delta["thinking"].(string); ok && thk != "" {
					if slot.typ == "" {
						slot.typ = "thinking"
					}
					slot.thinking.WriteString(thk)
					progressed = true
					if onThink != nil {
						onThink(thk)
					}
				}
			case "signature_delta":
				if sig, ok := delta["signature"].(string); ok && sig != "" {
					slot.signature.WriteString(sig)
					progressed = true
				}
			case "input_json_delta":
				if pj, ok := delta["partial_json"].(string); ok && pj != "" {
					slot.inputJSON.WriteString(pj)
					progressed = true
				}
			}
			if progressed {
				watch.kick()
			}
			return false, nil

		case "content_block_stop":
			watch.kick()
			return false, nil

		case "message_delta":
			watch.kick()
			if delta, ok := ev["delta"].(map[string]any); ok {
				if sr, ok := delta["stop_reason"].(string); ok && sr != "" {
					switch sr {
					case "end_turn", "stop_sequence":
						finishReason = "stop"
					case "tool_use":
						finishReason = "tool_calls"
					case "max_tokens":
						finishReason = "length"
					case "refusal":
						refusal = "refusal"
					default:
						finishReason = sr
					}
				}
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				if outTok := jsonInt64(u["output_tokens"]); outTok > 0 {
					usage.CompletionTokens = outTok
				}
				if inTok := jsonInt64(u["input_tokens"]); inTok > 0 {
					rawInputTok = inTok
				}
				if cr := jsonInt64(u["cache_read_input_tokens"]); cr > 0 {
					usage.CachedTokens = cr
				}
				if cw := jsonInt64(u["cache_creation_input_tokens"]); cw > 0 {
					usage.CacheWriteTokens = cw
				}
				if totalIn := rawInputTok + usage.CachedTokens + usage.CacheWriteTokens; totalIn > 0 {
					usage.PromptTokens = totalIn
				}
				if cost, ok := jsonFloat64(u["cost"]); ok && cost >= 0 {
					usage.CostUSD = cost
					usage.HasCost = true
				}
			}
			return false, nil

		case "message_stop":
			watch.kick()
			return true, nil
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
			case strings.HasPrefix(trimmed, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " "))
			case strings.HasPrefix(trimmed, ":"):
				// SSE comment: does not reset stall timer.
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
	if !sawEvent && rawFallback.Len() > 0 {
		raw := bytes.TrimSpace(rawFallback.Bytes())
		if len(raw) > 0 && raw[0] == '{' {
			return parseAnthropicJSON(raw, onThink, onText)
		}
	}
	return buildAnthropicResponse(blocks, usage, finishReason, refusal), nil
}

func parseAnthropicJSON(raw []byte, onThink, onText func(string)) (*chatResponse, error) {
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("unexpected anthropic response: %w", err)
	}
	if data["type"] == "error" || data["error"] != nil {
		return nil, parseAPIError(http.StatusOK, string(raw), "")
	}
	blocks := map[int]*anthropicBlockSlot{}
	if content, ok := data["content"].([]any); ok {
		for i, cAny := range content {
			cb, ok := cAny.(map[string]any)
			if !ok {
				continue
			}
			slot := &anthropicBlockSlot{}
			slot.typ, _ = cb["type"].(string)
			switch slot.typ {
			case "text":
				if txt, ok := cb["text"].(string); ok {
					slot.text.WriteString(txt)
					if txt != "" && onText != nil {
						onText(txt)
					}
				}
			case "thinking":
				if thk, ok := cb["thinking"].(string); ok {
					slot.thinking.WriteString(thk)
					if thk != "" && onThink != nil {
						onThink(thk)
					}
				}
				if sig, ok := cb["signature"].(string); ok {
					slot.signature.WriteString(sig)
				}
			case "redacted_thinking":
				slot.data, _ = cb["data"].(string)
			case "tool_use":
				slot.toolID, _ = cb["id"].(string)
				slot.toolName, _ = cb["name"].(string)
				if inp, ok := cb["input"].(map[string]any); ok {
					slot.toolInput = deepCloneMap(inp)
				}
			}
			blocks[i] = slot
		}
	}

	var usage chatUsage
	if u, ok := data["usage"].(map[string]any); ok {
		inTok := jsonInt64(u["input_tokens"])
		usage.CachedTokens = jsonInt64(u["cache_read_input_tokens"])
		usage.CacheWriteTokens = jsonInt64(u["cache_creation_input_tokens"])
		usage.PromptTokens = inTok + usage.CachedTokens + usage.CacheWriteTokens
		usage.CompletionTokens = jsonInt64(u["output_tokens"])
		if cost, ok := jsonFloat64(u["cost"]); ok && cost >= 0 {
			usage.CostUSD = cost
			usage.HasCost = true
		}
	}

	finishReason := "stop"
	refusal := ""
	if sr, ok := data["stop_reason"].(string); ok {
		switch sr {
		case "tool_use":
			finishReason = "tool_calls"
		case "max_tokens":
			finishReason = "length"
		case "refusal":
			refusal = "refusal"
		}
	}
	return buildAnthropicResponse(blocks, usage, finishReason, refusal), nil
}

func buildAnthropicResponse(rawBlocks map[int]*anthropicBlockSlot, usage chatUsage, finishReason, refusal string) *chatResponse {
	indices := make([]int, 0, len(rawBlocks))
	for idx := range rawBlocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	var (
		contentBlocks []any
		calls         []chatToolCall
		textBuf       strings.Builder
		thinkBuf      strings.Builder
	)

	for _, idx := range indices {
		slot := rawBlocks[idx]
		switch slot.typ {
		case "thinking":
			thk := slot.thinking.String()
			sig := slot.signature.String()
			if thk != "" {
				if thinkBuf.Len() > 0 {
					thinkBuf.WriteString("\n\n")
				}
				thinkBuf.WriteString(thk)
			}
			if thk != "" && sig != "" {
				contentBlocks = append(contentBlocks, map[string]any{
					"type":      "thinking",
					"thinking":  thk,
					"signature": sig,
				})
			}
		case "redacted_thinking":
			if slot.data != "" {
				contentBlocks = append(contentBlocks, map[string]any{
					"type": "redacted_thinking",
					"data": slot.data,
				})
			}
		case "text":
			txt := slot.text.String()
			textBuf.WriteString(txt)
			if txt != "" {
				contentBlocks = append(contentBlocks, map[string]any{
					"type": "text",
					"text": txt,
				})
			}
		case "tool_use":
			id := slot.toolID
			if id == "" {
				id = fmt.Sprintf("toolu_%d", idx)
			}
			var (
				inputObj = map[string]any{}
				argsJSON = "{}"
			)
			if raw := strings.TrimSpace(slot.inputJSON.String()); raw != "" {
				argsJSON = raw
				var parsed map[string]any
				if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
					inputObj = parsed
				}
			} else if len(slot.toolInput) > 0 {
				inputObj = slot.toolInput
				if raw, err := json.Marshal(inputObj); err == nil {
					argsJSON = string(raw)
				}
			}
			calls = append(calls, chatToolCall{
				ID:        id,
				Name:      slot.toolName,
				Arguments: argsJSON,
			})
			contentBlocks = append(contentBlocks, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  slot.toolName,
				"input": inputObj,
			})
		}
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": contentBlocks,
	}
	if finishReason == "" {
		if len(calls) > 0 {
			finishReason = "tool_calls"
		} else {
			finishReason = "stop"
		}
	}

	return &chatResponse{
		Message:      msg,
		Items:        []map[string]any{msg},
		Text:         textBuf.String(),
		Thinking:     thinkBuf.String(),
		ToolCalls:    calls,
		Usage:        usage,
		FinishReason: finishReason,
		Refusal:      refusal,
	}
}

// normalizeAnthropicMessages prepares transcript items for the Anthropic
// Messages API: resolves frozen or allowed local images to base64 sources,
// filters unsigned or empty thinking blocks, and merges adjacent same-role messages.
func normalizeAnthropicMessages(items []map[string]any) []map[string]any {
	msgs, _ := normalizeAnthropicMessagesWithScope(items, "", "")
	return msgs
}

func normalizeAnthropicMessagesWithMap(items []map[string]any) ([]map[string]any, []int) {
	return normalizeAnthropicMessagesWithScope(items, "", "")
}

func normalizeAnthropicMessagesWithScope(items []map[string]any, workDir, sessionDir string) ([]map[string]any, []int) {
	itemToMsg := make([]int, len(items))
	for i := range itemToMsg {
		itemToMsg[i] = -1
	}
	out := make([]map[string]any, 0, len(items))
	for i, it := range items {
		norm := normalizeSingleAnthropicItem(it, workDir, sessionDir)
		if norm == nil {
			continue
		}
		role, _ := norm["role"].(string)
		if role == "" {
			role = "user"
		}
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]
			merged := append(toAnthropicBlocks(prev["content"]), toAnthropicBlocks(norm["content"])...)
			if role == "user" {
				merged = orderUserBlocksToolResultsFirst(merged)
			}
			prev["content"] = merged
			itemToMsg[i] = len(out) - 1
			continue
		}
		cp := deepCloneMap(norm)
		cp["role"] = role
		if role == "user" {
			if blocks, ok := cp["content"].([]any); ok {
				cp["content"] = orderUserBlocksToolResultsFirst(blocks)
			}
		}
		out = append(out, cp)
		itemToMsg[i] = len(out) - 1
	}
	return out, itemToMsg
}

func normalizeSingleAnthropicItem(it map[string]any, workDir, sessionDir string) map[string]any {
	role, _ := it["role"].(string)
	if role != "assistant" {
		role = "user"
	}
	switch c := it["content"].(type) {
	case string:
		return map[string]any{"role": role, "content": c}
	case []any:
		blocks := make([]any, 0, len(c))
		for _, bAny := range c {
			b, ok := bAny.(map[string]any)
			if !ok {
				continue
			}
			if norm := normalizeAnthropicBlock(b, role == "assistant", workDir, sessionDir); norm != nil {
				blocks = append(blocks, norm)
			}
		}
		if len(blocks) == 0 {
			return nil
		}
		return map[string]any{"role": role, "content": blocks}
	default:
		if txt := contentText(it["content"]); txt != "" {
			return map[string]any{"role": role, "content": txt}
		}
	}
	return nil
}

func normalizeAnthropicBlock(b map[string]any, assistant bool, workDir, sessionDir string) map[string]any {
	kind, _ := b["type"].(string)
	switch kind {
	case "thinking":
		if !assistant {
			return nil
		}
		thk, _ := b["thinking"].(string)
		sig, _ := b["signature"].(string)
		if thk == "" || sig == "" {
			// Anthropic rejects unsigned or empty thinking blocks.
			return nil
		}
		return map[string]any{"type": "thinking", "thinking": thk, "signature": sig}

	case "redacted_thinking":
		if !assistant {
			return nil
		}
		data, _ := b["data"].(string)
		if data == "" {
			return nil
		}
		return map[string]any{"type": "redacted_thinking", "data": data}

	case "text", "input_text", "output_text":
		txt, _ := b["text"].(string)
		if txt == "" {
			return nil
		}
		return map[string]any{"type": "text", "text": txt}

	case "image", "image_url", "input_image":
		return normalizeAnthropicImageBlock(b, workDir, sessionDir)

	case "tool_use":
		id, _ := b["id"].(string)
		name, _ := b["name"].(string)
		inp, _ := b["input"].(map[string]any)
		if inp == nil {
			inp = map[string]any{}
		}
		return map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  name,
			"input": deepCloneMap(inp),
		}

	case "tool_result":
		cp := deepCloneMap(b)
		delete(cp, "cache_control")
		return cp
	}
	cp := deepCloneMap(b)
	delete(cp, "cache_control")
	return cp
}

func normalizeAnthropicImageBlock(b map[string]any, workDir, sessionDir string) map[string]any {
	if src, ok := b["source"].(map[string]any); ok {
		if src["type"] == "base64" {
			if data, _ := src["data"].(string); data != "" {
				media, _ := src["media_type"].(string)
				if media == "" {
					media = "image/png"
				}
				return map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": media,
						"data":       data,
					},
				}
			}
		}
		if src["type"] == "url" {
			if raw, ok := src["url"].(string); ok {
				resolved := resolveImageURLForSession(raw, workDir, sessionDir)
				if resolved == "" {
					return map[string]any{"type": "text", "text": "[image unavailable]"}
				}
				return imageURLToAnthropicBlock(resolved)
			}
		}
	}
	if raw := rawImageURL(b); raw != "" {
		resolved := resolveImageURLForSession(raw, workDir, sessionDir)
		if resolved == "" {
			return map[string]any{"type": "text", "text": "[image unavailable]"}
		}
		return imageURLToAnthropicBlock(resolved)
	}
	return nil
}

func (c *anthropicClient) BuildUserItem(text string, images []agent.Image) map[string]any {
	if len(images) == 0 {
		return map[string]any{"role": "user", "content": text}
	}
	blocks := make([]any, 0, len(images)+1)
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, img := range images {
		if img.Data == "" && strings.TrimSpace(img.Path) != "" {
			blocks = append(blocks, map[string]any{
				"type": "image",
				"path": strings.TrimSpace(img.Path),
			})
			continue
		}
		mime := img.MimeType
		if mime == "" {
			mime = "image/png"
		}
		blocks = append(blocks, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mime,
				"data":       img.Data,
			},
		})
	}
	return map[string]any{"role": "user", "content": blocks}
}

func (c *anthropicClient) BuildHarnessItem(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

func (c *anthropicClient) AppendToolResult(items []map[string]any, callID, output string) []map[string]any {
	block := map[string]any{
		"type":        "tool_result",
		"tool_use_id": callID,
		"content":     output,
	}
	if len(items) > 0 {
		last := items[len(items)-1]
		if last["role"] == "user" && isPureToolResultMessage(last) {
			blocks, _ := last["content"].([]any)
			last["content"] = append(blocks, block)
			return items
		}
	}
	return append(items, map[string]any{
		"role":    "user",
		"content": []any{block},
	})
}

func isPureToolResultMessage(it map[string]any) bool {
	blocks, ok := it["content"].([]any)
	if !ok || len(blocks) == 0 {
		return false
	}
	for _, bAny := range blocks {
		b, ok := bAny.(map[string]any)
		if !ok || b["type"] != "tool_result" {
			return false
		}
	}
	return true
}

func anthropicItemHasToolResult(it map[string]any) bool {
	if it["role"] != "user" {
		return false
	}
	blocks, ok := it["content"].([]any)
	if !ok {
		return false
	}
	for _, bAny := range blocks {
		if b, ok := bAny.(map[string]any); ok && b["type"] == "tool_result" {
			return true
		}
	}
	return false
}

func (c *anthropicClient) PairOpenCalls(items []map[string]any) ([]map[string]any, int) {
	answered := map[string]bool{}
	for _, it := range items {
		if it["role"] != "user" {
			continue
		}
		if blocks, ok := it["content"].([]any); ok {
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok && b["type"] == "tool_result" {
					if id, ok := b["tool_use_id"].(string); ok && id != "" {
						answered[id] = true
					}
				}
			}
		}
	}

	added := 0
	var repaired []map[string]any
	for i := 0; i < len(items); i++ {
		it := items[i]
		repaired = append(repaired, it)
		if it["role"] != "assistant" {
			continue
		}
		blocks, ok := it["content"].([]any)
		if !ok {
			continue
		}
		var missing []any
		for _, bAny := range blocks {
			b, ok := bAny.(map[string]any)
			if !ok || b["type"] != "tool_use" {
				continue
			}
			id, _ := b["id"].(string)
			if id == "" || answered[id] {
				continue
			}
			missing = append(missing, map[string]any{
				"type":        "tool_result",
				"tool_use_id": id,
				"content":     noToolResultNote,
				"is_error":    true,
			})
			answered[id] = true
			added++
		}
		if len(missing) == 0 {
			continue
		}
		// Anthropic requires tool_result blocks in the immediately following
		// user message. If the next item is already a user message, merge into it.
		if i+1 < len(items) && items[i+1]["role"] == "user" {
			next := deepCloneMap(items[i+1])
			merged := orderUserBlocksToolResultsFirst(append(missing, toAnthropicBlocks(next["content"])...))
			next["content"] = merged
			repaired = append(repaired, next)
			i++
			continue
		}
		repaired = append(repaired, map[string]any{
			"role":    "user",
			"content": missing,
		})
	}
	return repaired, added
}

// RepairToolPairs removes dangling or duplicate tool_result blocks that do not
// match an immediately preceding assistant tool_use, and fills synthetic error
// tool_result blocks for any tool_use lacking a matching result.
func (c *anthropicClient) RepairToolPairs(items []map[string]any) ([]map[string]any, int) {
	var (
		out       = make([]map[string]any, 0, len(items))
		openOrder []string
		openSet   = map[string]bool{}
		changes   int
	)

	flushOpen := func() {
		if len(openSet) == 0 {
			openOrder = nil
			return
		}
		var missing []any
		for _, id := range openOrder {
			if !openSet[id] {
				continue
			}
			missing = append(missing, map[string]any{
				"type":        "tool_result",
				"tool_use_id": id,
				"content":     noToolResultNote,
				"is_error":    true,
			})
			delete(openSet, id)
			changes++
		}
		openOrder = nil
		if len(missing) == 0 {
			return
		}
		if len(out) > 0 && out[len(out)-1]["role"] == "user" {
			last := deepCloneMap(out[len(out)-1])
			last["content"] = orderUserBlocksToolResultsFirst(append(missing, toAnthropicBlocks(last["content"])...))
			out[len(out)-1] = last
			return
		}
		out = append(out, map[string]any{
			"role":    "user",
			"content": missing,
		})
	}

	for _, it := range items {
		role, _ := it["role"].(string)
		if role == "assistant" {
			flushOpen()
			cp := deepCloneMap(it)
			out = append(out, cp)
			if blocks, ok := cp["content"].([]any); ok {
				for _, bAny := range blocks {
					b, ok := bAny.(map[string]any)
					if !ok || b["type"] != "tool_use" {
						continue
					}
					id, _ := b["id"].(string)
					if id == "" || openSet[id] {
						continue
					}
					openSet[id] = true
					openOrder = append(openOrder, id)
				}
			}
			continue
		}

		// User message (adjacent user messages merge on the wire, so openSet
		// remains active across consecutive user items until the next assistant).
		cp := deepCloneMap(it)
		if blocks, ok := cp["content"].([]any); ok {
			kept := make([]any, 0, len(blocks))
			hadToolResult := false
			for _, bAny := range blocks {
				b, ok := bAny.(map[string]any)
				if ok && b["type"] == "tool_result" {
					hadToolResult = true
					id, _ := b["tool_use_id"].(string)
					if id != "" && openSet[id] {
						delete(openSet, id)
						kept = append(kept, b)
						continue
					}
					changes++
					continue
				}
				kept = append(kept, bAny)
			}
			if hadToolResult && len(kept) == 0 {
				continue
			}
			cp["content"] = kept
		}
		out = append(out, cp)
	}
	flushOpen()
	return out, changes
}

// StripImages replaces inline image blocks (including those nested inside
// tool_result content arrays) with a plain-text placeholder.
func (c *anthropicClient) StripImages(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, len(items))
	stripped := 0
	for i, it := range items {
		cp := deepCloneMap(it)
		if blocks, ok := cp["content"].([]any); ok {
			for j, bAny := range blocks {
				b, ok := bAny.(map[string]any)
				if !ok {
					continue
				}
				switch b["type"] {
				case "image", "image_url", "input_image":
					blocks[j] = map[string]any{"type": "text", "text": imageOmittedPlaceholder}
					stripped++
				case "tool_result":
					if sub, ok := b["content"].([]any); ok {
						for k, sbAny := range sub {
							sb, ok := sbAny.(map[string]any)
							if !ok {
								continue
							}
							switch sb["type"] {
							case "image", "image_url", "input_image":
								sub[k] = map[string]any{"type": "text", "text": imageOmittedPlaceholder}
								stripped++
							}
						}
						b["content"] = sub
					}
				}
			}
			cp["content"] = blocks
		}
		out[i] = cp
	}
	return out, stripped
}

// StripReasoning removes thinking, redacted_thinking, and reasoning blocks from
// Anthropic messages, dropping messages that become empty as a result.
func (c *anthropicClient) StripReasoning(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, 0, len(items))
	stripped := 0
	for _, it := range items {
		cp := deepCloneMap(it)
		if blocks, ok := cp["content"].([]any); ok {
			kept := make([]any, 0, len(blocks))
			removedHere := 0
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok {
					switch b["type"] {
					case "thinking", "redacted_thinking", "reasoning":
						stripped++
						removedHere++
						continue
					}
				}
				kept = append(kept, bAny)
			}
			if removedHere > 0 && len(kept) == 0 {
				continue
			}
			cp["content"] = kept
		}
		out = append(out, cp)
	}
	return out, stripped
}

var anthropicCompactionClassifier = compactionClassifier{
	summaryText: func(item map[string]any) string {
		if item["role"] != "user" || anthropicItemHasToolResult(item) {
			return ""
		}
		return contentText(item["content"])
	},
	isUserStart: func(item map[string]any) bool {
		if item["role"] != "user" || anthropicItemHasToolResult(item) {
			return false
		}
		txt := contentText(item["content"])
		return !strings.HasPrefix(txt, "[harness]") && !strings.HasPrefix(txt, compactionPrefix)
	},
	isAssistant: func(item map[string]any) bool {
		return item["role"] == "assistant"
	},
	callsAndResults: func(item map[string]any) (calls, results []string) {
		blocks, ok := item["content"].([]any)
		if !ok {
			return nil, nil
		}
		switch item["role"] {
		case "assistant":
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok && b["type"] == "tool_use" {
					if id, ok := b["id"].(string); ok && id != "" {
						calls = append(calls, id)
					}
				}
			}
		case "user":
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok && b["type"] == "tool_result" {
					if id, ok := b["tool_use_id"].(string); ok && id != "" {
						results = append(results, id)
					}
				}
			}
		}
		return calls, results
	},
}

func (c *anthropicClient) PrepareCompaction(items []map[string]any, keepTokens int64) *compactionPlan {
	return prepareCompactionWith(items, keepTokens, anthropicCompactionClassifier)
}

func (c *anthropicClient) SerializeForSummary(items []map[string]any) string {
	var lines []string
	for _, it := range items {
		role, _ := it["role"].(string)
		switch role {
		case "assistant":
			switch content := it["content"].(type) {
			case string:
				if txt := strings.TrimSpace(content); txt != "" {
					lines = append(lines, "[Assistant]: "+txt)
				}
			case []any:
				for _, bAny := range content {
					b, ok := bAny.(map[string]any)
					if !ok {
						continue
					}
					switch b["type"] {
					case "text":
						if txt := strings.TrimSpace(firstString(b["text"])); txt != "" {
							lines = append(lines, "[Assistant]: "+txt)
						}
					case "tool_use":
						name, _ := b["name"].(string)
						args := "{}"
						if inp, ok := b["input"]; ok && inp != nil {
							if raw, err := json.Marshal(inp); err == nil {
								args = string(raw)
							}
						}
						lines = append(lines, fmt.Sprintf("[Assistant tool call]: %s(%s)", name, args))
					}
				}
			}
		default:
			switch content := it["content"].(type) {
			case string:
				if txt := strings.TrimSpace(content); txt != "" {
					lines = append(lines, "[User]: "+txt)
				}
			case []any:
				for _, bAny := range content {
					b, ok := bAny.(map[string]any)
					if !ok {
						continue
					}
					switch b["type"] {
					case "tool_result":
						out := anthropicToolResultText(b["content"])
						if cut, omitted := truncateRunes(out, 2000); omitted > 0 {
							out = cut + fmt.Sprintf("\n[... %d more characters truncated]", omitted)
						}
						lines = append(lines, "[Tool result]: "+out)
					case "text":
						if txt := strings.TrimSpace(firstString(b["text"])); txt != "" {
							lines = append(lines, "[User]: "+txt)
						}
					}
				}
			}
		}
	}
	return strings.Join(lines, "\n\n")
}

func (c *anthropicClient) ImageHint(transcriptPath string) string {
	return fmt.Sprintf("To view an image, add it as an image block (with source or path set to a local file path or base64 data) to %s; you will see it on the next turn.", transcriptPath)
}
