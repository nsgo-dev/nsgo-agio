package host

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

type benchCatalogDriver struct {
	tool   agent.Tool
	models []agent.Model
}

func (d *benchCatalogDriver) Tool() agent.Tool { return d.tool }
func (d *benchCatalogDriver) Catalog(context.Context, string) (agent.Catalog, error) {
	return agent.Catalog{Models: d.models, Model: d.models[0].ID, Effort: "high"}, nil
}
func (d *benchCatalogDriver) Start(agent.StartOptions, func(agent.Event), func(error)) (agent.Session, agent.Info, error) {
	return nil, agent.Info{}, nil
}
func (d *benchCatalogDriver) History(string, string) ([]agent.Event, error) { return nil, nil }

func newBenchHost(b *testing.B, numConvs, turnsPerConv, segsPerTurn int) (*Host, string) {
	b.Helper()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tools := []agent.Tool{agent.Claude, agent.Codex, agent.Pi, agent.OpenCode, agent.Grok, agent.Antigravity}
	drivers := make(map[agent.Tool]agent.Driver, len(tools))
	var disabledModels []string
	for _, tool := range tools {
		models := make([]agent.Model, 20)
		for j := range models {
			models[j] = agent.Model{
				Tool:          tool,
				ID:            fmt.Sprintf("model-%d", j),
				Name:          fmt.Sprintf("%s Model %d", tool.Name(), j),
				Provider:      tool.Name(),
				Efforts:       []string{"low", "medium", "high"},
				DefaultEffort: "high",
				Tiers:         []agent.Tier{{ID: "fast", Name: "Fast"}},
				ContextWindow: 200000,
			}
			if j >= 17 {
				disabledModels = append(disabledModels, agent.Key(tool, models[j].ID))
			}
		}
		drivers[tool] = &benchCatalogDriver{tool: tool, models: models}
	}
	h := New(Options{
		Env:            []string{},
		Tools:          tools,
		DisabledModels: disabledModels,
		Drivers:        drivers,
		Quotas:         []quota.Provider{quota.Claude, quota.Codex, quota.Grok, quota.DeepSeek},
		Home:           b.TempDir(),
		Now:            func() time.Time { return now },
	})
	b.Cleanup(func() { h.Close() })
	// Wait for discovery to settle.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := h.StateSummary(); !s.Discovering && s.Ready() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	dir := b.TempDir()
	body := strings.Repeat("Code output line for benchmark.\n", 4)
	var firstID string
	for i := range numConvs {
		id, err := h.Create(agio.Create{Dir: dir, Model: "claude:model-10", Effort: "high"})
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 {
			firstID = id
		}
	}
	h.mu.Lock()
	for _, c := range h.conversations {
		c.bound = true
		for tIdx := range turnsPerConv {
			t := transcript.New(fmt.Sprintf("t-%d", tIdx), "Fix issue", nil, now)
			for sIdx := range segsPerTurn {
				t.Apply(agent.Event{Type: agent.TextDone, Segment: fmt.Sprintf("s-%d", sIdx), Text: body})
			}
			t.Finish(transcript.Completed, now.Add(time.Second))
			c.appendTurn(t)
		}
	}
	h.mu.Unlock()
	return h, firstID
}

func BenchmarkHostStateSummary(b *testing.B) {
	h, _ := newBenchHost(b, 50, 10, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = h.StateSummary()
	}
}

func BenchmarkHostStateFull(b *testing.B) {
	h, _ := newBenchHost(b, 30, 10, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = h.State()
	}
}

func BenchmarkHostConversationTurns(b *testing.B) {
	h, id := newBenchHost(b, 50, 20, 10)
	_, rev, _, _, ok := h.ConversationTurns(id, 0)
	if !ok {
		b.Fatal("conversation not found")
	}
	b.Run("Unchanged", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, _, _, _ = h.ConversationTurns(id, rev)
		}
	})
	b.Run("Changed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, _, _, _ = h.ConversationTurns(id, rev-1)
		}
	})
}

func BenchmarkHostApplyEvent(b *testing.B) {
	h, id := newBenchHost(b, 10, 2, 4)
	h.mu.Lock()
	c := h.find(id)
	now := h.opts.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		t := transcript.New("run-1", "write code", nil, now)
		c.current = t
		c.running = true
		c.turns = c.turns[:0]
		c.appendTurn(t)
		for j := range 200 {
			h.applyEvent(c, nil, agent.Event{
				Type:    agent.TextDelta,
				Segment: "seg-0",
				Text:    "delta token ",
				Time:    now.Add(time.Duration(j) * time.Millisecond),
			})
		}
	}
	h.mu.Unlock()
}
