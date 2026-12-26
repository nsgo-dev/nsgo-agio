package wire

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

type benchBackend struct {
	mu    sync.Mutex
	state agio.State
	turns map[string][]*transcript.Turn
}

func (b *benchBackend) State() agio.State {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.state
	s.Conversations = make([]*agio.Conversation, len(b.state.Conversations))
	for i, c := range b.state.Conversations {
		cp := *c
		cp.Turns = transcript.Clone(b.turns[c.ID])
		s.Conversations[i] = &cp
	}
	return s
}

func (b *benchBackend) StateSummary() agio.State {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.state
	s.Conversations = make([]*agio.Conversation, len(b.state.Conversations))
	for i, c := range b.state.Conversations {
		cp := *c
		cp.Turns = nil
		s.Conversations[i] = &cp
	}
	return s
}

func (b *benchBackend) ConversationTurns(id string, sinceRev uint64) (string, uint64, []*transcript.Turn, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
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

func (b *benchBackend) Watch(func()) func()                { return func() {} }
func (b *benchBackend) Create(agio.Create) (string, error) { return "", nil }
func (b *benchBackend) Send(string, agio.Message) error    { return nil }
func (b *benchBackend) Stop(string) error                  { return nil }
func (b *benchBackend) Choose(string, agio.Choice) error   { return nil }
func (b *benchBackend) Remove(string) error                { return nil }
func (b *benchBackend) Discover()                          {}
func (b *benchBackend) Enable(agent.Tool, bool) error      { return nil }
func (b *benchBackend) EnableModels([]string, bool) error  { return nil }
func (b *benchBackend) RefreshQuota(quota.Provider)        {}
func (b *benchBackend) Close() error                       { return nil }

func newBenchBackend(numConvs, turnsPerConv, segsPerTurn int) *benchBackend {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tools := make([]agio.Tool, 0, 6)
	for _, tool := range []agent.Tool{agent.Claude, agent.Codex, agent.Pi, agent.OpenCode, agent.Grok, agent.Antigravity} {
		models := make([]agent.Model, 15)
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
				Images:        true,
			}
		}
		tools = append(tools, agio.Tool{
			Tool:           tool,
			Path:           "/usr/local/bin/" + string(tool),
			Version:        "1.2.3",
			Catalog:        agent.Catalog{Models: models, Model: "model-0", Effort: "high"},
			DisabledModels: []string{"model-14", "model-13"},
		})
	}
	quotas := []agio.Quota{
		{Provider: quota.Claude, Checked: now, Next: now.Add(5 * time.Minute), Usage: &quota.Usage{Plan: "Max", Windows: []quota.Window{{Minutes: 300, Percent: 25, ResetsAt: now.Add(2 * time.Hour)}}}},
		{Provider: quota.Codex, Checked: now, Next: now.Add(5 * time.Minute), Usage: &quota.Usage{Plan: "Pro", Windows: []quota.Window{{Minutes: 300, Percent: 40, ResetsAt: now.Add(3 * time.Hour)}}}},
		{Provider: quota.DeepSeek, Checked: now, Next: now.Add(5 * time.Minute), Usage: &quota.Usage{Balances: []quota.Balance{{Currency: "USD", Amount: "12.50"}}}},
	}
	convs := make([]*agio.Conversation, numConvs)
	turnsMap := make(map[string][]*transcript.Turn, numConvs)
	body := strings.Repeat("Streaming assistant response line.\n", 4)
	for i := range numConvs {
		id := fmt.Sprintf("conv-%02d", i)
		turns := make([]*transcript.Turn, turnsPerConv)
		for tIdx := range turnsPerConv {
			t := transcript.New(fmt.Sprintf("t-%d-%d", i, tIdx), "Fix the issue", nil, now)
			for sIdx := range segsPerTurn {
				t.Apply(agent.Event{Type: agent.TextDone, Segment: fmt.Sprintf("s-%d", sIdx), Text: body})
			}
			if i != 0 || tIdx < turnsPerConv-1 {
				t.Finish(transcript.Completed, now.Add(time.Second))
			}
			turns[tIdx] = t
		}
		turnsMap[id] = turns
		last := turns[len(turns)-1]
		convs[i] = &agio.Conversation{
			ID:            id,
			Title:         fmt.Sprintf("Conversation %d", i),
			Dir:           "/workspace/project",
			Model:         "claude:model-0",
			Effort:        "high",
			Bound:         true,
			Running:       i == 0,
			ContextTokens: 45000,
			ContextWindow: 200000,
			Created:       now,
			Updated:       now,
			TurnCount:     len(turns),
			LastTurn:      &agio.TurnSummary{ID: last.ID, Status: last.Status},
			HistoryLoaded: true,
			TurnsRev:      1,
		}
	}
	return &benchBackend{
		state: agio.State{
			Tools:         tools,
			Quotas:        quotas,
			LastModel:     "claude:model-0",
			Conversations: convs,
		},
		turns: turnsMap,
	}
}

func BenchmarkSessionDeltaStreaming(b *testing.B) {
	be := newBenchBackend(30, 10, 8)
	s := &session{b: be}
	// Prime initial Reset delta.
	_ = s.delta()

	active := be.state.Conversations[0]
	activeTurns := be.turns[active.ID]
	lastTurn := activeTurns[len(activeTurns)-1]
	lastSeg := lastTurn.Segments[len(lastTurn.Segments)-1]
	baseText := lastSeg.Text

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		// Alternate between two delta sizes so every tick has a genuine small streaming diff without unbounded growth.
		if i%2 == 0 {
			lastSeg.Text = baseText + "chunk-a "
		} else {
			lastSeg.Text = baseText + "chunk-a chunk-b "
		}
		active.TurnsRev++
		out := s.delta()
		if out == nil {
			b.Fatal("expected delta")
		}
		i++
	}
}

type noopHandler struct {
	done chan struct{}
}

func (h *noopHandler) Request(string, json.RawMessage, func(any, error)) {}
func (h *noopHandler) Event(string, json.RawMessage) {
	h.done <- struct{}{}
}
func (h *noopHandler) Stream(uint64, []byte) {}

func BenchmarkPeerNotifyRoundTrip(b *testing.B) {
	a, c := net.Pipe()
	recv := &noopHandler{done: make(chan struct{}, 1)}
	p1 := NewPeer(a, &noopHandler{})
	p2 := NewPeer(c, recv)
	b.Cleanup(func() {
		p1.Close()
		p2.Close()
	})
	payload := &State{
		Turns: map[string]transcript.Patch{
			"conv-00": {
				Turns: []transcript.TurnPatch{{
					ID: "t-0-9",
					Segments: []transcript.SegmentPatch{{
						Segment: transcript.Segment{ID: "s-7", Kind: transcript.Text, Text: "streaming token delta text"},
						Append:  true,
					}},
				}},
			},
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := p1.Notify(EventState, payload); err != nil {
			b.Fatal(err)
		}
		<-recv.done
	}
}

func BenchmarkClientState(b *testing.B) {
	be := newBenchBackend(30, 10, 8)
	c := &Client{
		state: be.StateSummary(),
		turns: be.turns,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = c.State()
	}
}
