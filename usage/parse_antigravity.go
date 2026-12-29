package usage

import (
	"encoding/json"
	"io"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

type antigravityHeader struct {
	Source           string `json:"source"`
	Type             string `json:"type"`
	CreatedAt        string `json:"created_at"`
	Model            string `json:"model"`
	InputTokens      int64  `json:"input_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
}

type antigravityContent struct {
	Content string `json:"content"`
}

func parseAntigravity(r io.Reader) (Session, error) {
	sess := Session{Tool: agent.Antigravity}

	err := streamJSONL(r, func(line []byte, _ bool) {
		// Decode only lightweight metadata so multi-megabyte GENERIC tool
		// output lines skip their "content" payload without allocating it.
		var h antigravityHeader
		if json.Unmarshal(line, &h) != nil {
			return
		}
		ts := parseTimestamp(h.CreatedAt)
		recordTimestamp(&sess, ts)

		if h.Source == "USER_EXPLICIT" || h.Type == "USER_INPUT" {
			sess.TurnCount++
			if sess.Title == "" {
				var c antigravityContent
				if json.Unmarshal(line, &c) == nil {
					sess.Title = cleanTitle(c.Content)
				}
			}
			return
		}

		if h.Type == "PLANNER_RESPONSE" || (h.Source == "MODEL" && h.Type != "GENERIC") {
			in := max(h.InputTokens, 0)
			cacheRead := max(h.CacheReadTokens, 0)
			cacheWrite := max(h.CacheWriteTokens, 0)
			output := max(h.OutputTokens, 0)
			if in == 0 && cacheRead == 0 && cacheWrite == 0 && output == 0 {
				return
			}
			var uncached int64
			if in >= cacheRead {
				uncached = max(in-cacheRead, 0)
			} else {
				uncached = in
			}
			call := Call{
				OccurredAt:    ts,
				Model:         h.Model,
				UncachedInput: uncached,
				CacheRead:     cacheRead,
				CacheWrite:    cacheWrite,
				Output:        output,
				CostSource:    CostSourceUnpriced,
			}
			if cost, ok := EstimateCostUSD(call.Model, call.UncachedInput, call.CacheRead, call.CacheWrite, call.Output); ok {
				call.CostUSD = cost
				call.CostSource = CostSourceEstimated
			}
			sess.Calls = append(sess.Calls, call)
		}
	})
	if err != nil {
		return Session{}, err
	}

	finalizeSession(&sess)
	return sess, nil
}
