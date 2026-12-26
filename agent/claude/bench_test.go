package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func BenchmarkHistoryEvents(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	var buf bytes.Buffer
	ts := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	prev := ""
	writeLine := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			b.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	largeText := strings.Repeat("This is a sample assistant reply paragraph with code and details.\n", 8)
	for i := range 100 {
		uid := fmt.Sprintf("u-%d", i)
		entry := map[string]any{
			"type":      "user",
			"uuid":      uid,
			"timestamp": ts.Add(time.Duration(i) * time.Minute),
			"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Please update handler %d and verify tests", i)},
		}
		if prev != "" {
			entry["parentUuid"] = prev
		}
		writeLine(entry)
		prev = uid

		aid := fmt.Sprintf("a-%d", i)
		writeLine(map[string]any{
			"type":       "assistant",
			"uuid":       aid,
			"parentUuid": prev,
			"timestamp":  ts.Add(time.Duration(i)*time.Minute + 5*time.Second),
			"message": map[string]any{
				"id": aid,
				"content": []map[string]any{
					{"type": "thinking", "thinking": "Inspecting the handler and test files."},
					{"type": "tool_use", "id": fmt.Sprintf("tu-%d", i), "name": "Edit", "input": map[string]any{
						"file_path": "/workspace/handler.go",
						"old_str":   largeText,
						"new_str":   largeText,
					}},
				},
				"usage": map[string]any{"input_tokens": 1000, "cache_read_input_tokens": 20000, "output_tokens": 350},
			},
		})
		prev = aid

		rid := fmt.Sprintf("r-%d", i)
		writeLine(map[string]any{
			"type":       "user",
			"uuid":       rid,
			"parentUuid": prev,
			"timestamp":  ts.Add(time.Duration(i)*time.Minute + 6*time.Second),
			"message": map[string]any{
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": fmt.Sprintf("tu-%d", i), "content": []map[string]any{{"type": "text", "text": "Edited successfully."}}},
				},
			},
		})
		prev = rid

		fid := fmt.Sprintf("f-%d", i)
		writeLine(map[string]any{
			"type":       "assistant",
			"uuid":       fid,
			"parentUuid": prev,
			"timestamp":  ts.Add(time.Duration(i)*time.Minute + 10*time.Second),
			"message": map[string]any{
				"id": fid,
				"content": []map[string]any{
					{"type": "text", "text": largeText},
				},
				"usage": map[string]any{"input_tokens": 1100, "cache_read_input_tokens": 20500, "output_tokens": 420},
			},
		})
		prev = fid
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		events, err := historyEvents(f)
		f.Close()
		if err != nil || len(events) == 0 {
			b.Fatalf("historyEvents err=%v len=%d", err, len(events))
		}
	}
}

func BenchmarkHandleStreamDelta(b *testing.B) {
	line := []byte(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"streaming token "}}}`)
	proc := &agent.Process{}
	s := &session{
		proc:    proc,
		emitter: agent.NewEmitter(func(agent.Event) {}),
		stream:  streamState{message: "msg_01ABC", blocks: map[string]int{}},
	}
	s.emitter.Open()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s.handle(proc, line)
	}
}
