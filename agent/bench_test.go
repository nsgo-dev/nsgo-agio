package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func BenchmarkParseKey(b *testing.B) {
	keys := []string{
		"claude:opus",
		"codex:gpt-5",
		"anthropic/claude-sonnet-4",
		"codebuddy:default",
		"antigravity:gemini-3",
		"cursor:old",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, k := range keys {
			_, _ = ParseKey(k)
		}
	}
}

func BenchmarkPreviewLargeArgs(b *testing.B) {
	largeContent := strings.Repeat("func example() { return 42 }\n", 1500)
	raw, err := json.Marshal(map[string]any{
		"file_path": "/workspace/pkg/server/handler.go",
		"content":   largeContent,
		"old_str":   largeContent[:2000],
		"new_str":   largeContent[:2000],
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := Preview(raw); got == "" {
			b.Fatal("empty preview")
		}
	}
}
