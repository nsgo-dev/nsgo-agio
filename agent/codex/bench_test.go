package codex

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkTurnEvents(b *testing.B) {
	largeDiff := strings.Repeat("+line added in diff\n-line removed in diff\n", 40)
	items := make([]json.RawMessage, 0, 12)
	add := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			b.Fatal(err)
		}
		items = append(items, raw)
	}
	add(map[string]any{"type": "userMessage", "id": "u-1", "content": []map[string]any{{"type": "text", "text": "Fix the performance issue"}}})
	for i := range 5 {
		add(map[string]any{
			"type":             "commandExecution",
			"id":               fmt.Sprintf("cmd-%d", i),
			"command":          "/bin/zsh -lc 'go test ./...'",
			"aggregatedOutput": largeDiff,
			"exitCode":         0,
		})
		add(map[string]any{
			"type":    "fileChange",
			"id":      fmt.Sprintf("fc-%d", i),
			"changes": []map[string]any{{"path": "pkg/server.go", "diff": largeDiff}},
		})
	}
	add(map[string]any{"type": "agentMessage", "id": "a-1", "text": "All changes applied and verified."})
	tr := turn{ID: "turn-1", Status: "completed", Items: items, StartedAt: 1750000000, CompletedAt: 1750000020}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		evs := turnEvents(tr)
		if len(evs) == 0 {
			b.Fatal("no events")
		}
	}
}
