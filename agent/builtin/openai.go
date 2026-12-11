package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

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
	ReasoningTokens  int64
}

type chatResponse struct {
	Message      map[string]any
	Text         string
	Thinking     string
	ToolCalls    []chatToolCall
	Usage        chatUsage
	FinishReason string
	Refusal      string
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
	reOverflow = regexp.MustCompile(`(?i)context[_ ](?:length|window).*(?:exceed|limit)|exceeds.*context (?:window|length)|maximum context|prompt (?:is )?too long|input token count.*exceeds|maximum prompt length|exceeded model token limit|context window exceeds|reduce the length of the messages|exceeds the available context size|exceeded the model's context size`)
	reRate     = regexp.MustCompile(`(?i)rate limit|too many requests|throttl`)
	reUnpaired = regexp.MustCompile("(?i)`tool_use` ids were found without `tool_result` blocks|No tool output found for function call|must be followed by tool messages responding to each|number of function response parts|not the same number of function calls and responses")
	reMsgPath  = regexp.MustCompile(`(?i)\b(?:messages|input)(?:\[\d+\]|\.\d+)(?:\.content)?(?:\s|:|$)`)
	reSchema   = regexp.MustCompile(`(?i)\b(?:missing field|invalid type|unknown variant|unknown field)\b`)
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

func (e *apiError) retryable() bool {
	if e.Code != "" && nonRetryableCodes[e.Code] {
		return false
	}
	if e.isOverflow() {
		return false
	}
	if e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout || e.Status >= 500 {
		return true
	}
	return false
}

type chatClient struct {
	httpClient        *http.Client
	noStreamOptions   bool
	noReasoningEffort bool
}

type chatRequest struct {
	Model   ModelConfig
	System  string
	Items   []map[string]any
	Tools   []toolDef
	Effort  string
	OnText  func(delta string)
	OnThink func(delta string)
}

func (c *chatClient) complete(ctx context.Context, req chatRequest) (*chatResponse, error) {
	const maxRetries = 4
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err := c.completeOnce(ctx, req)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ae *apiError
		if errors.As(err, &ae) {
			// Seamless fallback when an OpenAI-compatible server rejects
			// optional request parameters.
			if ae.Status == http.StatusBadRequest {
				low := strings.ToLower(ae.Body)
				if !c.noStreamOptions && strings.Contains(low, "stream_options") {
					c.noStreamOptions = true
					attempt--
					continue
				}
				if !c.noReasoningEffort && req.Effort != "" && strings.Contains(low, "reasoning_effort") {
					c.noReasoningEffort = true
					attempt--
					continue
				}
			}
			if !ae.retryable() {
				return nil, ae
			}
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

func (c *chatClient) completeOnce(ctx context.Context, req chatRequest) (*chatResponse, error) {
	messages := make([]map[string]any, 0, len(req.Items)+1)
	if strings.TrimSpace(req.System) != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": req.System,
		})
	}
	messages = append(messages, normalizeSendItems(req.Items)...)

	payload := map[string]any{
		"model":    strings.TrimSpace(req.Model.Model),
		"messages": messages,
		"stream":   true,
	}
	if !c.noStreamOptions {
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
	if effort := strings.TrimSpace(req.Effort); effort != "" && !c.noReasoningEffort {
		payload["reasoning_effort"] = effort
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.Model.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	if key := strings.TrimSpace(req.Model.APIKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	client := c.httpClient
	if client == nil {
		client = http.DefaultClient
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

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return nil, err
		}
		return parseJSONCompletion(raw, req.OnThink, req.OnText)
	}
	return readSSECompletion(resp.Body, req.OnThink, req.OnText)
}

type callSlot struct {
	id   string
	name string
	args strings.Builder
}

func readSSECompletion(r io.Reader, onThink, onText func(string)) (*chatResponse, error) {
	var (
		content          strings.Builder
		reasoning        strings.Builder
		reasoningDetails []map[string]any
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
			return true, nil
		}
		sawEvent = true
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return false, nil
		}
		if errObj, ok := chunk["error"]; ok && errObj != nil {
			raw, _ := json.Marshal(map[string]any{"error": errObj})
			return false, parseAPIError(http.StatusOK, string(raw), "")
		}
		if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
			usage = parseUsage(u)
		}
		choices, _ := chunk["choices"].([]any)
		for _, chAny := range choices {
			ch, _ := chAny.(map[string]any)
			if ch == nil {
				continue
			}
			if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
				finishReason = fr
			}
			delta, _ := ch["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			if rf, ok := delta["refusal"].(string); ok && rf != "" {
				refusal.WriteString(rf)
			}
			if rd, ok := delta["reasoning_details"].([]any); ok && len(rd) > 0 {
				reasoningDetails = mergeReasoningDetails(reasoningDetails, rd)
			}
			if piece := firstString(delta["reasoning_content"], delta["reasoning"]); piece != "" {
				reasoning.WriteString(piece)
				if onThink != nil {
					onThink(piece)
				}
			}
			if piece, ok := delta["content"].(string); ok && piece != "" {
				content.WriteString(piece)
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
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && name != "" {
							slot.name += name
						}
						if args, ok := fn["arguments"].(string); ok && args != "" {
							slot.args.WriteString(args)
						}
					}
				}
			}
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
				// SSE comment / keep-alive
			}
		}
		if err != nil {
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

	return buildChatResponse(content.String(), reasoning.String(), reasoningDetails, calls, usage, finishReason, refusal.String()), nil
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
			if fn, ok := tc["function"].(map[string]any); ok {
				slot.name, _ = fn["name"].(string)
				if args, ok := fn["arguments"].(string); ok {
					slot.args.WriteString(args)
				}
			}
			calls[i] = slot
		}
	}
	u, _ := data["usage"].(map[string]any)
	finishReason, _ := ch["finish_reason"].(string)
	refusal, _ := msg["refusal"].(string)
	return buildChatResponse(text, think, details, calls, parseUsage(u), finishReason, refusal), nil
}

func buildChatResponse(text, think string, reasoningDetails []map[string]any, rawCalls map[int]*callSlot, usage chatUsage, finishReason, refusal string) *chatResponse {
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
		msgToolCall = append(msgToolCall, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      slot.name,
				"arguments": args,
			},
		})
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
	if refusal == "" && finishReason == "content_filter" {
		refusal = "content_filter"
	}
	return &chatResponse{
		Message:      msg,
		Text:         text,
		Thinking:     think,
		ToolCalls:    calls,
		Usage:        usage,
		FinishReason: finishReason,
		Refusal:      refusal,
	}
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
	}
	if out.CachedTokens == 0 {
		out.CachedTokens = jsonInt64(u["prompt_cache_hit_tokens"])
	}
	if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
		out.ReasoningTokens = jsonInt64(cd["reasoning_tokens"])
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
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		cp := make(map[string]any, len(item))
		for k, v := range item {
			cp[k] = v
		}
		if parts, ok := cp["content"].([]any); ok {
			norm := make([]any, 0, len(parts))
			for _, p := range parts {
				norm = append(norm, normalizePart(p))
			}
			cp["content"] = norm
		}
		out = append(out, cp)
	}
	return out
}

func normalizePart(p any) any {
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
		url := extractImageURL(m)
		if url != "" {
			return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
		}
	}
	return m
}

func extractImageURL(m map[string]any) string {
	switch v := m["image_url"].(type) {
	case string:
		return resolveImageURL(v)
	case map[string]any:
		if u, ok := v["url"].(string); ok {
			return resolveImageURL(u)
		}
	}
	if u, ok := m["url"].(string); ok {
		return resolveImageURL(u)
	}
	if path, ok := m["path"].(string); ok {
		return resolveImageURL(path)
	}
	return ""
}

// resolveImageURL turns a local image file path into a base64 data URL so the
// model can view local images simply by adding their path to transcript.json.
func resolveImageURL(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.HasPrefix(u, "data:") || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	path := strings.TrimPrefix(u, "file://")
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > 20<<20 {
		return u
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return u
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return u
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func parseAPIError(status int, body, retryAfter string) *apiError {
	ae := &apiError{Status: status, Body: body}
	if retryAfter != "" {
		if secs, err := strconv.ParseFloat(strings.TrimSpace(retryAfter), 64); err == nil && secs > 0 {
			ae.RetryAfter = time.Duration(secs * float64(time.Second))
		}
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
		text := strings.TrimSpace(body)
		if len(text) > 400 {
			text = text[:400]
		}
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
