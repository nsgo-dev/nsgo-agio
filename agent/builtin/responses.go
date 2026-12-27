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

type pendingWSSteer struct {
	prompt agent.Prompt
	text   string
}

type activeWSState struct {
	ws            *wsConn
	currentRespID string
	closing       bool
	pendingSteers []pendingWSSteer
}

type responsesClient struct {
	httpClient        *http.Client
	streamIdleTimeout time.Duration

	mu               sync.Mutex
	noReasoning      map[modelKey]bool
	noReasoningSum   map[modelKey]bool
	noServiceTier    map[modelKey]bool
	noIncludeEncrypt map[modelKey]bool
	noPromptCacheKey map[modelKey]bool
	wsDisabled       map[string]bool
	// activeWS holds the open WebSocket stream state for live response.steer.
	activeWS *activeWSState
}

var _ apiProvider = (*responsesClient)(nil)

func (c *responsesClient) API() API { return APIResponses }

func (c *responsesClient) idleTimeout() time.Duration {
	if c.streamIdleTimeout > 0 {
		return c.streamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

func responsesEndpoint(m ModelConfig) string {
	base := strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if strings.HasSuffix(base, "/responses") {
		return base
	}
	if trimmed, ok := strings.CutSuffix(base, "/chat/completions"); ok {
		return trimmed + "/responses"
	}
	return base + "/responses"
}

func responsesModelKey(m ModelConfig) modelKey {
	return modelKey{
		endpoint: responsesEndpoint(m),
		model:    strings.TrimSpace(m.Model),
	}
}

func (c *responsesClient) preferWebSocket(m ModelConfig) bool {
	t := strings.ToLower(strings.TrimSpace(m.Transport))
	if t != "websocket" && t != "auto" {
		return false
	}
	c.mu.Lock()
	disabled := c.wsDisabled[responsesEndpoint(m)]
	c.mu.Unlock()
	return !disabled
}

func (c *responsesClient) disableWebSocket(endpoint string) {
	c.mu.Lock()
	if c.wsDisabled == nil {
		c.wsDisabled = map[string]bool{}
	}
	c.wsDisabled[endpoint] = true
	c.mu.Unlock()
}

func (c *responsesClient) isWSDisabled(endpoint string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wsDisabled[endpoint]
}

// SendSteer writes a response.steer event on the active Responses WebSocket
// connection targeting the current in-flight response ID.
func (c *responsesClient) SendSteer(p agent.Prompt) error {
	text := p.Message()
	if strings.TrimSpace(text) == "" {
		return errors.New("empty steer text")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.activeWS
	if st == nil || st.ws == nil || st.closing || st.currentRespID == "" {
		return errors.New("no active steerable responses websocket")
	}
	payload := map[string]any{
		"type":                 "response.steer",
		"previous_response_id": st.currentRespID,
		"input":                text,
	}
	if err := st.ws.SendJSON(payload); err != nil {
		return err
	}
	st.pendingSteers = append(st.pendingSteers, pendingWSSteer{prompt: p, text: text})
	return nil
}

func (c *responsesClient) setActiveWS(st *activeWSState) {
	c.mu.Lock()
	c.activeWS = st
	c.mu.Unlock()
}

func (c *responsesClient) setActiveWSRespID(st *activeWSState, respID string) {
	if respID == "" {
		return
	}
	c.mu.Lock()
	if c.activeWS == st {
		st.currentRespID = respID
	}
	c.mu.Unlock()
}

func (c *responsesClient) markActiveWSClosing(st *activeWSState) {
	c.mu.Lock()
	if c.activeWS == st {
		st.closing = true
	}
	c.mu.Unlock()
}

func (c *responsesClient) popPendingSteer(st *activeWSState) (pendingWSSteer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeWS != st || len(st.pendingSteers) == 0 {
		return pendingWSSteer{}, false
	}
	ps := st.pendingSteers[0]
	st.pendingSteers = st.pendingSteers[1:]
	return ps, true
}

func (c *responsesClient) clearActiveWS(st *activeWSState) []pendingWSSteer {
	c.mu.Lock()
	defer c.mu.Unlock()
	var leftover []pendingWSSteer
	if c.activeWS == st {
		st.closing = true
		leftover = st.pendingSteers
		st.pendingSteers = nil
		c.activeWS = nil
	}
	return leftover
}

func (c *responsesClient) Complete(ctx context.Context, req chatRequest) (*chatResponse, error) {
	ep := responsesEndpoint(req.Model)
	key := responsesModelKey(req.Model)

	if c.preferWebSocket(req.Model) {
		var emitted bool
		wsReq := req
		if req.OnText != nil {
			wsReq.OnText = func(d string) {
				emitted = true
				req.OnText(d)
			}
		}
		if req.OnThink != nil {
			wsReq.OnThink = func(d string) {
				emitted = true
				req.OnThink(d)
			}
		}
		resp, err := c.completeWS(ctx, ep, key, wsReq)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if emitted {
			return nil, err
		}
		// Non-retryable API-level errors (e.g. context overflow, 401) should
		// not be masked; transport/handshake failures fall back to HTTP SSE.
		var ae *apiError
		if errors.As(err, &ae) && !ae.retryable() && ae.Status != http.StatusNotFound && ae.Status != http.StatusMethodNotAllowed && ae.Status != http.StatusUpgradeRequired && ae.Status != http.StatusBadRequest {
			return nil, ae
		}
		c.disableWebSocket(ep)
	}

	return completeWithRetry(ctx, ep, req,
		func(ctx context.Context, attemptReq chatRequest) (*chatResponse, error) {
			return c.completeHTTPOnce(ctx, ep, key, attemptReq)
		},
		func(ae *apiError) bool {
			return c.handleBadRequest(key, req, ae)
		},
	)
}

func (c *responsesClient) handleBadRequest(key modelKey, req chatRequest, ae *apiError) bool {
	low := strings.ToLower(ae.Body)
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.noPromptCacheKey[key] && strings.TrimSpace(req.SessionID) != "" && strings.Contains(low, "prompt_cache_key") {
		if c.noPromptCacheKey == nil {
			c.noPromptCacheKey = map[modelKey]bool{}
		}
		c.noPromptCacheKey[key] = true
		return true
	}
	if !c.noServiceTier[key] && strings.TrimSpace(req.Tier) != "" && strings.Contains(low, "service_tier") {
		if c.noServiceTier == nil {
			c.noServiceTier = map[modelKey]bool{}
		}
		c.noServiceTier[key] = true
		return true
	}
	if !c.noIncludeEncrypt[key] && !ae.isReasoningError() && (strings.Contains(low, "encrypted_content") || strings.Contains(low, "include")) {
		if c.noIncludeEncrypt == nil {
			c.noIncludeEncrypt = map[modelKey]bool{}
		}
		c.noIncludeEncrypt[key] = true
		return true
	}
	if !c.noReasoningSum[key] && !ae.isReasoningError() && strings.Contains(low, "summary") && strings.Contains(low, "reasoning") {
		if c.noReasoningSum == nil {
			c.noReasoningSum = map[modelKey]bool{}
		}
		c.noReasoningSum[key] = true
		return true
	}
	if off := thinkingKey(key, req.Effort); !c.noReasoning[off] && strings.TrimSpace(req.Effort) != "" && !ae.isReasoningError() && strings.Contains(low, "reasoning") {
		if c.noReasoning == nil {
			c.noReasoning = map[modelKey]bool{}
		}
		c.noReasoning[off] = true
		return true
	}
	return false
}

func (c *responsesClient) buildPayload(key modelKey, req chatRequest, forWS bool) map[string]any {
	c.mu.Lock()
	noReasoning := c.noReasoning[thinkingKey(key, req.Effort)]
	noSummary := c.noReasoningSum[key]
	noTier := c.noServiceTier[key]
	noInclude := c.noIncludeEncrypt[key]
	noCacheKey := c.noPromptCacheKey[key]
	c.mu.Unlock()

	payload := map[string]any{
		"model": strings.TrimSpace(req.Model.Model),
		"input": normalizeResponsesInputWithScope(req.Items, req.WorkDir, req.SessionDir),
		"store": false,
	}
	if forWS {
		payload["type"] = "response.create"
	} else {
		payload["stream"] = true
	}
	if !noInclude {
		payload["include"] = []string{"reasoning.encrypted_content"}
	}
	if sid := strings.TrimSpace(req.SessionID); sid != "" && !noCacheKey {
		payload["prompt_cache_key"] = sid
	}
	if sys := strings.TrimSpace(req.System); sys != "" {
		payload["instructions"] = sys
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			}
		}
		payload["tools"] = tools
	}
	if effort := strings.ToLower(strings.TrimSpace(req.Effort)); effort != "" && !noReasoning {
		off := thinkingOff(effort)
		if off {
			effort = "none"
		}
		r := map[string]any{"effort": effort}
		if !off && !noSummary {
			r["summary"] = "auto"
		}
		payload["reasoning"] = r
	}
	if tier := strings.TrimSpace(req.Tier); tier != "" && !noTier {
		payload["service_tier"] = tier
	}
	if req.Model.MaxTokens > 0 {
		payload["max_output_tokens"] = req.Model.MaxTokens
	}
	return payload
}

func (c *responsesClient) completeHTTPOnce(ctx context.Context, ep string, key modelKey, req chatRequest) (*chatResponse, error) {
	body, err := json.Marshal(c.buildPayload(key, req, false))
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
	if uid := sessionUUID(req.SessionID); uid != "" && !hasHeader(req.Model.Headers, "session_id") {
		httpReq.Header.Set("session_id", uid)
	}
	if keyStr := strings.TrimSpace(req.Model.APIKey); keyStr != "" && !hasHeader(req.Model.Headers, "Authorization") {
		httpReq.Header.Set("Authorization", "Bearer "+keyStr)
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
		parsed, err = parseResponsesJSON(raw, req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	} else {
		parsed, err = readResponsesSSE(ctx, resp.Body, reqCancel, c.idleTimeout(), req.OnThink, req.OnText)
		if err != nil {
			return nil, err
		}
	}
	parsed.WireBody = body
	return parsed, nil
}

func (c *responsesClient) completeWS(ctx context.Context, ep string, key modelKey, req chatRequest) (*chatResponse, error) {
	hdr := make(http.Header)
	if uid := sessionUUID(req.SessionID); uid != "" && !hasHeader(req.Model.Headers, "session_id") {
		hdr.Set("session_id", uid)
	}
	if keyStr := strings.TrimSpace(req.Model.APIKey); keyStr != "" && !hasHeader(req.Model.Headers, "Authorization") {
		hdr.Set("Authorization", "Bearer "+keyStr)
	}
	applyCustomHeaders(hdr, req.Model.Headers)

	ws, err := dialWebSocket(ctx, ep, hdr, c.httpClient)
	if err != nil {
		var he *wsHandshakeError
		if errors.As(err, &he) {
			return nil, parseAPIError(he.Status, he.Body, he.RetryAfter)
		}
		return nil, err
	}

	wsState := &activeWSState{ws: ws}
	c.setActiveWS(wsState)
	defer func() {
		leftover := c.clearActiveWS(wsState)
		_ = ws.Close()
		if req.OnSteerRejected != nil {
			for _, ps := range leftover {
				req.OnSteerRejected(ps.prompt)
			}
		}
	}()

	createBody, err := json.Marshal(c.buildPayload(key, req, true))
	if err != nil {
		return nil, err
	}
	if err := ws.writeFrame(wsOpText, createBody); err != nil {
		return nil, err
	}

	idle := c.idleTimeout()
	watch := newStreamWatchdog(ctx, idle, func() {
		_ = ws.Close()
	})
	defer watch.stop()

	state := newResponsesStreamState(req.OnThink, req.OnText)
	state.onResponseID = func(id string) {
		c.setActiveWSRespID(wsState, id)
	}
	state.onCompleting = func() {
		c.markActiveWSClosing(wsState)
	}
	state.popSteer = func() (pendingWSSteer, bool) {
		return c.popPendingSteer(wsState)
	}
	state.onSteerAccepted = req.OnSteerAccepted
	state.onSteerRejected = req.OnSteerRejected

	for {
		op, payload, err := ws.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if watch.stalled() {
				return nil, &streamStallError{after: idle}
			}
			if errors.Is(err, io.EOF) && state.completed {
				resp := state.build()
				resp.WireBody = createBody
				return resp, nil
			}
			return nil, err
		}
		if op != wsOpText && op != wsOpBinary {
			continue
		}
		done, progressed, handleErr := state.handleEventBytes("", payload)
		if progressed {
			watch.kick()
		}
		if handleErr != nil {
			return nil, handleErr
		}
		if done {
			resp := state.build()
			resp.WireBody = createBody
			return resp, nil
		}
	}
}

type responsesFuncSlot struct {
	callID string
	name   string
	args   strings.Builder
}

type responsesStreamState struct {
	onThink         func(string)
	onText          func(string)
	onResponseID    func(string)
	onCompleting    func()
	popSteer        func() (pendingWSSteer, bool)
	onSteerAccepted func(agent.Prompt)
	onSteerRejected func(agent.Prompt)

	// Per-segment streaming accumulators (reset when a steered continuation begins).
	text            strings.Builder
	thinking        strings.Builder
	refusal         strings.Builder
	summaryParts    int
	hasSummaryDelta bool

	addedItems  map[int]map[string]any
	doneItems   map[int]map[string]any
	funcSlots   map[int]*responsesFuncSlot
	itemIdxByID map[string]int

	fallbackOutput []any
	usage          chatUsage
	finishReason   string
	completed      bool
	sawAnyEvent    bool

	// Multi-segment state for mid-stream WebSocket response.steer.
	currentRespID        string
	awaitingSteerCreated bool
	steeredFromRespID    string
	acceptedSteer        *pendingWSSteer
	preSteerFlushed      bool
	prefixItems          []map[string]any
	prefixCalls          []chatToolCall
	steerEnds            []int
	totalText            strings.Builder
	totalThinking        strings.Builder
	accumUsage           chatUsage
}

func newResponsesStreamState(onThink, onText func(string)) *responsesStreamState {
	return &responsesStreamState{
		onThink:     onThink,
		onText:      onText,
		addedItems:  map[int]map[string]any{},
		doneItems:   map[int]map[string]any{},
		funcSlots:   map[int]*responsesFuncSlot{},
		itemIdxByID: map[string]int{},
	}
}

func extractResponseID(ev map[string]any) string {
	if respObj, ok := ev["response"].(map[string]any); ok {
		if id, ok := respObj["id"].(string); ok && id != "" {
			return id
		}
	}
	if id, ok := ev["response_id"].(string); ok && id != "" {
		return id
	}
	return ""
}

func isSteerErrorEvent(ev map[string]any) bool {
	if code, ok := ev["code"].(string); ok && strings.Contains(strings.ToLower(code), "steer") {
		return true
	}
	if errObj, ok := ev["error"].(map[string]any); ok {
		for _, k := range []string{"code", "type", "message"} {
			if s, ok := errObj[k].(string); ok && strings.Contains(strings.ToLower(s), "steer") {
				return true
			}
		}
	}
	return false
}

func (st *responsesStreamState) handleEventBytes(eventName string, data []byte) (done bool, progressed bool, err error) {
	var ev map[string]any
	if uerr := json.Unmarshal(data, &ev); uerr != nil {
		return false, false, nil
	}
	st.sawAnyEvent = true
	typ, _ := ev["type"].(string)
	if typ == "" {
		typ = eventName
	}

	switch typ {
	case "response.created":
		respID := extractResponseID(ev)
		if st.awaitingSteerCreated {
			if !st.preSteerFlushed {
				steerText := ""
				if st.acceptedSteer != nil {
					steerText = st.acceptedSteer.text
				}
				st.flushPreSteerSegment(steerText)
			}
			st.awaitingSteerCreated = false
			st.steeredFromRespID = ""
			st.acceptedSteer = nil
			st.preSteerFlushed = false
		}
		if respID != "" {
			st.currentRespID = respID
			if st.onResponseID != nil {
				st.onResponseID(respID)
			}
		}
		return false, true, nil

	case "response.in_progress":
		if respID := extractResponseID(ev); respID != "" && st.currentRespID == "" {
			st.currentRespID = respID
			if st.onResponseID != nil {
				st.onResponseID(respID)
			}
		}
		return false, true, nil

	case "response.steer.accepted":
		if st.popSteer != nil {
			if ps, ok := st.popSteer(); ok {
				st.awaitingSteerCreated = true
				st.steeredFromRespID = st.currentRespID
				st.acceptedSteer = &ps
				st.preSteerFlushed = false
				if st.onSteerAccepted != nil {
					st.onSteerAccepted(ps.prompt)
				}
			}
		}
		return false, true, nil

	case "response.steer.rejected", "response.steer.failed":
		if st.popSteer != nil {
			if ps, ok := st.popSteer(); ok && st.onSteerRejected != nil {
				st.onSteerRejected(ps.prompt)
			}
		}
		return false, true, nil

	case "response.output_text.delta":
		if delta, ok := ev["delta"].(string); ok && delta != "" {
			st.text.WriteString(delta)
			if st.onText != nil {
				st.onText(delta)
			}
			return false, true, nil
		}
		return false, false, nil

	case "response.reasoning_summary_text.delta":
		if delta, ok := ev["delta"].(string); ok && delta != "" {
			if st.summaryParts > 0 && !st.hasSummaryDelta {
				st.thinking.WriteString("\n\n")
				if st.onThink != nil {
					st.onThink("\n\n")
				}
			}
			st.hasSummaryDelta = true
			st.thinking.WriteString(delta)
			if st.onThink != nil {
				st.onThink(delta)
			}
			return false, true, nil
		}
		return false, false, nil

	case "response.reasoning_summary_part.done":
		if st.hasSummaryDelta {
			st.summaryParts++
			st.hasSummaryDelta = false
		}
		return false, true, nil

	case "response.refusal.delta":
		if delta, ok := ev["delta"].(string); ok && delta != "" {
			st.refusal.WriteString(delta)
			return false, true, nil
		}
		return false, false, nil

	case "response.refusal.done":
		if st.refusal.Len() == 0 {
			if r, ok := ev["refusal"].(string); ok && r != "" {
				st.refusal.WriteString(r)
			}
		}
		return false, true, nil

	case "response.output_item.added":
		idx, ok := jsonInt(ev["output_index"])
		if !ok {
			idx = len(st.addedItems)
		}
		if item, ok := ev["item"].(map[string]any); ok {
			st.addedItems[idx] = deepCloneMap(item)
			if id, ok := item["id"].(string); ok && id != "" {
				st.itemIdxByID[id] = idx
			}
			if item["type"] == "function_call" {
				slot := st.ensureFuncSlot(idx)
				if cid, ok := item["call_id"].(string); ok && cid != "" {
					slot.callID = cid
				}
				if name, ok := item["name"].(string); ok && name != "" {
					slot.name = name
				}
				if args, ok := item["arguments"].(string); ok && args != "" && slot.args.Len() == 0 {
					slot.args.WriteString(args)
				}
			}
		}
		return false, true, nil

	case "response.function_call_arguments.delta":
		idx := st.resolveItemIndex(ev)
		if delta, ok := ev["delta"].(string); ok && delta != "" {
			slot := st.ensureFuncSlot(idx)
			slot.args.WriteString(delta)
			return false, true, nil
		}
		return false, false, nil

	case "response.function_call_arguments.done":
		idx := st.resolveItemIndex(ev)
		if args, ok := ev["arguments"].(string); ok && args != "" {
			slot := st.ensureFuncSlot(idx)
			if slot.args.Len() == 0 {
				slot.args.WriteString(args)
			}
		}
		return false, true, nil

	case "response.output_item.done":
		idx, ok := jsonInt(ev["output_index"])
		if !ok {
			idx = len(st.doneItems)
		}
		if item, ok := ev["item"].(map[string]any); ok {
			st.doneItems[idx] = deepCloneMap(item)
			if id, ok := item["id"].(string); ok && id != "" {
				st.itemIdxByID[id] = idx
			}
			st.inspectDoneItem(item)
		}
		return false, true, nil

	case "response.completed":
		respID := extractResponseID(ev)
		if respObj, ok := ev["response"].(map[string]any); ok {
			st.ingestFinalResponse(respObj)
		}
		if st.awaitingSteerCreated && (respID == "" || respID == st.steeredFromRespID) {
			if !st.preSteerFlushed {
				steerText := ""
				if st.acceptedSteer != nil {
					steerText = st.acceptedSteer.text
				}
				st.flushPreSteerSegment(steerText)
				st.preSteerFlushed = true
			}
			return false, true, nil
		}
		if st.onCompleting != nil {
			st.onCompleting()
		}
		st.completed = true
		st.finishReason = "stop"
		return true, true, nil

	case "response.incomplete":
		respID := extractResponseID(ev)
		reason := ""
		if respObj, ok := ev["response"].(map[string]any); ok {
			st.ingestFinalResponse(respObj)
			if inc, ok := respObj["incomplete_details"].(map[string]any); ok {
				reason, _ = inc["reason"].(string)
			}
		}
		if st.awaitingSteerCreated && (respID == "" || respID == st.steeredFromRespID) {
			if !st.preSteerFlushed {
				steerText := ""
				if st.acceptedSteer != nil {
					steerText = st.acceptedSteer.text
				}
				st.flushPreSteerSegment(steerText)
				st.preSteerFlushed = true
			}
			return false, true, nil
		}
		if st.onCompleting != nil {
			st.onCompleting()
		}
		st.completed = true
		if reason == "content_filter" {
			if st.refusal.Len() == 0 {
				st.refusal.WriteString("content_filter")
			}
		} else {
			st.finishReason = "length"
		}
		return true, true, nil

	case "response.failed":
		errObj := ev["error"]
		if respObj, ok := ev["response"].(map[string]any); ok {
			if e, ok := respObj["error"]; ok && e != nil {
				errObj = e
			}
		}
		raw, _ := json.Marshal(map[string]any{"error": errObj})
		return false, true, parseAPIError(http.StatusOK, string(raw), "")

	case "error":
		if isSteerErrorEvent(ev) && st.popSteer != nil {
			if ps, ok := st.popSteer(); ok {
				if st.onSteerRejected != nil {
					st.onSteerRejected(ps.prompt)
				}
				return false, true, nil
			}
		}
		raw, _ := json.Marshal(ev)
		return false, true, parseAPIError(http.StatusOK, string(raw), "")
	}

	return false, false, nil
}

func (st *responsesStreamState) ensureFuncSlot(idx int) *responsesFuncSlot {
	slot := st.funcSlots[idx]
	if slot == nil {
		slot = &responsesFuncSlot{}
		st.funcSlots[idx] = slot
	}
	return slot
}

func (st *responsesStreamState) resolveItemIndex(ev map[string]any) int {
	if idx, ok := jsonInt(ev["output_index"]); ok {
		return idx
	}
	if id, ok := ev["item_id"].(string); ok && id != "" {
		if idx, ok := st.itemIdxByID[id]; ok {
			return idx
		}
	}
	return len(st.funcSlots)
}

func (st *responsesStreamState) inspectDoneItem(item map[string]any) {
	if item["type"] == "message" {
		if parts, ok := item["content"].([]any); ok {
			for _, pAny := range parts {
				pm, ok := pAny.(map[string]any)
				if !ok {
					continue
				}
				if pm["type"] == "refusal" && st.refusal.Len() == 0 {
					if r, ok := pm["refusal"].(string); ok && r != "" {
						st.refusal.WriteString(r)
					}
				}
			}
		}
	}
}

func (st *responsesStreamState) ingestFinalResponse(respObj map[string]any) {
	if u, ok := respObj["usage"].(map[string]any); ok && len(u) > 0 {
		st.usage = parseResponsesUsage(u)
	}
	if out, ok := respObj["output"].([]any); ok && len(out) > 0 {
		st.fallbackOutput = out
	}
}

func mergeSegmentUsage(acc, cur chatUsage) chatUsage {
	out := acc
	if cur.PromptTokens > 0 {
		out.PromptTokens = cur.PromptTokens
	}
	out.CompletionTokens += cur.CompletionTokens
	out.CachedTokens += cur.CachedTokens
	out.CacheWriteTokens += cur.CacheWriteTokens
	out.ReasoningTokens += cur.ReasoningTokens
	if cur.HasCost {
		out.CostUSD += cur.CostUSD
		out.HasCost = true
	}
	return out
}

func (st *responsesStreamState) flushPreSteerSegment(userText string) {
	segItems, segCalls, segText, segThink, _ := st.extractSegment(false)
	st.prefixItems = append(st.prefixItems, segItems...)
	st.prefixCalls = append(st.prefixCalls, segCalls...)
	if segText != "" {
		st.totalText.WriteString(segText)
	}
	if segThink != "" {
		if st.totalThinking.Len() > 0 {
			st.totalThinking.WriteString("\n\n")
		}
		st.totalThinking.WriteString(segThink)
	}
	if userText != "" {
		st.prefixItems = append(st.prefixItems, map[string]any{
			"role":    "user",
			"content": userText,
		})
		st.steerEnds = append(st.steerEnds, len(st.prefixItems))
	}
	st.accumUsage = mergeSegmentUsage(st.accumUsage, st.usage)
	st.usage = chatUsage{}
	st.text.Reset()
	st.thinking.Reset()
	st.summaryParts = 0
	st.hasSummaryDelta = false
	st.addedItems = map[int]map[string]any{}
	st.doneItems = map[int]map[string]any{}
	st.funcSlots = map[int]*responsesFuncSlot{}
	st.itemIdxByID = map[string]int{}
	st.fallbackOutput = nil
	st.finishReason = ""
}

func (st *responsesStreamState) extractSegment(emitFallback bool) (items []map[string]any, calls []chatToolCall, finalText string, finalThk string, refusal string) {
	var rawItems []map[string]any

	if len(st.doneItems) > 0 {
		indices := make([]int, 0, len(st.doneItems))
		for idx := range st.doneItems {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			rawItems = append(rawItems, st.doneItems[idx])
		}
	} else if len(st.fallbackOutput) > 0 {
		for _, itAny := range st.fallbackOutput {
			if m, ok := itAny.(map[string]any); ok {
				rawItems = append(rawItems, deepCloneMap(m))
			}
		}
	} else {
		// Synthesize items from streamed deltas (e.g. if stream closed before output_item.done).
		if st.text.Len() > 0 {
			rawItems = append(rawItems, map[string]any{
				"type": "message",
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "output_text", "text": st.text.String()},
				},
			})
		}
		if len(st.funcSlots) > 0 {
			indices := make([]int, 0, len(st.funcSlots))
			for idx := range st.funcSlots {
				indices = append(indices, idx)
			}
			sort.Ints(indices)
			for _, idx := range indices {
				slot := st.funcSlots[idx]
				callID := slot.callID
				if callID == "" {
					callID = fmt.Sprintf("call_%d", idx)
				}
				args := slot.args.String()
				if args == "" {
					args = "{}"
				}
				rawItems = append(rawItems, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      slot.name,
					"arguments": args,
				})
			}
		}
	}

	finalText = st.text.String()
	finalThk = st.thinking.String()
	refusal = st.refusal.String()

	var textFromItems strings.Builder
	var thinkFromItems strings.Builder

	for i, it := range rawItems {
		typ, _ := it["type"].(string)
		switch typ {
		case "reasoning":
			cleaned := map[string]any{"type": "reasoning"}
			if enc, ok := it["encrypted_content"]; ok && enc != nil {
				cleaned["encrypted_content"] = enc
			}
			if sum, ok := it["summary"]; ok && sum != nil {
				cleaned["summary"] = sum
				if sumSlice, ok := sum.([]any); ok {
					for _, sAny := range sumSlice {
						if sm, ok := sAny.(map[string]any); ok {
							if txt, ok := sm["text"].(string); ok && txt != "" {
								if thinkFromItems.Len() > 0 {
									thinkFromItems.WriteString("\n\n")
								}
								thinkFromItems.WriteString(txt)
							}
						}
					}
				}
			}
			items = append(items, cleaned)

		case "message":
			cleaned := map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": it["content"],
			}
			if parts, ok := it["content"].([]any); ok {
				for _, pAny := range parts {
					pm, ok := pAny.(map[string]any)
					if !ok {
						continue
					}
					switch pm["type"] {
					case "output_text", "text":
						if txt, ok := pm["text"].(string); ok {
							textFromItems.WriteString(txt)
						}
					case "refusal":
						if refusal == "" {
							if r, ok := pm["refusal"].(string); ok {
								refusal = r
							}
						}
					}
				}
			}
			items = append(items, cleaned)

		case "function_call":
			callID, _ := it["call_id"].(string)
			if callID == "" {
				callID = fmt.Sprintf("call_%d", i)
			}
			name, _ := it["name"].(string)
			args, _ := it["arguments"].(string)
			if args == "" {
				args = "{}"
			}
			calls = append(calls, chatToolCall{ID: callID, Name: name, Arguments: args})
			items = append(items, map[string]any{
				"type":      "function_call",
				"call_id":   callID,
				"name":      name,
				"arguments": args,
			})
		}
	}

	if finalText == "" && textFromItems.Len() > 0 {
		finalText = textFromItems.String()
		if emitFallback && st.onText != nil && refusal == "" {
			st.onText(finalText)
		}
	}
	if finalThk == "" && thinkFromItems.Len() > 0 {
		finalThk = thinkFromItems.String()
		if emitFallback && st.onThink != nil {
			st.onThink(finalThk)
		}
	}
	return items, calls, finalText, finalThk, refusal
}

func (st *responsesStreamState) build() *chatResponse {
	segItems, segCalls, segText, segThink, refusal := st.extractSegment(true)

	items := make([]map[string]any, 0, len(st.prefixItems)+len(segItems))
	items = append(items, st.prefixItems...)
	items = append(items, segItems...)

	calls := make([]chatToolCall, 0, len(st.prefixCalls)+len(segCalls))
	calls = append(calls, st.prefixCalls...)
	calls = append(calls, segCalls...)

	finalText := st.totalText.String() + segText
	finalThk := st.totalThinking.String()
	if segThink != "" {
		if finalThk != "" {
			finalThk += "\n\n"
		}
		finalThk += segThink
	}
	finalUsage := mergeSegmentUsage(st.accumUsage, st.usage)

	finishReason := st.finishReason
	if finishReason == "" || finishReason == "stop" {
		if len(calls) > 0 {
			finishReason = "tool_calls"
		} else if finishReason == "" {
			finishReason = "stop"
		}
	}

	return &chatResponse{
		Items:        items,
		Text:         finalText,
		Thinking:     finalThk,
		ToolCalls:    calls,
		Usage:        finalUsage,
		FinishReason: finishReason,
		Refusal:      refusal,
		SteerEnds:    st.steerEnds,
	}
}

func readResponsesSSE(ctx context.Context, r io.ReadCloser, cancelReq context.CancelFunc, idleTimeout time.Duration, onThink, onText func(string)) (*chatResponse, error) {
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

	state := newResponsesStreamState(onThink, onText)
	br := bufio.NewReaderSize(r, 64*1024)
	var (
		eventName   string
		dataLines   []string
		rawFallback bytes.Buffer
	)

	flush := func() (bool, error) {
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
		if data == "[DONE]" {
			watch.kick()
			return true, nil
		}
		done, progressed, err := state.handleEventBytes(evName, []byte(data))
		if progressed {
			watch.kick()
		}
		return done, err
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if !state.sawAnyEvent && rawFallback.Len() < 1<<20 {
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
				// SSE keep-alive comment: does not reset stall timer.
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
	if !state.sawAnyEvent && rawFallback.Len() > 0 {
		raw := bytes.TrimSpace(rawFallback.Bytes())
		if len(raw) > 0 && raw[0] == '{' {
			return parseResponsesJSON(raw, onThink, onText)
		}
	}
	return state.build(), nil
}

func parseResponsesJSON(raw []byte, onThink, onText func(string)) (*chatResponse, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("unexpected responses payload: %w", err)
	}
	if errObj, ok := obj["error"]; ok && errObj != nil {
		return nil, parseAPIError(http.StatusOK, string(raw), "")
	}
	state := newResponsesStreamState(onThink, onText)
	state.ingestFinalResponse(obj)
	if status, _ := obj["status"].(string); status == "incomplete" {
		reason := ""
		if inc, ok := obj["incomplete_details"].(map[string]any); ok {
			reason, _ = inc["reason"].(string)
		}
		if reason == "content_filter" {
			state.refusal.WriteString("content_filter")
		} else {
			state.finishReason = "length"
		}
	}
	return state.build(), nil
}

func parseResponsesUsage(u map[string]any) chatUsage {
	if len(u) == 0 {
		return chatUsage{}
	}
	out := chatUsage{
		PromptTokens:     jsonInt64(u["input_tokens"]),
		CompletionTokens: jsonInt64(u["output_tokens"]),
	}
	if id, ok := u["input_tokens_details"].(map[string]any); ok {
		out.CachedTokens = jsonInt64(id["cached_tokens"])
	}
	if od, ok := u["output_tokens_details"].(map[string]any); ok {
		out.ReasoningTokens = jsonInt64(od["reasoning_tokens"])
	}
	if cost, ok := jsonFloat64(u["cost"]); ok && cost >= 0 {
		out.CostUSD = cost
		out.HasCost = true
	}
	return out
}

// normalizeResponsesInput prepares transcript items for OpenAI Responses API:
// strips volatile id/status fields and expands frozen/allowed image references.
func normalizeResponsesInput(items []map[string]any) []map[string]any {
	return normalizeResponsesInputWithScope(items, "", "")
}

func normalizeResponsesInputWithScope(items []map[string]any, workDir, sessionDir string) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		cp := deepCloneMap(it)
		delete(cp, "id")
		delete(cp, "status")
		role, _ := cp["role"].(string)
		if parts, ok := cp["content"].([]any); ok {
			norm := make([]any, 0, len(parts))
			for _, p := range parts {
				norm = append(norm, normalizeResponsesPartWithScope(p, role == "assistant", workDir, sessionDir))
			}
			cp["content"] = norm
		}
		out = append(out, cp)
	}
	return out
}

func normalizeResponsesPartWithScope(p any, assistant bool, workDir, sessionDir string) any {
	m, ok := p.(map[string]any)
	if !ok {
		return p
	}
	kind, _ := m["type"].(string)
	switch kind {
	case "text", "input_text", "output_text":
		if txt, ok := m["text"].(string); ok {
			if assistant {
				return map[string]any{"type": "output_text", "text": txt}
			}
			return map[string]any{"type": "input_text", "text": txt}
		}
	case "image_url", "input_image", "image":
		if u := extractImageURLWithScope(m, workDir, sessionDir); u != "" {
			return map[string]any{"type": "input_image", "image_url": u}
		}
		return map[string]any{"type": "input_text", "text": "[image unavailable]"}
	}
	return m
}

func (c *responsesClient) BuildUserItem(text string, images []agent.Image) map[string]any {
	if len(images) == 0 {
		return map[string]any{"role": "user", "content": text}
	}
	parts := make([]any, 0, len(images)+1)
	if text != "" {
		parts = append(parts, map[string]any{"type": "input_text", "text": text})
	}
	for _, img := range images {
		if img.Data == "" && strings.TrimSpace(img.Path) != "" {
			parts = append(parts, map[string]any{
				"type":      "input_image",
				"image_url": strings.TrimSpace(img.Path),
			})
			continue
		}
		mime := img.MimeType
		if mime == "" {
			mime = "image/png"
		}
		parts = append(parts, map[string]any{
			"type":      "input_image",
			"image_url": "data:" + mime + ";base64," + img.Data,
		})
	}
	return map[string]any{"role": "user", "content": parts}
}

func (c *responsesClient) BuildHarnessItem(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

func (c *responsesClient) AppendToolResult(items []map[string]any, callID, output string) []map[string]any {
	return append(items, map[string]any{
		"type":    "function_call_output",
		"call_id": callID,
		"output":  output,
	})
}

func (c *responsesClient) PairOpenCalls(items []map[string]any) ([]map[string]any, int) {
	answered := map[string]bool{}
	for _, it := range items {
		if it["type"] == "function_call_output" {
			if id, ok := it["call_id"].(string); ok && id != "" {
				answered[id] = true
			}
		}
	}
	added := 0
	var (
		repaired    []map[string]any
		openInGroup []string
	)
	flushGroup := func() {
		for _, id := range openInGroup {
			repaired = append(repaired, map[string]any{
				"type":    "function_call_output",
				"call_id": id,
				"output":  noToolResultNote,
			})
			answered[id] = true
			added++
		}
		openInGroup = nil
	}

	for _, it := range items {
		if it["type"] == "function_call" {
			repaired = append(repaired, it)
			if id, ok := it["call_id"].(string); ok && id != "" && !answered[id] {
				openInGroup = append(openInGroup, id)
			}
			continue
		}
		flushGroup()
		repaired = append(repaired, it)
	}
	flushGroup()
	return repaired, added
}

// RepairToolPairs drops dangling or duplicate function_call_output items and
// inserts synthetic error outputs for any function_call lacking one.
func (c *responsesClient) RepairToolPairs(items []map[string]any) ([]map[string]any, int) {
	seenCalls := map[string]bool{}
	seenOutputs := map[string]bool{}
	cleaned := make([]map[string]any, 0, len(items))
	changes := 0

	for _, it := range items {
		switch it["type"] {
		case "function_call":
			if id, ok := it["call_id"].(string); ok && id != "" {
				seenCalls[id] = true
			}
			cleaned = append(cleaned, deepCloneMap(it))
		case "function_call_output":
			id, _ := it["call_id"].(string)
			if id == "" || !seenCalls[id] || seenOutputs[id] {
				changes++
				continue
			}
			seenOutputs[id] = true
			cleaned = append(cleaned, deepCloneMap(it))
		default:
			cleaned = append(cleaned, deepCloneMap(it))
		}
	}

	repaired, added := c.PairOpenCalls(cleaned)
	return repaired, changes + added
}

// StripImages replaces inline image parts in Responses items with a plain-text
// placeholder.
func (c *responsesClient) StripImages(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, len(items))
	stripped := 0
	for i, it := range items {
		cp := deepCloneMap(it)
		textType := "input_text"
		if cp["role"] == "assistant" {
			textType = "output_text"
		}
		if parts, ok := cp["content"].([]any); ok {
			for j, pAny := range parts {
				pm, ok := pAny.(map[string]any)
				if !ok {
					continue
				}
				switch pm["type"] {
				case "input_image", "image_url", "image":
					parts[j] = map[string]any{"type": textType, "text": imageOmittedPlaceholder}
					stripped++
				}
			}
			cp["content"] = parts
		}
		if cp["type"] == "function_call_output" {
			if parts, ok := cp["output"].([]any); ok {
				for j, pAny := range parts {
					pm, ok := pAny.(map[string]any)
					if !ok {
						continue
					}
					switch pm["type"] {
					case "input_image", "image_url", "image":
						parts[j] = map[string]any{"type": "input_text", "text": imageOmittedPlaceholder}
						stripped++
					}
				}
				cp["output"] = parts
			}
		}
		out[i] = cp
	}
	return out, stripped
}

// StripReasoning removes Responses reasoning items (including encrypted
// reasoning blobs) and any thinking content blocks.
func (c *responsesClient) StripReasoning(items []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, 0, len(items))
	stripped := 0
	for _, it := range items {
		if typ, _ := it["type"].(string); typ == "reasoning" || typ == "thinking" || typ == "redacted_thinking" {
			stripped++
			continue
		}
		cp := deepCloneMap(it)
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
		out = append(out, cp)
	}
	return out, stripped
}

func isResponsesUserItem(it map[string]any) bool {
	if it["role"] != "user" {
		return false
	}
	typ, _ := it["type"].(string)
	return typ == "" || typ == "message"
}

func isResponsesAssistantItem(it map[string]any) bool {
	typ, _ := it["type"].(string)
	if typ == "reasoning" || typ == "function_call" {
		return true
	}
	return it["role"] == "assistant"
}

var responsesCompactionClassifier = compactionClassifier{
	summaryText: func(item map[string]any) string {
		if !isResponsesUserItem(item) {
			return ""
		}
		return contentText(item["content"])
	},
	isUserStart: func(item map[string]any) bool {
		if !isResponsesUserItem(item) {
			return false
		}
		txt := contentText(item["content"])
		return !strings.HasPrefix(txt, "[harness]") && !strings.HasPrefix(txt, compactionPrefix)
	},
	isAssistant: isResponsesAssistantItem,
	callsAndResults: func(item map[string]any) (calls, results []string) {
		switch item["type"] {
		case "function_call":
			if id, ok := item["call_id"].(string); ok && id != "" {
				calls = append(calls, id)
			}
		case "function_call_output":
			if id, ok := item["call_id"].(string); ok && id != "" {
				results = append(results, id)
			}
		}
		return calls, results
	},
}

func (c *responsesClient) PrepareCompaction(items []map[string]any, keepTokens int64) *compactionPlan {
	return prepareCompactionWith(items, keepTokens, responsesCompactionClassifier)
}

func (c *responsesClient) SerializeForSummary(items []map[string]any) string {
	var lines []string
	for _, it := range items {
		typ, _ := it["type"].(string)
		switch typ {
		case "reasoning":
			continue
		case "function_call":
			name, _ := it["name"].(string)
			args, _ := it["arguments"].(string)
			if args == "" {
				args = "{}"
			}
			lines = append(lines, fmt.Sprintf("[Assistant tool call]: %s(%s)", name, args))
		case "function_call_output":
			out, _ := it["output"].(string)
			if cut, omitted := truncateRunes(out, 2000); omitted > 0 {
				out = cut + fmt.Sprintf("\n[... %d more characters truncated]", omitted)
			}
			lines = append(lines, "[Tool result]: "+out)
		default:
			role, _ := it["role"].(string)
			txt := strings.TrimSpace(contentText(it["content"]))
			if txt == "" {
				continue
			}
			if role == "assistant" {
				lines = append(lines, "[Assistant]: "+txt)
			} else {
				lines = append(lines, "[User]: "+txt)
			}
		}
	}
	return strings.Join(lines, "\n\n")
}

func (c *responsesClient) ImageHint(transcriptPath string) string {
	return fmt.Sprintf("To view an image, add it as an input_image part (with image_url set to a file path or data URL) to %s; you will see it on the next turn.", transcriptPath)
}
