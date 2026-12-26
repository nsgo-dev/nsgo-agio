package chatview

import (
	"fmt"
	"strings"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
	"github.com/nsgo-dev/nsgo/ui/chat"
)

func BenchmarkSteps(b *testing.B) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t := transcript.New("t1", "investigate bug", nil, now)
	tools := []string{"bash", "read", "edit", "grep", "ls", "web_search", "custom_tool"}
	for i := range 40 {
		id := fmt.Sprintf("seg-%d", i)
		switch i % 5 {
		case 0:
			t.Apply(agent.Event{Type: agent.ThinkingDone, Segment: id, Text: "Checking file layout and dependencies.\nSecond line."})
		case 4:
			t.Apply(agent.Event{Type: agent.TextDone, Segment: id, Text: "Found the root cause in module."})
		default:
			tool := tools[i%len(tools)]
			t.Apply(agent.Event{Type: agent.ToolStart, Segment: id, Tool: tool, Preview: "/workspace/project/internal/pkg/service.go"})
			t.Apply(agent.Event{Type: agent.ToolEnd, Segment: id, Tool: tool, Text: "ok\n"})
		}
	}
	msgs := locales.In(locales.Source)
	md := func(text string) chat.View { return nil }
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = steps(msgs, t, md)
	}
}

func BenchmarkTaskGroups(b *testing.B) {
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	convs := make([]*agio.Conversation, 100)
	for i := range convs {
		convs[i] = &agio.Conversation{
			ID:      fmt.Sprintf("c-%03d", i),
			Title:   fmt.Sprintf("Task %d", i),
			Dir:     "/workspace/app",
			Bound:   true,
			Running: i < 3,
			Updated: now.Add(-time.Duration(i*12) * time.Hour),
		}
	}
	s := agio.State{Conversations: convs}
	msgs := locales.In(locales.Source)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = taskGroups(msgs, s, now)
	}
}

func BenchmarkQuotaSummary(b *testing.B) {
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	q := &agio.Quota{
		Provider: quota.Claude,
		Usage: &quota.Usage{
			Plan: "Max (20x)",
			Windows: []quota.Window{
				{Minutes: 300, Percent: 35, ResetsAt: now.Add(2 * time.Hour)},
				{Minutes: 7 * 24 * 60, Percent: 60, ResetsAt: now.Add(72 * time.Hour)},
				{Minutes: 7 * 24 * 60, Scope: "Opus", Percent: 15, ResetsAt: now.Add(72 * time.Hour)},
				{Minutes: 7 * 24 * 60, Scope: "Sonnet", Percent: 40, ResetsAt: now.Add(72 * time.Hour)},
			},
			Balances: []quota.Balance{
				{Currency: "USD", Amount: "42.50"},
			},
		},
	}
	msgs := locales.In(locales.Source)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = quotaSummary(msgs, q, now)
	}
}

func BenchmarkPathBase(b *testing.B) {
	paths := []string{
		"/Users/dev/workspace/nsgo-agio/chatview/conversation.go",
		`/workspace/project/trailing/`,
		`C:\Users\dev\workspace\app\main.go`,
		"plain.go",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, p := range paths {
			_ = pathBase(p)
		}
	}
}

func BenchmarkModelRefresh(b *testing.B) {
	dir := b.TempDir()
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{}, Home: b.TempDir()})
	b.Cleanup(func() { h.Close() })
	for i := range 30 {
		id, err := h.Create(agio.Create{Dir: dir, Title: fmt.Sprintf("Task %d", i)})
		if err != nil {
			b.Fatal(err)
		}
		_ = id
	}
	// Populate turns via a custom backend wrapper that mirrors StateReader.
	body := strings.Repeat("Response text line.\n", 6)
	base := h.StateSummary()
	turns := make(map[string][]*transcript.Turn, len(base.Conversations))
	for _, c := range base.Conversations {
		ts := make([]*transcript.Turn, 10)
		for j := range ts {
			t := transcript.New(fmt.Sprintf("t-%d", j), "prompt", nil, time.Now())
			for k := range 8 {
				t.Apply(agent.Event{Type: agent.TextDone, Segment: fmt.Sprintf("s-%d", k), Text: body})
			}
			ts[j] = t
		}
		turns[c.ID] = ts
		c.TurnCount = len(ts)
		c.HistoryLoaded = true
		c.TurnsRev = 1
	}
	be := &benchModelBackend{state: base, turns: turns}
	var m *Model
	app := nsgotest.Start(b, func(cx *core.Scope) core.Node {
		m = &Model{
			backend: be,
			cx:      cx,
			state:   be.State(),
			rev:     core.NewSignal(cx, uint64(0)),
			clock:   core.NewSignal(cx, time.Now()),
			notice:  core.NewSignal(cx, ""),
		}
		return core.View{}
	}, nsgotest.Size(400, 300))
	_ = app
	// Prime refresh once so any caches are warm before timing steady-state streaming.
	m.refresh()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Simulate 1 active conversation ticking its TurnsRev.
		be.state.Conversations[0].TurnsRev++
		m.refresh()
	}
}

type benchModelBackend struct {
	state agio.State
	turns map[string][]*transcript.Turn
}

func (b *benchModelBackend) State() agio.State {
	s := b.state
	s.Conversations = make([]*agio.Conversation, len(b.state.Conversations))
	for i, c := range b.state.Conversations {
		cp := *c
		cp.Turns = transcript.Clone(b.turns[c.ID])
		s.Conversations[i] = &cp
	}
	return s
}

func (b *benchModelBackend) StateSummary() agio.State {
	s := b.state
	s.Conversations = make([]*agio.Conversation, len(b.state.Conversations))
	for i, c := range b.state.Conversations {
		cp := *c
		cp.Turns = nil
		s.Conversations[i] = &cp
	}
	return s
}

func (b *benchModelBackend) ConversationTurns(id string, sinceRev uint64) (string, uint64, []*transcript.Turn, bool, bool) {
	for _, c := range b.state.Conversations {
		if c.ID == id {
			if c.TurnsRev == sinceRev {
				return c.Dir, c.TurnsRev, nil, false, true
			}
			return c.Dir, c.TurnsRev, transcript.Clone(b.turns[id]), true, true
		}
	}
	return "", 0, nil, false, false
}

func (b *benchModelBackend) Watch(func()) func()                { return func() {} }
func (b *benchModelBackend) Create(agio.Create) (string, error) { return "", nil }
func (b *benchModelBackend) Send(string, agio.Message) error    { return nil }
func (b *benchModelBackend) Stop(string) error                  { return nil }
func (b *benchModelBackend) Choose(string, agio.Choice) error   { return nil }
func (b *benchModelBackend) Remove(string) error                { return nil }
func (b *benchModelBackend) Discover()                          {}
func (b *benchModelBackend) Enable(agent.Tool, bool) error      { return nil }
func (b *benchModelBackend) EnableModels([]string, bool) error  { return nil }
func (b *benchModelBackend) RefreshQuota(quota.Provider)        {}
func (b *benchModelBackend) Close() error                       { return nil }
