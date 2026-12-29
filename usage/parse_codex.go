package usage

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

type codexEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ID            string `json:"id"`
	SessionID     string `json:"session_id"`
	CWD           string `json:"cwd"`
	ModelProvider string `json:"model_provider"`
	Timestamp     string `json:"timestamp"`
}

type codexTurnContext struct {
	Model string `json:"model"`
	CWD   string `json:"cwd"`
}

type codexResponseItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type codexRawUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
	InputTokensDetails    *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u codexRawUsage) normalized() (uncached, cacheRead, cacheWrite, output, reasoning int64) {
	in := max(u.InputTokens, 0)
	cacheRead = max(u.CachedInputTokens, 0)
	if cacheRead == 0 && u.InputTokensDetails != nil {
		cacheRead = max(u.InputTokensDetails.CachedTokens, 0)
	}
	cacheWrite = max(u.CacheWriteInputTokens, 0)
	// Codex input_tokens includes cached_input_tokens (and cache_write_input_tokens when reported).
	uncached = max(in-cacheRead-cacheWrite, 0)
	output = max(u.OutputTokens, 0)
	reasoning = max(u.ReasoningOutputTokens, 0)
	if reasoning == 0 && u.OutputTokensDetails != nil {
		reasoning = max(u.OutputTokensDetails.ReasoningTokens, 0)
	}
	return uncached, cacheRead, cacheWrite, output, reasoning
}

func (u codexRawUsage) isZero() bool {
	return u.InputTokens == 0 &&
		u.CachedInputTokens == 0 &&
		u.CacheWriteInputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.ReasoningOutputTokens == 0 &&
		u.TotalTokens == 0 &&
		(u.InputTokensDetails == nil || u.InputTokensDetails.CachedTokens == 0) &&
		(u.OutputTokensDetails == nil || u.OutputTokensDetails.ReasoningTokens == 0)
}

type codexUsageTotals struct {
	input, cached, cacheWrite, output, reasoning, total int64
}

func (u codexRawUsage) totalsKey() codexUsageTotals {
	cached := u.CachedInputTokens
	if cached == 0 && u.InputTokensDetails != nil {
		cached = u.InputTokensDetails.CachedTokens
	}
	reasoning := u.ReasoningOutputTokens
	if reasoning == 0 && u.OutputTokensDetails != nil {
		reasoning = u.OutputTokensDetails.ReasoningTokens
	}
	return codexUsageTotals{
		input:      u.InputTokens,
		cached:     cached,
		cacheWrite: u.CacheWriteInputTokens,
		output:     u.OutputTokens,
		reasoning:  reasoning,
		total:      u.TotalTokens,
	}
}

type codexTokenUsageRecord struct {
	ResponseID string        `json:"response_id"`
	Model      string        `json:"model"`
	Usage      codexRawUsage `json:"usage"`
}

type codexEventMsg struct {
	Type string `json:"type"`
	Info *struct {
		TotalTokenUsage *codexRawUsage `json:"total_token_usage"`
		LastTokenUsage  *codexRawUsage `json:"last_token_usage"`
	} `json:"info"`
}

type codexTurnBucket struct {
	recordOrder []string
	records     map[string]*Call
	fallback    []Call
}

func parseCodex(r io.Reader) (Session, error) {
	sess := Session{Tool: agent.Codex}
	var currentModel string
	turns := []*codexTurnBucket{{records: make(map[string]*Call)}}
	// Track response_id globally so duplicate response_ids across lines never double-count.
	respToTurn := make(map[string]*codexTurnBucket)
	var prevTokenCountTotals codexUsageTotals
	var hasPrevTokenCountTotals bool
	lineNum := 0

	currentTurn := func() *codexTurnBucket {
		return turns[len(turns)-1]
	}
	startNewTurn := func() {
		last := currentTurn()
		if len(last.recordOrder) > 0 || len(last.fallback) > 0 {
			turns = append(turns, &codexTurnBucket{records: make(map[string]*Call)})
		}
	}

	makeCall := func(ts time.Time, model string, u codexRawUsage) (Call, bool) {
		uncached, cacheRead, cacheWrite, output, reasoning := u.normalized()
		if uncached == 0 && cacheRead == 0 && cacheWrite == 0 && output == 0 && reasoning == 0 {
			return Call{}, false
		}
		if model == "" {
			model = currentModel
		}
		call := Call{
			OccurredAt:    ts,
			Model:         model,
			Gateway:       sess.Gateway,
			UncachedInput: uncached,
			CacheRead:     cacheRead,
			CacheWrite:    cacheWrite,
			Output:        output,
			Reasoning:     reasoning,
			CostSource:    CostSourceUnpriced,
		}
		if cost, ok := EstimateCostUSD(call.Model, call.UncachedInput, call.CacheRead, call.CacheWrite, call.Output); ok {
			call.CostUSD = cost
			call.CostSource = CostSourceEstimated
		}
		return call, true
	}

	err := streamJSONL(r, func(line []byte, _ bool) {
		lineNum++
		var env codexEnvelope
		if json.Unmarshal(line, &env) != nil {
			return
		}
		ts := parseTimestamp(env.Timestamp)
		recordTimestamp(&sess, ts)

		switch env.Type {
		case "session_meta":
			var meta codexSessionMeta
			if json.Unmarshal(env.Payload, &meta) != nil {
				return
			}
			if meta.ID != "" {
				sess.SessionID = meta.ID
			} else if meta.SessionID != "" {
				sess.SessionID = meta.SessionID
			}
			if meta.CWD != "" {
				sess.Workspace = meta.CWD
			}
			if gw := codexGateway(meta.ModelProvider); gw != "" {
				sess.Gateway = gw
			}
			if mts := parseTimestamp(meta.Timestamp); !mts.IsZero() {
				recordTimestamp(&sess, mts)
			}

		case "turn_context":
			var tc codexTurnContext
			if json.Unmarshal(env.Payload, &tc) != nil {
				return
			}
			startNewTurn()
			if tc.Model != "" {
				currentModel = tc.Model
			}
			if sess.Workspace == "" && tc.CWD != "" {
				sess.Workspace = tc.CWD
			}

		case "response_item":
			var item codexResponseItem
			if json.Unmarshal(env.Payload, &item) != nil {
				return
			}
			if item.Type == "message" && item.Role == "user" {
				text := extractCodexUserText(item.Content)
				if text == "" || isCodexMetaText(text) {
					return
				}
				startNewTurn()
				sess.TurnCount++
				if sess.Title == "" {
					sess.Title = cleanTitle(text)
				}
			}

		case "token_usage_record":
			var rec codexTokenUsageRecord
			if json.Unmarshal(env.Payload, &rec) != nil {
				return
			}
			call, ok := makeCall(ts, rec.Model, rec.Usage)
			if !ok {
				return
			}
			key := rec.ResponseID
			if key == "" {
				key = fmt.Sprintf("#%d", lineNum)
			}
			tb := respToTurn[key]
			if tb == nil {
				tb = currentTurn()
				respToTurn[key] = tb
				tb.recordOrder = append(tb.recordOrder, key)
			}
			c := call
			tb.records[key] = &c

		case "event_msg":
			var ev codexEventMsg
			if json.Unmarshal(env.Payload, &ev) != nil || ev.Type != "token_count" || ev.Info == nil {
				return
			}
			if ev.Info.TotalTokenUsage != nil && !ev.Info.TotalTokenUsage.isZero() {
				totals := ev.Info.TotalTokenUsage.totalsKey()
				if hasPrevTokenCountTotals && totals == prevTokenCountTotals {
					// Duplicate token_count snapshot with identical cumulative totals.
					return
				}
				prevTokenCountTotals = totals
				hasPrevTokenCountTotals = true
			}
			if ev.Info.LastTokenUsage == nil {
				return
			}
			call, ok := makeCall(ts, "", *ev.Info.LastTokenUsage)
			if !ok {
				return
			}
			tb := currentTurn()
			tb.fallback = append(tb.fallback, call)
		}
	})
	if err != nil {
		return Session{}, err
	}

	for _, tb := range turns {
		if len(tb.recordOrder) > 0 {
			for _, key := range tb.recordOrder {
				if c := tb.records[key]; c != nil {
					if c.Gateway == "" && sess.Gateway != "" {
						c.Gateway = sess.Gateway
					}
					sess.Calls = append(sess.Calls, *c)
				}
			}
		} else {
			for _, c := range tb.fallback {
				if c.Gateway == "" && sess.Gateway != "" {
					c.Gateway = sess.Gateway
				}
				sess.Calls = append(sess.Calls, c)
			}
		}
	}

	finalizeSession(&sess)
	if sess.PrimaryModel == "" && currentModel != "" {
		sess.PrimaryModel = currentModel
	}
	return sess, nil
}

func codexGateway(provider string) string {
	p := strings.TrimSpace(provider)
	if p == "" || strings.EqualFold(p, "openai") {
		return ""
	}
	return p
}

func extractCodexUserText(raw json.RawMessage) string {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "input_text" || b.Type == "text" {
					if t := strings.TrimSpace(b.Text); t != "" {
						parts = append(parts, t)
					}
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func isCodexMetaText(s string) bool {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{
		"<environment_context>",
		"<permissions instructions>",
		"<INSTRUCTIONS>",
		"<user_instructions>",
		"<collaboration_mode>",
		"<app-context>",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
