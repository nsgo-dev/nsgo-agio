package usage

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

const claudeInterruptedPrefix = "[Request interrupted by user"

type claudeUsageCounts struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

type claudeUsage struct {
	claudeUsageCounts
	Iterations []claudeUsageCounts `json:"iterations"`
}

func (u claudeUsage) normalized() (uncached, cacheRead, cacheWrite, output int64) {
	topIn := max(u.InputTokens, 0)
	topRead := max(u.CacheReadInputTokens, 0)
	topWrite := max(u.CacheCreationInputTokens, 0)
	topOut := max(u.OutputTokens, 0)
	if len(u.Iterations) == 0 {
		return topIn, topRead, topWrite, topOut
	}
	var sumIn, sumRead, sumWrite, sumOut int64
	for _, it := range u.Iterations {
		sumIn += max(it.InputTokens, 0)
		sumRead += max(it.CacheReadInputTokens, 0)
		sumWrite += max(it.CacheCreationInputTokens, 0)
		sumOut += max(it.OutputTokens, 0)
	}
	// Anthropic's top-level usage normally aggregates all iterations; only use
	// the iteration sum when top-level omits earlier iterations so tokens are
	// never double-counted.
	if sumIn+sumRead+sumWrite+sumOut > topIn+topRead+topWrite+topOut {
		return sumIn, sumRead, sumWrite, sumOut
	}
	return topIn, topRead, topWrite, topOut
}

type claudeEntryHeader struct {
	Type      string `json:"type"`
	UUID      string `json:"uuid"`
	RequestID string `json:"requestId"`
	SessionID string `json:"sessionId"`
	CWD       string `json:"cwd"`
	Timestamp string `json:"timestamp"`
	IsMeta    bool   `json:"isMeta"`
	Origin    struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	TotalCostUSD      float64 `json:"totalCostUSD"`
	TotalCostUSDSnake float64 `json:"total_cost_usd"`
	CostUSD           float64 `json:"costUSD"`
}

type claudeAssistantEntry struct {
	Message struct {
		ID    string      `json:"id"`
		Model string      `json:"model"`
		Usage claudeUsage `json:"usage"`
	} `json:"message"`
}

type claudeUserEntry struct {
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeCallSnap struct {
	occurredAt time.Time
	model      string
	gateway    string
	uncached   int64
	cacheRead  int64
	cacheWrite int64
	output     int64
}

func parseClaude(r io.Reader) (Session, error) {
	sess := Session{Tool: agent.Claude}
	var callOrder []string
	callsByKey := make(map[string]*claudeCallSnap)
	var reportedCostUSD float64
	lineNum := 0

	err := streamJSONL(r, func(line []byte, _ bool) {
		lineNum++
		var h claudeEntryHeader
		if json.Unmarshal(line, &h) != nil {
			return
		}
		ts := parseTimestamp(h.Timestamp)
		recordTimestamp(&sess, ts)
		if sess.SessionID == "" && h.SessionID != "" {
			sess.SessionID = h.SessionID
		}
		if sess.Workspace == "" && h.CWD != "" {
			sess.Workspace = h.CWD
		}

		switch h.Type {
		case "user":
			if h.IsMeta || h.Origin.Kind == "task-notification" {
				return
			}
			var u claudeUserEntry
			if json.Unmarshal(line, &u) != nil {
				return
			}
			text := extractClaudeUserText(u.Message.Content)
			if text == "" || strings.HasPrefix(text, claudeInterruptedPrefix) {
				return
			}
			sess.TurnCount++
			if sess.Title == "" {
				sess.Title = cleanTitle(text)
			}

		case "assistant":
			var a claudeAssistantEntry
			if json.Unmarshal(line, &a) != nil {
				return
			}
			uncached, cacheRead, cacheWrite, output := a.Message.Usage.normalized()
			hasTokens := uncached > 0 || cacheRead > 0 || cacheWrite > 0 || output > 0
			if !hasTokens {
				return
			}
			key := a.Message.ID
			if key == "" {
				key = h.RequestID
			}
			if key == "" {
				key = h.UUID
			}
			if key == "" {
				key = fmt.Sprintf("#%d", lineNum)
			}
			snap, exists := callsByKey[key]
			if !exists {
				snap = &claudeCallSnap{}
				callsByKey[key] = snap
				callOrder = append(callOrder, key)
			}
			if !ts.IsZero() {
				snap.occurredAt = ts
			}
			if a.Message.Model != "" {
				snap.model = a.Message.Model
				gw, _ := extractClaudeGateway(a.Message.Model)
				snap.gateway = gw
			}
			// Keep the last snapshot of each streaming API request.
			snap.uncached = uncached
			snap.cacheRead = cacheRead
			snap.cacheWrite = cacheWrite
			snap.output = output

		case "cost-state":
			c := h.TotalCostUSD
			if c <= 0 {
				c = h.TotalCostUSDSnake
			}
			if c <= 0 {
				c = h.CostUSD
			}
			if c > 0 {
				reportedCostUSD = c
			}
		}
	})
	if err != nil {
		return Session{}, err
	}

	if len(callOrder) > 0 {
		sess.Calls = make([]Call, 0, len(callOrder))
		for _, key := range callOrder {
			snap := callsByKey[key]
			call := Call{
				OccurredAt:    snap.occurredAt,
				Model:         snap.model,
				Gateway:       snap.gateway,
				UncachedInput: snap.uncached,
				CacheRead:     snap.cacheRead,
				CacheWrite:    snap.cacheWrite,
				Output:        snap.output,
				CostSource:    CostSourceUnpriced,
			}
			if cost, ok := EstimateCostUSD(call.Model, call.UncachedInput, call.CacheRead, call.CacheWrite, call.Output); ok {
				call.CostUSD = cost
				call.CostSource = CostSourceEstimated
			}
			sess.Calls = append(sess.Calls, call)
		}
	}

	finalizeSession(&sess)
	if reportedCostUSD > 0 {
		reconcileReportedCost(&sess, reportedCostUSD)
	}
	return sess, nil
}

func extractClaudeUserText(raw json.RawMessage) string {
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
				if b.Type == "text" {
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
