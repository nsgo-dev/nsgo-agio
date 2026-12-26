package agio

import (
	"fmt"
	"testing"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func benchState() State {
	tools := make([]Tool, 0, 6)
	for _, tool := range []agent.Tool{agent.Claude, agent.Codex, agent.Pi, agent.OpenCode, agent.Grok, agent.Antigravity} {
		models := make([]agent.Model, 20)
		for j := range models {
			models[j] = agent.Model{
				Tool:          tool,
				ID:            fmt.Sprintf("model-%d", j),
				Name:          fmt.Sprintf("%s Model %d", tool.Name(), j),
				Provider:      tool.Name(),
				ContextWindow: 200000,
			}
		}
		tools = append(tools, Tool{
			Tool:           tool,
			Path:           "/usr/local/bin/" + string(tool),
			Catalog:        agent.Catalog{Models: models, Model: "model-0"},
			DisabledModels: []string{"model-18", "model-19"},
		})
	}
	return State{Tools: tools}
}

func BenchmarkStateReady(b *testing.B) {
	s := benchState()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !s.Ready() {
			b.Fatal("expected ready")
		}
	}
}

func BenchmarkStateModels(b *testing.B) {
	s := benchState()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if len(s.Models()) == 0 {
			b.Fatal("expected models")
		}
	}
}
