package usage

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

type builtinJournalHeader struct {
	Type     json.RawMessage `json:"type"`
	Input    int64           `json:"input"`
	Cached   int64           `json:"cached"`
	Output   int64           `json:"output"`
	Cost     float64         `json:"cost"`
	Unpriced bool            `json:"unpriced"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Time     time.Time       `json:"time"`
}

type builtinJournalText struct {
	Text string `json:"text"`
}

type builtinMeta struct {
	Dir              string  `json:"dir"`
	Model            string  `json:"model"`
	Provider         string  `json:"provider"`
	InputTokens      int64   `json:"input_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	HasCost          bool    `json:"has_cost"`
	StartTime        int64   `json:"start_time"`
}

func parseBuiltinEventType(raw json.RawMessage) (agent.EventType, bool) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return -1, false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return -1, false
		}
		switch s {
		case "user_message":
			return agent.UserMessage, true
		case "usage":
			return agent.Usage, true
		case "title":
			return agent.Title, true
		default:
			return -1, false
		}
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return -1, false
	}
	return agent.EventType(n), true
}

func parseBuiltin(r io.Reader, metaPath string) (Session, error) {
	sess := Session{Tool: agent.Builtin}
	var callUnpriced []bool
	var anyUnpriced bool

	err := streamJSONL(r, func(line []byte, _ bool) {
		var h builtinJournalHeader
		if json.Unmarshal(line, &h) != nil {
			return
		}
		recordTimestamp(&sess, h.Time)
		evType, ok := parseBuiltinEventType(h.Type)
		if !ok {
			return
		}
		switch evType {
		case agent.UserMessage:
			sess.TurnCount++
			if sess.Title == "" {
				var t builtinJournalText
				if json.Unmarshal(line, &t) == nil {
					sess.Title = cleanTitle(t.Text)
				}
			}
		case agent.Title:
			var t builtinJournalText
			if json.Unmarshal(line, &t) == nil {
				if title := cleanTitle(t.Text); title != "" {
					sess.Title = title
				}
			}
		case agent.Usage:
			if h.Input == 0 && h.Cached == 0 && h.Output == 0 && h.Cost == 0 && !h.Unpriced {
				return
			}
			cacheRead := max(h.Cached, 0)
			uncached := max(max(h.Input, 0)-cacheRead, 0)
			output := max(h.Output, 0)
			call := Call{
				OccurredAt:    h.Time.UTC(),
				Model:         strings.TrimSpace(h.Model),
				Gateway:       strings.TrimSpace(h.Provider),
				UncachedInput: uncached,
				CacheRead:     cacheRead,
				Output:        output,
				CostSource:    CostSourceUnpriced,
			}
			if h.Time.IsZero() {
				call.OccurredAt = time.Time{}
			}
			if h.Cost > 0 {
				call.CostUSD = h.Cost
				call.CostSource = CostSourceReported
			}
			if h.Unpriced {
				anyUnpriced = true
			}
			callUnpriced = append(callUnpriced, h.Unpriced)
			sess.Calls = append(sess.Calls, call)
		}
	})
	if err != nil {
		return Session{}, err
	}

	var meta builtinMeta
	var hasMeta bool
	if metaPath != "" {
		if raw, rerr := os.ReadFile(metaPath); rerr == nil {
			if json.Unmarshal(raw, &meta) == nil {
				hasMeta = true
			}
		}
	}

	metaDir := strings.TrimSpace(meta.Dir)
	metaModel := strings.TrimSpace(meta.Model)
	metaProvider := strings.TrimSpace(meta.Provider)
	if hasMeta && metaDir != "" {
		sess.Workspace = metaDir
	}

	for i := range sess.Calls {
		c := &sess.Calls[i]
		if c.Model == "" && metaModel != "" {
			c.Model = metaModel
		}
		if c.Gateway == "" && metaProvider != "" {
			c.Gateway = metaProvider
		}
		if c.CostSource == CostSourceUnpriced {
			if hasMeta && meta.HasCost && !callUnpriced[i] {
				// Explicitly zero-priced (free model with reported zero cost).
				c.CostSource = CostSourceReported
			} else if c.Model != "" {
				if cost, ok := EstimateCostUSD(c.Model, c.UncachedInput, c.CacheRead, c.CacheWrite, c.Output); ok {
					c.CostUSD = cost
					c.CostSource = CostSourceEstimated
				}
			}
		}
	}

	finalizeSession(&sess)

	if hasMeta {
		if sess.PrimaryModel == "" && metaModel != "" {
			sess.PrimaryModel = metaModel
		}
		if sess.Gateway == "" && metaProvider != "" {
			sess.Gateway = metaProvider
		}
		if meta.StartTime > 0 {
			st := time.Unix(meta.StartTime, 0).UTC()
			if sess.StartedAt.IsZero() || st.Before(sess.StartedAt) {
				sess.StartedAt = st
			}
			if sess.UpdatedAt.IsZero() {
				sess.UpdatedAt = st
			}
		}
		if len(sess.Calls) == 0 && (meta.InputTokens > 0 || meta.CachedTokens > 0 || meta.CacheWriteTokens > 0 || meta.OutputTokens > 0) {
			sess.CacheRead = max(meta.CachedTokens, 0)
			sess.CacheWrite = max(meta.CacheWriteTokens, 0)
			sess.UncachedInput = max(meta.InputTokens-sess.CacheRead-sess.CacheWrite, 0)
			sess.Output = max(meta.OutputTokens, 0)
		} else if meta.CacheWriteTokens > 0 {
			sess.CacheWrite = meta.CacheWriteTokens
			sess.UncachedInput = max(sess.UncachedInput-meta.CacheWriteTokens, 0)
		}
		if meta.HasCost {
			if meta.CostUSD > sess.CostUSD {
				sess.CostUSD = meta.CostUSD
			}
			if !anyUnpriced || sess.CostUSD > 0 {
				sess.CostSource = CostSourceReported
			}
		}
	}

	return sess, nil
}
