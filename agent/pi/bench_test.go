package pi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func BenchmarkParseSessionEvents(b *testing.B) {
	var buf bytes.Buffer
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	prev := ""
	writeLine := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			b.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	largeText := strings.Repeat("Assistant response paragraph with code and details.\n", 8)
	for i := range 100 {
		uid := fmt.Sprintf("u-%d", i)
		m := map[string]any{
			"type": "message",
			"id":   uid,
			"message": map[string]any{
				"role":      "user",
				"timestamp": ts + int64(i*60000),
				"content":   fmt.Sprintf("Update module %d", i),
			},
		}
		if prev != "" {
			m["parentId"] = prev
		}
		writeLine(m)
		prev = uid

		aid := fmt.Sprintf("a-%d", i)
		writeLine(map[string]any{
			"type":     "message",
			"id":       aid,
			"parentId": prev,
			"message": map[string]any{
				"role":      "assistant",
				"timestamp": ts + int64(i*60000+5000),
				"content": []map[string]any{
					{"type": "thinking", "thinking": "Checking files."},
					{"type": "toolCall", "id": fmt.Sprintf("tc-%d", i), "name": "edit", "arguments": map[string]any{"path": "/workspace/file.go", "content": largeText}},
					{"type": "text", "text": largeText},
				},
				"usage": map[string]any{"input": 1000, "output": 300, "cacheRead": 15000, "totalTokens": 16300},
			},
		})
		prev = aid

		rid := fmt.Sprintf("r-%d", i)
		writeLine(map[string]any{
			"type":     "message",
			"id":       rid,
			"parentId": prev,
			"message": map[string]any{
				"role":       "toolResult",
				"toolCallId": fmt.Sprintf("tc-%d", i),
				"toolName":   "edit",
				"content":    []map[string]any{{"type": "text", "text": "File updated."}},
			},
		})
		prev = rid
	}
	data := buf.Bytes()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		events, err := parseSessionEvents(bytes.NewReader(data))
		if err != nil || len(events) == 0 {
			b.Fatalf("parseSessionEvents err=%v len=%d", err, len(events))
		}
	}
}

func BenchmarkClientDispatchDelta(b *testing.B) {
	line := []byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"streaming token "}}`)
	c := &Client{pending: map[string]chan response{}}
	onEvent := func(Event) {}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c.dispatch(line, onEvent)
	}
}
