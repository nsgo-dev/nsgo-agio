package wire

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// connect serves a host with the fake agent to a client over a pipe.
func connect(t *testing.T, token string) (*host.Host, *Client, error) {
	t.Helper()
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	server, conn := net.Pipe()
	go Serve(h, server, "secret")
	c, err := Connect(conn, token)
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return h, c, err
}

func waitFor(t *testing.T, b agio.Backend, ok func(agio.State) bool) agio.State {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := b.State(); ok(s) {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state never matched: %+v", b.State())
	return agio.State{}
}

func TestClientMirrorsTheHost(t *testing.T) {
	_, c, err := connect(t, "secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })
	id, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if c.State().Conversation(id) == nil {
		t.Fatal("created conversation not shown yet")
	}
	if err := c.Send(id, agio.Message{Text: "over the wire"}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && len(conv.Turns) == 1 && conv.Turns[0].Status == transcript.Completed
	})
	conv := s.Conversation(id)
	if conv.Turns[0].Final().Text != "echo: over the wire" || conv.Title != "over the wire" || conv.Model != "claude:opus" || s.LastModel != "claude:opus" {
		t.Fatalf("mirrored %+v, %+v (lastModel=%q)", conv, conv.Turns[0], s.LastModel)
	}
	haiku := "claude:haiku"
	if err := c.Choose(id, agio.Choice{Model: &haiku}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Conversation(id).Model == haiku && s.LastModel == haiku })
	if err := c.Remove(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return len(s.Conversations) == 0 })
	if err := c.Send("missing", agio.Message{Text: "x"}); err == nil {
		t.Fatal("sent to a missing conversation")
	}
}

func TestWrongTokenIsRefused(t *testing.T) {
	if _, _, err := connect(t, "guess"); err == nil {
		t.Fatal("connected with a wrong token")
	}
}

func TestClientReportsDisconnection(t *testing.T) {
	h, c, err := connect(t, "secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })
	h.Close()
	c.Close()
	waitFor(t, c, func(s agio.State) bool { return s.Err != "" })
}

func TestClientEnablesTools(t *testing.T) {
	h, c, err := connect(t, "secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })
	if err := c.Enable(agent.Claude, false); err != nil {
		t.Fatal(err)
	}
	if h.State().Ready() {
		t.Fatal("the host's tool is still on")
	}
	waitFor(t, c, func(s agio.State) bool { return len(s.Tools) == 1 && s.Tools[0].Disabled })
}

func TestClientEnablesModels(t *testing.T) {
	h, c, err := connect(t, "secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })
	if err := c.EnableModels([]string{"claude:haiku"}, false); err != nil {
		t.Fatal(err)
	}
	if got := h.State().Tools[0].DisabledModels; len(got) != 1 {
		t.Fatalf("the host's models off = %v", got)
	}
	waitFor(t, c, func(s agio.State) bool { return len(s.Tools[0].DisabledModels) == 1 })
}

func TestClientMirrorsQueuedMessagesAndCancelsThem(t *testing.T) {
	hold := make(chan struct{})
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{HoldWait: hold}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	server, conn := net.Pipe()
	go Serve(h, server, "secret")
	c, err := Connect(conn, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })

	id, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id, agio.Message{Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && conv.Running && len(conv.Turns) == 1 && len(conv.Turns[0].Segments) == 1
	})
	if err := c.Send(id, agio.Message{Text: "q1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id, agio.Message{Text: "q2"}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, c, func(s agio.State) bool { return len(s.Conversation(id).Queued) == 2 })
	q1 := s.Conversation(id).Queued[0]
	if q1.Text != "q1" || s.Conversation(id).Queued[1].Text != "q2" {
		t.Fatalf("queued = %+v", s.Conversation(id).Queued)
	}
	if err := c.CancelQueued(id, q1.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		q := s.Conversation(id).Queued
		return len(q) == 1 && q[0].Text == "q2"
	})
	close(hold)
	s = waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return !conv.Running && len(conv.Queued) == 0 && len(conv.Turns) == 2 && conv.Turns[1].Status == transcript.Completed
	})
	if s.Conversation(id).Turns[1].Final().Text != "echo: q2" {
		t.Fatalf("turn 2 = %+v", s.Conversation(id).Turns[1])
	}
}

type wireSteerDriver struct {
	*fakeagent.Driver
	steers atomic.Int32
}

func (d *wireSteerDriver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	s, info, err := d.Driver.Start(o, onEvent, onExit)
	if err != nil {
		return nil, info, err
	}
	return &wireSteerSession{Session: s, steers: &d.steers}, info, nil
}

type wireSteerSession struct {
	agent.Session
	steers *atomic.Int32
}

func (s *wireSteerSession) Steer(context.Context, agent.Prompt) error {
	s.steers.Add(1)
	return nil
}

func TestClientPassesQueueFlagOverWire(t *testing.T) {
	hold := make(chan struct{})
	d := &wireSteerDriver{Driver: &fakeagent.Driver{HoldWait: hold}}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: d}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	server, conn := net.Pipe()
	go Serve(h, server, "secret")
	c, err := Connect(conn, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })

	id, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id, agio.Message{Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && conv.Running && len(conv.Turns) == 1 && len(conv.Turns[0].Segments) == 1
	})
	if err := c.Send(id, agio.Message{Text: "queued over wire", Queue: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		q := s.Conversation(id).Queued
		return len(q) == 1 && q[0].Text == "queued over wire"
	})
	if got := d.steers.Load(); got != 0 {
		t.Fatalf("steers = %d, want 0", got)
	}
	close(hold)
	s := waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return !conv.Running && len(conv.Queued) == 0 && len(conv.Turns) == 2 && conv.Turns[1].Status == transcript.Completed
	})
	if s.Conversation(id).Turns[1].Final().Text != "echo: queued over wire" || d.steers.Load() != 0 {
		t.Fatalf("turn 2 = %+v, steers = %d", s.Conversation(id).Turns[1], d.steers.Load())
	}
}

func TestClientMirrorsQuotaNoCredentials(t *testing.T) {
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		return quota.Usage{}, quota.ErrNoCredentials
	}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{}, Home: t.TempDir(),
		ReadQuota: read, Quotas: []quota.Provider{quota.Claude}})
	t.Cleanup(func() { h.Close() })
	server, conn := net.Pipe()
	go Serve(h, server, "secret")
	c, err := Connect(conn, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	s := waitFor(t, c, func(s agio.State) bool {
		return len(s.Quotas) == 1 && !s.Quotas[0].Checking
	})
	if s.Quotas[0].Provider != quota.Claude || !s.Quotas[0].NoCredentials || s.Quotas[0].Err == "" {
		t.Fatalf("mirrored quota = %+v", s.Quotas[0])
	}
}

type observingStateReader struct {
	*host.Host
	stateCalls   atomic.Int32
	summaryCalls atomic.Int32
	turnsCalls   atomic.Int32
}

func (o *observingStateReader) State() agio.State {
	o.stateCalls.Add(1)
	return o.Host.State()
}

func (o *observingStateReader) StateSummary() agio.State {
	o.summaryCalls.Add(1)
	return o.Host.StateSummary()
}

func (o *observingStateReader) ConversationTurns(id string, sinceRev uint64) (string, uint64, []*transcript.Turn, bool, bool) {
	o.turnsCalls.Add(1)
	return o.Host.ConversationTurns(id, sinceRev)
}

func TestServeUsesStateReaderAndMirrorsMetadata(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	obs := &observingStateReader{Host: h}

	server, conn := net.Pipe()
	go Serve(obs, server, "secret")
	c, err := Connect(conn, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })

	// Create two conversations; send to both so each gets turns.
	id1, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id1, agio.Message{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id2, agio.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, c, func(s agio.State) bool {
		c1, c2 := s.Conversation(id1), s.Conversation(id2)
		return c1 != nil && c2 != nil && !c1.Running && !c2.Running &&
			c1.TurnCount == 1 && c2.TurnCount == 1 &&
			c1.LastTurn != nil && c1.LastTurn.Status == transcript.Completed &&
			c2.LastTurn != nil && c2.LastTurn.Status == transcript.Completed
	})
	if !s.Conversation(id1).HistoryLoaded || !s.Conversation(id2).HistoryLoaded {
		t.Fatalf("HistoryLoaded not mirrored: %+v %+v", s.Conversation(id1), s.Conversation(id2))
	}

	// Serve must have used StateSummary instead of State.
	if got := obs.stateCalls.Load(); got != 0 {
		t.Fatalf("Serve called State() %d times instead of StateSummary()", got)
	}
	if got := obs.summaryCalls.Load(); got == 0 {
		t.Fatal("Serve never called StateSummary()")
	}

	// Updating only conversation 1's title must not clone turns for either conversation.
	turnsBefore := obs.turnsCalls.Load()
	renamed := "Renamed"
	if err := c.Choose(id1, agio.Choice{Title: &renamed}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Conversation(id1).Title == renamed })
	if got := obs.turnsCalls.Load(); got != turnsBefore {
		t.Fatalf("ConversationTurns called %d extra times on title change, want 0", got-turnsBefore)
	}

	// Unloading id1 on the host propagates HistoryLoaded=false and clears turns while preserving TurnCount and LastTurn.
	h.UnloadHistory(id1)
	s = waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id1)
		return conv != nil && !conv.HistoryLoaded && len(conv.Turns) == 0
	})
	conv1 := s.Conversation(id1)
	if conv1.TurnCount != 1 || conv1.LastTurn == nil || conv1.LastTurn.Status != transcript.Completed {
		t.Fatalf("metadata lost over wire after unload: %+v", conv1)
	}
}

func TestClientImplementsStateReader(t *testing.T) {
	h, c, err := connect(t, "secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool { return s.Ready() })

	id, err := c.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(id, agio.Message{Text: "hello reader"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && len(conv.Turns) == 1 && conv.Turns[0].Status == transcript.Completed
	})

	sum := c.StateSummary()
	conv := sum.Conversation(id)
	if conv == nil || conv.Turns != nil || conv.TurnsRev == 0 || conv.TurnCount != 1 {
		t.Fatalf("StateSummary conv = %+v", conv)
	}
	dir, rev, turns, changed, ok := c.ConversationTurns(id, 0)
	if !ok || !changed || rev != conv.TurnsRev || dir != conv.Dir || len(turns) != 1 || turns[0].Final().Text != "echo: hello reader" {
		t.Fatalf("ConversationTurns(0) = (%q, %d, %+v, %v, %v)", dir, rev, turns, changed, ok)
	}
	_, rev2, turns2, changed2, ok2 := c.ConversationTurns(id, rev)
	if !ok2 || changed2 || rev2 != rev || turns2 != nil {
		t.Fatalf("ConversationTurns(rev) = (%d, %+v, %v, %v)", rev2, turns2, changed2, ok2)
	}
	if _, _, _, _, exists := c.ConversationTurns("missing", 0); exists {
		t.Fatal("ConversationTurns reported missing conversation as existing")
	}

	// Sending a second turn must bump TurnsRev on Client.
	if err := c.Send(id, agio.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && len(conv.Turns) == 2 && conv.Turns[1].Status == transcript.Completed
	})
	_, rev3, turns3, changed3, ok3 := c.ConversationTurns(id, rev)
	if !ok3 || !changed3 || rev3 <= rev || len(turns3) != 2 {
		t.Fatalf("ConversationTurns after second turn = (%d, len=%d, %v, %v)", rev3, len(turns3), changed3, ok3)
	}
	_ = h
}

func TestDeltaEqualityMatchesFieldMutations(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	baseHead := Head{
		Discovering: false,
		LastModel:   "claude:opus",
		Tools: []agio.Tool{{
			Tool:           agent.Claude,
			Path:           "/bin/claude",
			Version:        "1.0",
			DisabledModels: []string{"haiku"},
			Catalog: agent.Catalog{
				Model:  "opus",
				Effort: "high",
				Models: []agent.Model{{Tool: agent.Claude, ID: "opus", Name: "Opus", Efforts: []string{"high"}, Tiers: []agent.Tier{{ID: "fast", Name: "Fast"}}}},
			},
		}},
		Quotas: []agio.Quota{{
			Provider: quota.Claude,
			Checked:  now,
			Next:     now.Add(time.Minute),
			Usage: &quota.Usage{
				Plan:     "Max",
				Windows:  []quota.Window{{Minutes: 300, Percent: 20, ResetsAt: now.Add(time.Hour)}},
				Balances: []quota.Balance{{Currency: "USD", Amount: "10.00"}},
			},
		}},
	}
	if !headEqual(baseHead, baseHead) {
		t.Fatal("identical heads compared unequal")
	}
	diffHead := baseHead
	diffHead.Tools = []agio.Tool{baseHead.Tools[0]}
	diffHead.Tools[0].DisabledModels = []string{"sonnet"}
	if headEqual(baseHead, diffHead) {
		t.Fatal("disabledModels change missed")
	}
	// Different timezone offset for same instant must be treated as unequal to match JSON RFC3339.
	tzHead := baseHead
	tzHead.Quotas = []agio.Quota{baseHead.Quotas[0]}
	tzHead.Quotas[0].Checked = now.In(time.FixedZone("JST", 9*3600))
	if headEqual(baseHead, tzHead) {
		t.Fatal("timezone offset change missed")
	}

	c1 := &agio.Conversation{
		ID: "c1", Title: "A", Dir: "/tmp", Model: "claude:opus", Created: now, Updated: now,
		TurnCount: 1, LastTurn: &agio.TurnSummary{ID: "t1", Status: transcript.Completed},
		Queued:   []agio.QueuedMessage{{ID: "q1", Text: "next", Files: []string{"a.go"}}},
		TurnsRev: 1,
	}
	c2 := *c1
	c2.TurnsRev = 2 // json:"-" field must not make conversations unequal
	if !conversationsEqual([]*agio.Conversation{c1}, []*agio.Conversation{&c2}) {
		t.Fatal("TurnsRev-only difference treated as unequal")
	}
	c3 := *c1
	c3.LastTurn = &agio.TurnSummary{ID: "t1", Status: transcript.Failed, Err: "boom"}
	if conversationsEqual([]*agio.Conversation{c1}, []*agio.Conversation{&c3}) {
		t.Fatal("LastTurn change missed")
	}
}

func TestClientStateSnapshotCacheInvalidatesOnPatchAndReset(t *testing.T) {
	be := newBenchBackend(2, 2, 2)
	c := &Client{
		state:    be.StateSummary(),
		turns:    be.turns,
		turnsRev: map[string]uint64{"conv-00": 1, "conv-01": 1},
	}
	s1 := c.State()
	s2 := c.State()
	if len(s1.Conversations) != 2 || len(s1.Conversations[0].Turns) != 2 {
		t.Fatalf("unexpected initial state: %+v", s1)
	}
	if &s1.Conversations[0].Turns[0] != &s2.Conversations[0].Turns[0] {
		t.Fatal("unchanged conversation turns were not cached across State() calls")
	}
	// Incoming patch for conv-00 must invalidate conv-00 cache without touching s1 or conv-01 cache.
	patchBytes, err := json.Marshal(State{
		Turns: map[string]transcript.Patch{
			"conv-00": {
				Turns: []transcript.TurnPatch{{
					ID: "t-0-1",
					Segments: []transcript.SegmentPatch{{
						Segment: transcript.Segment{ID: "s-1", Kind: transcript.Text, Text: " PATCHED"},
						Append:  true,
					}},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Event(EventState, patchBytes)
	s3 := c.State()
	if strings.HasSuffix(s1.Conversations[0].Turns[1].Segments[1].Text, " PATCHED") {
		t.Fatal("previous State() snapshot was mutated by incoming patch")
	}
	if !strings.HasSuffix(s3.Conversations[0].Turns[1].Segments[1].Text, " PATCHED") {
		t.Fatalf("patched State() missing appended text: %q", s3.Conversations[0].Turns[1].Segments[1].Text)
	}
	// Reset must clear cached snapshots.
	resetBytes, err := json.Marshal(State{Reset: true})
	if err != nil {
		t.Fatal(err)
	}
	c.Event(EventState, resetBytes)
	s4 := c.State()
	if len(s4.Conversations[0].Turns) != 0 {
		t.Fatalf("Reset did not clear turns snapshot: len=%d", len(s4.Conversations[0].Turns))
	}
}
