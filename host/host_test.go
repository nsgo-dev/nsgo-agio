package host

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/acp"
	"github.com/nsgo-dev/nsgo-agio/agent/claude"
	"github.com/nsgo-dev/nsgo-agio/agent/codex"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

func newHost(t *testing.T, d *fakeagent.Driver) *Host {
	t.Helper()
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	return h
}

// waitFor waits until the host's state satisfies ok.
func waitFor(t *testing.T, b agio.Backend, ok func(agio.State) bool) agio.State {
	t.Helper()
	changed := make(chan struct{}, 1)
	stop := b.Watch(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	deadline := time.After(5 * time.Second)
	for {
		if s := b.State(); ok(s) {
			return s
		}
		select {
		case <-changed:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("state never matched: %+v", b.State())
		}
	}
}

func TestSystemPromptsJoinTheHostsAndTheConversations(t *testing.T) {
	d := &fakeagent.Driver{}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
		Home: t.TempDir(), SystemPrompt: "Use the app's tools."})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	for _, own := range []string{"", " Fix the bug. "} {
		id, err := h.Create(agio.Create{Dir: t.TempDir(), SystemPrompt: own})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Send(id, agio.Message{Text: "go"}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, h, func(s agio.State) bool { return s.Conversation(id).Cursor != "" })
	}
	started := d.Started()
	if len(started) != 2 || started[0].SystemPrompt != "Use the app's tools." ||
		started[1].SystemPrompt != "Use the app's tools.\n\nFix the bug." {
		t.Fatalf("started = %+v", started)
	}
}

func TestSkillsJoinTheHostsAndTheConversations(t *testing.T) {
	skill := func() string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, agent.SkillFile), nil, 0o644)
		return dir
	}
	shared, own := skill(), skill()
	d := &fakeagent.Driver{}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
		Home: t.TempDir(), Skills: []string{shared}})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	if _, err := h.Create(agio.Create{Dir: t.TempDir(), Skills: []string{t.TempDir()}}); err == nil {
		t.Fatal("created a conversation with a directory that is no skill")
	}
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Skills: []string{own, shared + string(filepath.Separator)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool { return s.Conversation(id).Cursor != "" })
	if started := d.Started(); len(started) != 1 || !slices.Equal(started[0].Skills, []string{shared, own}) {
		t.Fatalf("started = %+v", started)
	}
}

func TestMCPServersJoinTheHostsAndTheConversations(t *testing.T) {
	d := &fakeagent.Driver{}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
		Home: t.TempDir(), MCPServers: []agent.MCPServer{{Name: "docs", Command: "docs-mcp"}, {Name: "web", URL: "https://a.example/mcp"}}})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	if _, err := h.Create(agio.Create{Dir: t.TempDir(), MCPServers: []agent.MCPServer{{Name: "bad name", Command: "x"}}}); err == nil {
		t.Fatal("created a conversation with an invalid MCP server")
	}
	id, err := h.Create(agio.Create{Dir: t.TempDir(), MCPServers: []agent.MCPServer{{Name: "web", URL: "https://b.example/mcp"}, {Name: "own", Command: "own-mcp"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool { return s.Conversation(id).Cursor != "" })
	started := d.Started()
	if len(started) != 1 {
		t.Fatalf("started = %+v", started)
	}
	var names []string
	for _, m := range started[0].MCPServers {
		names = append(names, m.Name+" "+m.Command+m.URL)
	}
	if !slices.Equal(names, []string{"docs docs-mcp", "web https://b.example/mcp", "own own-mcp"}) {
		t.Fatalf("started = %+v", started)
	}
}

func TestEnvReachesTheResumedAgent(t *testing.T) {
	d := &fakeagent.Driver{}
	h := newHost(t, d)
	if _, err := h.Create(agio.Create{Dir: t.TempDir(), Env: map[string]string{"PATH": "/opt/test/bin"}}); err == nil {
		t.Fatal("created a conversation replacing PATH")
	}
	env := map[string]string{"AGIO_TEST_TASK": "t1", "PATH": "/opt/test/bin:$PATH"}
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Cursor: "saved", Model: "claude:opus", Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool { return len(d.Started()) == 1 })
	if started := d.Started(); started[0].Cursor != "saved" || !maps.Equal(started[0].Env, env) {
		t.Fatalf("started = %+v", started)
	}
}

func TestSendFoldsTheReply(t *testing.T) {
	d := &fakeagent.Driver{}
	h := newHost(t, d)
	dir := t.TempDir()
	id, err := h.Create(agio.Create{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	c := h.State().Conversation(id)
	if c.Model != "claude:opus" || c.Effort != "high" || c.Bound || c.ContextWindow != 1000 {
		t.Fatalf("new conversation = %+v", c)
	}
	if err := h.Send(id, agio.Message{Text: "hello\nworld"}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
	})
	c = s.Conversation(id)
	if final := c.Turns[0].Final(); final == nil || final.Text != "echo: hello\nworld" {
		t.Fatalf("turn = %+v", c.Turns[0])
	}
	if c.Title != "hello" || c.Cursor != "claude-session" || !c.Bound || c.Running || c.ContextTokens != 42 {
		t.Fatalf("conversation = %+v", c)
	}
	if started := d.Started(); len(started) != 1 || started[0].Dir != dir || started[0].Settings != (agent.Settings{Model: "opus", Effort: "high"}) {
		t.Fatalf("started = %+v", started)
	}
}

func TestMessageInterruptsTheRun(t *testing.T) {
	h := newHost(t, &fakeagent.Driver{})
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Send(id, agio.Message{Text: "queued"})
	waitFor(t, h, func(s agio.State) bool { return len(s.Conversation(id).Queued) == 1 })
	h.Send(id, agio.Message{Text: "next", Interrupt: true})
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	c := s.Conversation(id)
	if len(c.Queued) != 0 || c.Turns[0].Status != transcript.Cancelled || c.Turns[1].Final().Text != "echo: next" {
		t.Fatalf("after interrupt: queued=%+v turns=%+v, %+v", c.Queued, c.Turns[0], c.Turns[1])
	}
}

func TestSendQueuesWhenDriverCannotSteerAndDeliversOnSettle(t *testing.T) {
	hold := make(chan struct{})
	d := &fakeagent.Driver{HoldWait: hold}
	h := newHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})

	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})

	// Non-interrupting sends queue without aborting the active turn.
	if err := h.Send(id, agio.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	c := h.State().Conversation(id)
	if !c.Running || len(c.Turns) != 1 || c.Turns[0].Status != transcript.Running || len(c.Queued) != 2 ||
		c.Queued[0].Text != "second" || c.Queued[1].Text != "third" {
		t.Fatalf("while running with queue: %+v", c)
	}

	// Let the first run settle naturally; queued messages deliver in FIFO order.
	close(hold)
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 3 && c.Turns[2].Status == transcript.Completed
	})
	turns := s.Conversation(id).Turns
	if turns[0].Status != transcript.Completed || turns[0].Final().Text != "waited" ||
		turns[1].Status != transcript.Completed || turns[1].Final().Text != "echo: second" ||
		turns[2].Status != transcript.Completed || turns[2].Final().Text != "echo: third" {
		t.Fatalf("turns = %+v, %+v, %+v", turns[0], turns[1], turns[2])
	}
	if got := d.Prompted(); !slices.Equal(got, []string{"wait", "second", "third"}) {
		t.Fatalf("prompted = %q", got)
	}
}

func TestStopClearsQueuedMessagesWithoutSending(t *testing.T) {
	d := &fakeagent.Driver{}
	h := newHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})

	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Send(id, agio.Message{Text: "do not send 1"})
	h.Send(id, agio.Message{Text: "do not send 2"})
	if got := len(h.State().Conversation(id).Queued); got != 2 {
		t.Fatalf("queued = %d, want 2", got)
	}

	if err := h.Stop(id); err != nil {
		t.Fatal(err)
	}
	c := h.State().Conversation(id)
	if c.Running || len(c.Queued) != 0 || c.Turns[0].Status != transcript.Cancelled {
		t.Fatalf("after Stop: running=%v queued=%+v status=%v", c.Running, c.Queued, c.Turns[0].Status)
	}
	// Give any stray callbacks time to run; queued prompts must never reach the driver.
	time.Sleep(80 * time.Millisecond)
	if got := d.Prompted(); !slices.Equal(got, []string{"wait"}) {
		t.Fatalf("queued messages were sent after Stop: %q", got)
	}
}

func TestCancelQueuedRemovesOneOrAll(t *testing.T) {
	hold := make(chan struct{})
	d := &fakeagent.Driver{HoldWait: hold}
	h := newHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})

	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Send(id, agio.Message{Text: "q1"})
	h.Send(id, agio.Message{Text: "q2"})
	h.Send(id, agio.Message{Text: "q3"})
	queued := h.State().Conversation(id).Queued
	if len(queued) != 3 {
		t.Fatalf("queued = %+v", queued)
	}
	if err := h.CancelQueued(id, queued[1].ID); err != nil {
		t.Fatal(err)
	}
	queued = h.State().Conversation(id).Queued
	if len(queued) != 2 || queued[0].Text != "q1" || queued[1].Text != "q3" {
		t.Fatalf("after removing middle: %+v", queued)
	}
	if err := h.CancelQueued(id, queued[1].ID); err != nil {
		t.Fatal(err)
	}
	close(hold)
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	if s.Conversation(id).Turns[1].Prompt != "q1" || !slices.Equal(d.Prompted(), []string{"wait", "q1"}) {
		t.Fatalf("unexpected delivery after CancelQueued: prompted=%q turns=%+v", d.Prompted(), s.Conversation(id).Turns)
	}
}

// steerDriver is a test driver whose sessions implement agent.Steerer.
type steerDriver struct {
	mu       sync.Mutex
	onSteer  func(s *steerSession, p agent.Prompt) error
	sessions []*steerSession
	prompts  []string
	steers   []agent.Prompt
	aborts   int
}

func (d *steerDriver) Tool() agent.Tool { return agent.Builtin }

func (d *steerDriver) Catalog(context.Context, string) (agent.Catalog, error) {
	return agent.Catalog{Model: "m1", Models: []agent.Model{{Tool: agent.Builtin, ID: "m1", Name: "M1"}}}, nil
}

func (d *steerDriver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	s := &steerSession{d: d, emit: onEvent, exit: onExit}
	d.mu.Lock()
	d.sessions = append(d.sessions, s)
	d.mu.Unlock()
	return s, agent.Info{Cursor: "steer-session", Settings: o.Settings}, nil
}

func (d *steerDriver) History(string, string) ([]agent.Event, error) { return nil, nil }

type steerSession struct {
	d    *steerDriver
	emit func(agent.Event)
	exit func(error)

	mu   sync.Mutex
	busy bool
}

func (s *steerSession) Prompt(_ context.Context, p agent.Prompt) error {
	s.d.mu.Lock()
	s.d.prompts = append(s.d.prompts, p.Text)
	s.d.mu.Unlock()
	s.mu.Lock()
	s.busy = p.Text == "wait"
	s.mu.Unlock()
	s.emit(agent.Event{Type: agent.Started})
	if p.Text == "wait" {
		s.emit(agent.Event{Type: agent.ToolStart, Segment: "tool-1", Tool: "bash", Preview: "work"})
		return nil
	}
	s.emit(agent.Event{Type: agent.TextDone, Segment: "reply", Text: "prompt: " + p.Text})
	s.emit(agent.Event{Type: agent.Settled})
	return nil
}

func (s *steerSession) Steer(_ context.Context, p agent.Prompt) error {
	s.d.mu.Lock()
	s.d.steers = append(s.d.steers, p)
	fn := s.d.onSteer
	s.d.mu.Unlock()
	if fn != nil {
		return fn(s, p)
	}
	return agent.ErrSteerUnsupported
}

func (s *steerSession) finishToolAndSettle(reply string) {
	s.mu.Lock()
	s.busy = false
	s.mu.Unlock()
	s.emit(agent.Event{Type: agent.ToolEnd, Segment: "tool-1", Tool: "bash", Text: "ok"})
	if reply != "" {
		s.emit(agent.Event{Type: agent.TextDone, Segment: "reply-1", Text: reply})
	}
	s.emit(agent.Event{Type: agent.Settled})
}

func (s *steerSession) Abort(context.Context) error {
	s.d.mu.Lock()
	s.d.aborts++
	s.d.mu.Unlock()
	s.mu.Lock()
	busy := s.busy
	s.busy = false
	s.mu.Unlock()
	if busy {
		s.emit(agent.Event{Type: agent.Settled, Aborted: true})
	}
	return nil
}

func (s *steerSession) Configure(context.Context, agent.Settings) error { return nil }
func (s *steerSession) Close(time.Duration)                             { s.exit(nil) }

func newSteerHost(t *testing.T, d *steerDriver) *Host {
	t.Helper()
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Builtin}, Drivers: map[agent.Tool]agent.Driver{agent.Builtin: d}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	return h
}

func TestSendSteersWhenSessionSupportsSteerer(t *testing.T) {
	d := &steerDriver{
		onSteer: func(s *steerSession, p agent.Prompt) error {
			go func() {
				// Tool finishes cleanly before the steered user message takes effect.
				s.emit(agent.Event{Type: agent.ToolEnd, Segment: "tool-1", Tool: "bash", Text: "ok"})
				s.emit(agent.Event{Type: agent.UserMessage, Text: p.Message()})
				s.emit(agent.Event{Type: agent.TextDone, Segment: "reply-2", Text: "steered: " + p.Text})
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
				s.emit(agent.Event{Type: agent.Settled})
			}()
			return nil
		},
	}
	h := newSteerHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})

	attach := filepath.Join(t.TempDir(), "spec.txt")
	if err := h.Send(id, agio.Message{Text: "redirect", Files: []string{attach}}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	c := s.Conversation(id)
	if len(c.Queued) != 0 || c.Turns[0].Status != transcript.Completed ||
		c.Turns[1].Prompt != "redirect" || !slices.Equal(c.Turns[1].Files, []string{attach}) ||
		c.Turns[1].Final().Text != "steered: redirect" {
		t.Fatalf("steered conversation = %+v, turns = %+v, %+v", c, c.Turns[0], c.Turns[1])
	}
	d.mu.Lock()
	aborts, prompts, steers := d.aborts, slices.Clone(d.prompts), len(d.steers)
	d.mu.Unlock()
	if aborts != 0 || !slices.Equal(prompts, []string{"wait"}) || steers != 1 {
		t.Fatalf("aborts=%d prompts=%q steers=%d", aborts, prompts, steers)
	}
}

func TestSendQueueOnSteererQueuesAndDeliversOnSettle(t *testing.T) {
	d := &steerDriver{
		onSteer: func(*steerSession, agent.Prompt) error {
			t.Error("Steer was called for an explicitly queued message")
			return nil
		},
	}
	h := newSteerHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})

	// On an idle conversation, Queue: true starts a new turn immediately.
	if err := h.Send(id, agio.Message{Text: "idle", Queue: true}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
	})
	if s.Conversation(id).Turns[0].Final().Text != "prompt: idle" || len(s.Conversation(id).Queued) != 0 {
		t.Fatalf("idle queue send = %+v, turn = %+v", s.Conversation(id), s.Conversation(id).Turns[0])
	}

	// While running on a Steerer session, Queue: true skips Steer and appends to Queued.
	if err := h.Send(id, agio.Message{Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c.Running && len(c.Turns) == 2 && len(c.Turns[1].Segments) == 1
	})
	if err := h.Send(id, agio.Message{Text: "q1", Queue: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "q2", Queue: true}); err != nil {
		t.Fatal(err)
	}
	c := h.State().Conversation(id)
	if !c.Running || len(c.Turns) != 2 || len(c.Queued) != 2 || c.Queued[0].Text != "q1" || c.Queued[1].Text != "q2" {
		t.Fatalf("while running with Queue: true = %+v", c)
	}

	// Settling the active run delivers the queued messages in FIFO order.
	d.sessions[0].finishToolAndSettle("waited")
	s = waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 4 && c.Turns[3].Status == transcript.Completed
	})
	turns := s.Conversation(id).Turns
	if turns[1].Final().Text != "waited" || turns[2].Final().Text != "prompt: q1" || turns[3].Final().Text != "prompt: q2" {
		t.Fatalf("turns = %+v, %+v, %+v", turns[1], turns[2], turns[3])
	}
	d.mu.Lock()
	aborts, prompts, steers := d.aborts, slices.Clone(d.prompts), len(d.steers)
	d.mu.Unlock()
	if aborts != 0 || steers != 0 || !slices.Equal(prompts, []string{"idle", "wait", "q1", "q2"}) {
		t.Fatalf("aborts=%d steers=%d prompts=%q", aborts, steers, prompts)
	}
}

func TestExplicitlyQueuedMessageSurvivesInFlightAndSubsequentSteers(t *testing.T) {
	t.Run("in-flight steer completes then subsequent steer runs before settle", func(t *testing.T) {
		steerEntered := make(chan struct{})
		releaseSteer := make(chan struct{})
		d := &steerDriver{
			onSteer: func(s *steerSession, p agent.Prompt) error {
				if p.Text == "steer-1" {
					close(steerEntered)
					<-releaseSteer
				}
				s.emit(agent.Event{Type: agent.UserMessage, Text: p.Message()})
				s.emit(agent.Event{Type: agent.TextDone, Segment: "reply-" + p.Text, Text: "steered: " + p.Text})
				return nil
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})

		if err := h.Send(id, agio.Message{Text: "steer-1"}); err != nil {
			t.Fatal(err)
		}
		<-steerEntered

		// Queue a follow-up while steer-1 is in flight.
		if err := h.Send(id, agio.Message{Text: "after-turn", Queue: true}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, h, func(s agio.State) bool {
			q := s.Conversation(id).Queued
			return len(q) == 1 && q[0].Text == "after-turn"
		})

		// Completing steer-1 must not drain or steer after-turn.
		close(releaseSteer)
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 2 && c.Turns[1].Final() != nil && c.Turns[1].Final().Text == "steered: steer-1"
		})
		time.Sleep(30 * time.Millisecond)
		if c := h.State().Conversation(id); len(c.Queued) != 1 || c.Queued[0].Text != "after-turn" {
			t.Fatalf("queued after steer-1 = %+v", c.Queued)
		}

		// A subsequent normal steer still steers immediately without losing after-turn.
		if err := h.Send(id, agio.Message{Text: "steer-2"}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 3 && c.Turns[2].Final() != nil && c.Turns[2].Final().Text == "steered: steer-2"
		})
		if c := h.State().Conversation(id); len(c.Queued) != 1 || c.Queued[0].Text != "after-turn" {
			t.Fatalf("queued after steer-2 = %+v", c.Queued)
		}

		// Settling delivers after-turn as the next prompt.
		d.sessions[0].finishToolAndSettle("")
		s := waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 4 && c.Turns[3].Status == transcript.Completed
		})
		if s.Conversation(id).Turns[3].Prompt != "after-turn" || s.Conversation(id).Turns[3].Final().Text != "prompt: after-turn" {
			t.Fatalf("turn 4 = %+v", s.Conversation(id).Turns[3])
		}
		d.mu.Lock()
		prompts := slices.Clone(d.prompts)
		var steeredTexts []string
		for _, p := range d.steers {
			steeredTexts = append(steeredTexts, p.Text)
		}
		d.mu.Unlock()
		if !slices.Equal(steeredTexts, []string{"steer-1", "steer-2"}) || !slices.Equal(prompts, []string{"wait", "after-turn"}) {
			t.Fatalf("steers=%q prompts=%q", steeredTexts, prompts)
		}
	})

	t.Run("non-queue message arriving behind queued message during in-flight steer still steers", func(t *testing.T) {
		steerEntered := make(chan struct{})
		releaseSteer := make(chan struct{})
		d := &steerDriver{
			onSteer: func(s *steerSession, p agent.Prompt) error {
				if p.Text == "steer-1" {
					close(steerEntered)
					<-releaseSteer
				}
				s.emit(agent.Event{Type: agent.UserMessage, Text: p.Message()})
				s.emit(agent.Event{Type: agent.TextDone, Segment: "reply-" + p.Text, Text: "steered: " + p.Text})
				return nil
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})

		h.Send(id, agio.Message{Text: "steer-1"})
		<-steerEntered
		h.Send(id, agio.Message{Text: "after-turn", Queue: true})
		h.Send(id, agio.Message{Text: "steer-2"})
		close(releaseSteer)

		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 3 && c.Turns[2].Final() != nil && c.Turns[2].Final().Text == "steered: steer-2"
		})
		if c := h.State().Conversation(id); len(c.Queued) != 1 || c.Queued[0].Text != "after-turn" {
			t.Fatalf("queued after concurrent steers = %+v", c.Queued)
		}

		d.sessions[0].finishToolAndSettle("")
		s := waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 4 && c.Turns[3].Status == transcript.Completed
		})
		if s.Conversation(id).Turns[3].Final().Text != "prompt: after-turn" {
			t.Fatalf("turn 4 = %+v", s.Conversation(id).Turns[3])
		}
	})
}

func TestSendInterruptTakesPrecedenceOverQueue(t *testing.T) {
	d := &steerDriver{
		onSteer: func(*steerSession, agent.Prompt) error {
			t.Error("Steer was called for an interrupting message")
			return nil
		},
	}
	h := newSteerHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Send(id, agio.Message{Text: "queued", Queue: true})
	waitFor(t, h, func(s agio.State) bool { return len(s.Conversation(id).Queued) == 1 })

	if err := h.Send(id, agio.Message{Text: "urgent", Interrupt: true, Queue: true}); err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return !c.Running && len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	c := s.Conversation(id)
	if len(c.Queued) != 0 || c.Turns[0].Status != transcript.Cancelled || c.Turns[1].Final().Text != "prompt: urgent" {
		t.Fatalf("after interrupt+queue: queued=%+v turns=%+v, %+v", c.Queued, c.Turns[0], c.Turns[1])
	}
	d.mu.Lock()
	aborts, prompts, steers := d.aborts, slices.Clone(d.prompts), len(d.steers)
	d.mu.Unlock()
	if aborts != 1 || steers != 0 || !slices.Equal(prompts, []string{"wait", "urgent"}) {
		t.Fatalf("aborts=%d steers=%d prompts=%q", aborts, steers, prompts)
	}
}

func TestStopAndCancelQueuedClearExplicitlyQueuedMessages(t *testing.T) {
	t.Run("CancelQueued removes explicitly queued messages", func(t *testing.T) {
		d := &steerDriver{
			onSteer: func(*steerSession, agent.Prompt) error {
				t.Error("Steer was called for an explicitly queued message")
				return nil
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})
		h.Send(id, agio.Message{Text: "q1", Queue: true})
		h.Send(id, agio.Message{Text: "q2", Queue: true})
		h.Send(id, agio.Message{Text: "q3", Queue: true})
		queued := h.State().Conversation(id).Queued
		if len(queued) != 3 {
			t.Fatalf("queued = %+v", queued)
		}
		if err := h.CancelQueued(id, queued[1].ID); err != nil {
			t.Fatal(err)
		}
		queued = h.State().Conversation(id).Queued
		if len(queued) != 2 || queued[0].Text != "q1" || queued[1].Text != "q3" {
			t.Fatalf("after removing one: %+v", queued)
		}
		if err := h.CancelQueued(id, ""); err != nil {
			t.Fatal(err)
		}
		if got := h.State().Conversation(id).Queued; len(got) != 0 {
			t.Fatalf("after clearing all: %+v", got)
		}
		d.sessions[0].finishToolAndSettle("done")
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
		})
		d.mu.Lock()
		prompts, steers := slices.Clone(d.prompts), len(d.steers)
		d.mu.Unlock()
		if steers != 0 || !slices.Equal(prompts, []string{"wait"}) {
			t.Fatalf("steers=%d prompts=%q", steers, prompts)
		}
	})

	t.Run("Stop discards explicitly queued messages", func(t *testing.T) {
		d := &steerDriver{
			onSteer: func(*steerSession, agent.Prompt) error {
				t.Error("Steer was called for an explicitly queued message")
				return nil
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})
		h.Send(id, agio.Message{Text: "q1", Queue: true})
		h.Send(id, agio.Message{Text: "q2", Queue: true})
		if err := h.Stop(id); err != nil {
			t.Fatal(err)
		}
		c := h.State().Conversation(id)
		if c.Running || len(c.Queued) != 0 || c.Turns[0].Status != transcript.Cancelled {
			t.Fatalf("after Stop: running=%v queued=%+v status=%v", c.Running, c.Queued, c.Turns[0].Status)
		}
		time.Sleep(80 * time.Millisecond)
		d.mu.Lock()
		prompts, steers := slices.Clone(d.prompts), len(d.steers)
		d.mu.Unlock()
		if steers != 0 || !slices.Equal(prompts, []string{"wait"}) {
			t.Fatalf("steers=%d prompts=%q", steers, prompts)
		}
	})
}

func TestSteerUnsupportedFallsBackToQueueAndHandlesSettleRace(t *testing.T) {
	t.Run("falls back to queue while active", func(t *testing.T) {
		d := &steerDriver{
			onSteer: func(*steerSession, agent.Prompt) error { return agent.ErrSteerUnsupported },
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})
		h.Send(id, agio.Message{Text: "follow-up"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Queued) == 1 && c.Queued[0].Text == "follow-up"
		})
		// A subsequent non-queue send appends behind the unsupported steer fallback
		// instead of invoking Steer again.
		h.Send(id, agio.Message{Text: "follow-up-2"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Queued) == 2 && c.Queued[1].Text == "follow-up-2"
		})
		d.sessions[0].finishToolAndSettle("first done")
		s := waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 3 && c.Turns[2].Status == transcript.Completed
		})
		if s.Conversation(id).Turns[1].Final().Text != "prompt: follow-up" || s.Conversation(id).Turns[2].Final().Text != "prompt: follow-up-2" {
			t.Fatalf("turns = %+v, %+v", s.Conversation(id).Turns[1], s.Conversation(id).Turns[2])
		}
		d.mu.Lock()
		steers := len(d.steers)
		d.mu.Unlock()
		if steers != 1 {
			t.Fatalf("steers = %d, want 1", steers)
		}
	})

	t.Run("delivers immediately if run settled during Steer", func(t *testing.T) {
		steerEntered := make(chan struct{})
		releaseSteer := make(chan struct{})
		d := &steerDriver{
			onSteer: func(*steerSession, agent.Prompt) error {
				close(steerEntered)
				<-releaseSteer
				return agent.ErrSteerUnsupported
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})
		h.Send(id, agio.Message{Text: "after-race"})
		<-steerEntered
		// Settle the run BEFORE Steer returns ErrSteerUnsupported.
		d.sessions[0].finishToolAndSettle("first done")
		waitFor(t, h, func(s agio.State) bool { return !s.Conversation(id).Running })
		close(releaseSteer)

		s := waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return !c.Running && len(c.Queued) == 0 && len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
		})
		if s.Conversation(id).Turns[1].Final().Text != "prompt: after-race" {
			t.Fatalf("turn 2 = %+v", s.Conversation(id).Turns[1])
		}
	})

	t.Run("discards in-flight Steer fallback after Stop", func(t *testing.T) {
		steerEntered := make(chan struct{})
		releaseSteer := make(chan struct{})
		d := &steerDriver{
			onSteer: func(*steerSession, agent.Prompt) error {
				close(steerEntered)
				<-releaseSteer
				return agent.ErrSteerUnsupported
			},
		}
		h := newSteerHost(t, d)
		id, _ := h.Create(agio.Create{Dir: t.TempDir()})
		h.Send(id, agio.Message{Text: "wait"})
		waitFor(t, h, func(s agio.State) bool {
			c := s.Conversation(id)
			return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
		})
		h.Send(id, agio.Message{Text: "must-drop"})
		<-steerEntered
		if err := h.Stop(id); err != nil {
			t.Fatal(err)
		}
		close(releaseSteer)
		time.Sleep(80 * time.Millisecond)
		c := h.State().Conversation(id)
		if c.Running || len(c.Queued) != 0 || len(c.Turns) != 1 {
			t.Fatalf("after Stop during Steer: running=%v queued=%+v turns=%d", c.Running, c.Queued, len(c.Turns))
		}
	})
}

func TestStopCancelsTheRun(t *testing.T) {
	h := newHost(t, &fakeagent.Driver{})
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Stop(id)
	s := h.State()
	c := s.Conversation(id)
	if c.Running || c.Turns[0].Status != transcript.Cancelled {
		t.Fatalf("after Stop: running=%v status=%v", c.Running, c.Turns[0].Status)
	}
}

func TestStopEndsTheRunBeforeTheAgentSettles(t *testing.T) {
	hold := make(chan struct{})
	h := newHost(t, &fakeagent.Driver{HoldAbort: hold})
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Stop(id)
	c := h.State().Conversation(id)
	if c.Running || c.Turns[0].Status != transcript.Cancelled {
		t.Fatalf("after Stop, before Abort: running=%v status=%v", c.Running, c.Turns[0].Status)
	}
	close(hold)
	waitFor(t, h, func(s agio.State) bool { return !s.Conversation(id).Running })
}

func TestSendAfterStopWaitsForAbort(t *testing.T) {
	hold := make(chan struct{})
	h := newHost(t, &fakeagent.Driver{HoldAbort: hold})
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	h.Send(id, agio.Message{Text: "wait"})
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 1 && len(c.Turns[0].Segments) == 1
	})
	h.Stop(id)
	h.Send(id, agio.Message{Text: "next"})
	close(hold)
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	turns := s.Conversation(id).Turns
	if turns[0].Status != transcript.Cancelled || turns[1].Final().Text != "echo: next" {
		t.Fatalf("turns = %+v, %+v", turns[0], turns[1])
	}
}

func TestChooseConfiguresTheAgent(t *testing.T) {
	d := &fakeagent.Driver{}
	h := newHost(t, d)
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	haiku := "claude:haiku"
	if err := h.Choose(id, agio.Choice{Model: &haiku}); err != nil {
		t.Fatal(err)
	}
	if c := h.State().Conversation(id); c.Model != haiku || c.Effort != "" {
		t.Fatalf("after choosing = %+v", c)
	}
	h.Send(id, agio.Message{Text: "hi"})
	waitFor(t, h, func(s agio.State) bool { return s.Conversation(id).Cursor != "" })
	opus, low := "claude:opus", "low"
	h.Choose(id, agio.Choice{Model: &opus})
	h.Choose(id, agio.Choice{Effort: &low})
	want := agent.Settings{Model: "opus", Effort: "low"}
	waitFor(t, h, func(agio.State) bool { c := d.Configured(); return len(c) > 0 && c[len(c)-1] == want })
	other := "codex:gpt"
	if err := h.Choose(id, agio.Choice{Model: &other}); err == nil {
		t.Fatal("chose a model of another tool")
	}
	configured := len(d.Configured())
	for _, title := range []string{" Fix login ", " "} {
		if err := h.Choose(id, agio.Choice{Title: &title}); err != nil {
			t.Fatal(err)
		}
	}
	if c := h.State().Conversation(id); c.Title != "Fix login" || len(d.Configured()) != configured {
		t.Fatalf("after renaming, the title is %q and the agent was configured %d times more", c.Title, len(d.Configured())-configured)
	}
}

func TestResumeReadsHistory(t *testing.T) {
	d := &fakeagent.Driver{Saved: []agent.Event{
		{Type: agent.UserMessage, Text: "before"},
		{Type: agent.TextDone, Segment: "a", Text: "earlier reply"},
		{Type: agent.Usage, Tokens: 7},
	}}
	h := newHost(t, d)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Cursor: "saved", Model: "claude:opus", Created: created})
	if err != nil {
		t.Fatal(err)
	}
	s := waitFor(t, h, func(s agio.State) bool { c := s.Conversation(id); return !c.Loading && len(c.Turns) == 1 })
	c := s.Conversation(id)
	if !c.Created.Equal(created) || !c.Updated.Equal(created) {
		t.Fatalf("times = %v, %v, want %v", c.Created, c.Updated, created)
	}
	if c.Turns[0].Prompt != "before" || !strings.Contains(c.Turns[0].Final().Text, "earlier") || c.ContextTokens != 7 {
		t.Fatalf("history = %+v", c)
	}
}

func TestEnableTurnsAToolOffAndOn(t *testing.T) {
	d := &fakeagent.Driver{}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: d}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	s := h.State()
	if s.Discovering || len(s.Tools) != 1 || !s.Tools[0].Disabled || s.Ready() {
		t.Fatalf("a tool off from the start = %+v", s)
	}
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	if err := h.Send(id, agio.Message{Text: "hello"}); err == nil {
		t.Fatal("sent with every tool off")
	}
	if err := h.Enable(agent.Claude, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool { return s.Ready() && s.Conversation(id).Model == "claude:opus" })
	if err := h.Send(id, agio.Message{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool { return !s.Conversation(id).Running })
	if err := h.Enable(agent.Claude, false); err != nil {
		t.Fatal(err)
	}
	s = h.State()
	if s.Ready() || !s.Tools[0].Disabled || s.Tools[0].Catalog.Models == nil {
		t.Fatalf("a tool turned off = %+v", s.Tools)
	}
	// Its conversation keeps its model but cannot start another agent.
	if c := s.Conversation(id); c.Model != "claude:opus" {
		t.Fatalf("conversation = %+v", c)
	}
	if err := h.Enable("nope", true); err == nil {
		t.Fatal("enabled an unknown tool")
	}
}

func TestModelsTurnedOffAreNotOffered(t *testing.T) {
	h := newHost(t, &fakeagent.Driver{})
	id, _ := h.Create(agio.Create{Dir: t.TempDir()})
	if err := h.EnableModels([]string{"claude:opus"}, false); err != nil {
		t.Fatal(err)
	}
	s := h.State()
	if c := s.Conversation(id); c.Model == "claude:opus" || c.Model == "" {
		t.Fatalf("a new conversation kept a model turned off: %+v", c)
	}
	for _, m := range s.Models() {
		if m.Key() == "claude:opus" {
			t.Fatal("offered a model turned off")
		}
	}
	if got := s.Tools[0].DisabledModels; len(got) != 1 || got[0] != "opus" {
		t.Fatalf("disabled models = %v", got)
	}
	opus := "claude:opus"
	if err := h.Choose(id, agio.Choice{Model: &opus}); err == nil {
		t.Fatal("chose a model turned off")
	}
	h.EnableModels([]string{"claude:opus"}, true)
	if c := h.State().Conversation(id); c.Model != "claude:opus" {
		t.Fatalf("the default did not come back: %+v", c)
	}
}

func TestQuotasAreReadAndRefreshed(t *testing.T) {
	var mu sync.Mutex
	reads := map[quota.Provider]int{}
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		mu.Lock()
		defer mu.Unlock()
		reads[p]++
		if p != quota.Claude {
			return quota.Usage{}, quota.ErrNoCredentials
		}
		return quota.Usage{Plan: "Max", Windows: []quota.Window{{Minutes: 300, Percent: float64(10 * reads[p])}}}, nil
	}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}},
		Home: t.TempDir(), ReadQuota: read, Quotas: []quota.Provider{quota.Claude}})
	t.Cleanup(func() { h.Close() })
	s := waitFor(t, h, func(s agio.State) bool {
		return len(s.Quotas) == 1 && !s.Quotas[0].Checking && s.Quotas[0].Usage != nil
	})
	q := s.Quotas[0]
	if q.Provider != quota.Claude || q.Usage.Windows[0].Percent != 10 || !q.Next.After(q.Checked) {
		t.Fatalf("quota = %+v", q)
	}
	if s.Quota("claude:opus") == nil {
		t.Fatal("the model's account has no quota")
	}
	h.RefreshQuota(quota.Claude)
	waitFor(t, h, func(s agio.State) bool {
		return len(s.Quotas) == 1 && s.Quotas[0].Usage != nil && s.Quotas[0].Usage.Windows[0].Percent == 20
	})
}

// TestQuotasAreReadWithNoToolToLookFor reads accounts, such as a wallet
// of a model service, while every agent is turned off.
func TestQuotasAreReadWithNoToolToLookFor(t *testing.T) {
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		if p != quota.EveryAPI {
			return quota.Usage{}, quota.ErrNoCredentials
		}
		return quota.Usage{Balances: []quota.Balance{{Currency: "USD", Amount: "1.00"}}}, nil
	}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir(),
		ReadQuota: read, Quotas: []quota.Provider{quota.EveryAPI}})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool {
		return len(s.Quotas) == 1 && s.Quotas[0].Provider == quota.EveryAPI && s.Quotas[0].Usage != nil
	})
}

func TestQuotasAreOptInAndEmitEveryEnabledState(t *testing.T) {
	var mu sync.Mutex
	polled := map[quota.Provider]int{}
	release := make(chan struct{})
	const customA quota.Provider = "service:alpha"
	const customB quota.Provider = "service:beta"
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		mu.Lock()
		polled[p]++
		mu.Unlock()
		<-release
		switch p {
		case quota.Claude:
			return quota.Usage{Plan: "Max", Windows: []quota.Window{{Minutes: 300, Percent: 20}}}, nil
		case quota.Codex:
			return quota.Usage{}, quota.ErrNoCredentials
		case quota.Grok:
			return quota.Usage{}, quota.ErrExpired
		case customA:
			return quota.Usage{}, &quota.StatusError{Status: 401, Message: "bad key"}
		case customB:
			return quota.Usage{Balances: []quota.Balance{{Currency: "USD", Amount: "5.00"}}}, nil
		}
		return quota.Usage{}, quota.ErrNoCredentials
	}
	// Empty Quotas polls nothing and emits nothing.
	h := New(Options{Env: []string{}, Tools: []agent.Tool{}, Home: t.TempDir(), ReadQuota: read})
	t.Cleanup(func() { h.Close() })
	h.RefreshQuota(quota.Claude)
	time.Sleep(50 * time.Millisecond)
	if qs := h.State().Quotas; len(qs) != 0 {
		t.Fatalf("unconfigured quotas = %+v, want empty", qs)
	}
	mu.Lock()
	if len(polled) != 0 {
		t.Fatalf("unconfigured host polled %v", polled)
	}
	mu.Unlock()

	// SetQuotas deduplicates, orders known providers canonically, keeps unknown
	// providers after, and immediately emits loading entries before reads finish.
	h.SetQuotas([]quota.Provider{customB, quota.Grok, customA, quota.Claude, quota.Codex, quota.Claude, customA, ""})
	s := waitFor(t, h, func(s agio.State) bool { return len(s.Quotas) == 5 })
	wantOrder := []quota.Provider{quota.Claude, quota.Codex, quota.Grok, customB, customA}
	for i, want := range wantOrder {
		if s.Quotas[i].Provider != want {
			t.Fatalf("quota %d = %q, want %q (all=%+v)", i, s.Quotas[i].Provider, want, s.Quotas)
		}
		if !s.Quotas[i].Checking {
			t.Fatalf("quota %q should report Checking=true while loading: %+v", want, s.Quotas[i])
		}
	}

	// Once reads finish, all enabled entries remain emitted with their statuses.
	close(release)
	s = waitFor(t, h, func(s agio.State) bool {
		if len(s.Quotas) != 5 {
			return false
		}
		for _, q := range s.Quotas {
			if q.Checking {
				return false
			}
		}
		return true
	})
	if s.Quotas[0].Usage == nil || s.Quotas[0].Usage.Plan != "Max" {
		t.Fatalf("claude = %+v", s.Quotas[0])
	}
	if !s.Quotas[1].NoCredentials || s.Quotas[1].Usage != nil || s.Quotas[1].Err == "" {
		t.Fatalf("codex (ErrNoCredentials) = %+v", s.Quotas[1])
	}
	if !s.Quotas[2].Expired || s.Quotas[2].Err == "" {
		t.Fatalf("grok (ErrExpired) = %+v", s.Quotas[2])
	}
	if s.Quotas[3].Usage == nil || len(s.Quotas[3].Usage.Balances) != 1 || s.Quotas[3].Usage.Balances[0].Amount != "5.00" {
		t.Fatalf("customB = %+v", s.Quotas[3])
	}
	if s.Quotas[4].Status != 401 || s.Quotas[4].Message != "bad key" {
		t.Fatalf("customA (401) = %+v", s.Quotas[4])
	}

	// Disabling accounts drops them immediately from State.Quotas and h.quotas.
	h.SetQuotas([]quota.Provider{quota.Claude})
	s = h.State()
	if len(s.Quotas) != 1 || s.Quotas[0].Provider != quota.Claude {
		t.Fatalf("after shrinking quotas = %+v", s.Quotas)
	}
	h.mu.Lock()
	quotaCount := len(h.quotas)
	h.mu.Unlock()
	if quotaCount != 1 {
		t.Fatalf("h.quotas retained disabled accounts: %d", quotaCount)
	}
	// Clearing all quotas hides everything again.
	h.SetQuotas(nil)
	if qs := h.State().Quotas; len(qs) != 0 {
		t.Fatalf("after clearing quotas = %+v, want empty", qs)
	}
}

// slowDriver is found only once found is closed.
type slowDriver struct {
	*fakeagent.Driver
	found chan struct{}
}

func (d slowDriver) Catalog(ctx context.Context, home string) (agent.Catalog, error) {
	<-d.found
	return d.Driver.Catalog(ctx, home)
}

func TestConversationsSentToWhileTheToolIsLookedForStartOnceFound(t *testing.T) {
	d := slowDriver{Driver: &fakeagent.Driver{}, found: make(chan struct{})}
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	// A conversation resumed at launch, before its tool is found.
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: agent.Key(agent.Claude, "opus"), Cursor: "saved"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "go on"}); err != nil {
		t.Fatal(err)
	}
	if c := h.State().Conversation(id); c == nil || strings.Contains(c.Err+lastErr(c), "not available") {
		t.Fatalf("failed before the tool was found: %+v", c)
	}
	close(d.found)
	waitFor(t, h, func(agio.State) bool { return len(d.Started()) == 1 })
	if c := h.State().Conversation(id); strings.Contains(lastErr(c), "not available") {
		t.Fatalf("conversation failed: %s", lastErr(c))
	}
}

func lastErr(c *agio.Conversation) string {
	if c == nil || len(c.Turns) == 0 {
		return ""
	}
	return c.Turns[len(c.Turns)-1].Err
}

func TestConversationsOfARetiredToolSayItIsNoLongerSupported(t *testing.T) {
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "cursor:auto", Cursor: "saved"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "go on"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		return strings.Contains(lastErr(s.Conversation(id)), "Cursor is no longer supported")
	})
}

func TestLastUsedModelIsRememberedAcrossProjects(t *testing.T) {
	h := newHost(t, &fakeagent.Driver{})
	first, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	haiku := "claude:haiku"
	if err := h.Choose(first, agio.Choice{Model: &haiku}); err != nil {
		t.Fatal(err)
	}
	if got := h.State().LastModel; got != haiku {
		t.Fatalf("LastModel = %q, want %q", got, haiku)
	}
	// A new conversation in another directory starts on the last model.
	second, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.State().Conversation(second).Model; got != haiku {
		t.Fatalf("new conversation model = %q, want %q", got, haiku)
	}
	// Turning the remembered model off falls back without losing the choice.
	if err := h.EnableModels([]string{haiku}, false); err != nil {
		t.Fatal(err)
	}
	if s := h.State(); s.LastModel != haiku || s.Conversation(second).Model != "claude:opus" {
		t.Fatalf("with remembered model off: last=%q model=%q", s.LastModel, s.Conversation(second).Model)
	}
	if err := h.EnableModels([]string{haiku}, true); err != nil {
		t.Fatal(err)
	}
	if got := h.State().Conversation(second).Model; got != haiku {
		t.Fatalf("remembered model did not return: %q", got)
	}
	// Sending in an existing conversation updates the last used model.
	resumed, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "saved"})
	if err != nil {
		t.Fatal(err)
	}
	// Resuming alone does not change it.
	if got := h.State().LastModel; got != haiku {
		t.Fatalf("resuming changed LastModel to %q", got)
	}
	if err := h.Send(resumed, agio.Message{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	if s := h.State(); s.LastModel != "claude:opus" || s.Conversation(second).Model != "claude:opus" {
		t.Fatalf("after send: last=%q draft=%q", s.LastModel, s.Conversation(second).Model)
	}
}

func TestRememberedModelAppliesOnceItsToolIsFound(t *testing.T) {
	slow := slowDriver{Driver: &fakeagent.Driver{As: agent.Codex}, found: make(chan struct{})}
	h := New(Options{
		Env:       []string{},
		Tools:     []agent.Tool{agent.Claude, agent.Codex},
		Drivers:   map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}, agent.Codex: slow},
		LastModel: "codex:haiku",
		Home:      t.TempDir(),
	})
	t.Cleanup(func() { h.Close() })
	id, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// While Codex is still discovering, Claude serves as a fallback without
	// overwriting LastModel.
	s := waitFor(t, h, func(s agio.State) bool { return s.Conversation(id).Model == "claude:opus" })
	if s.LastModel != "codex:haiku" {
		t.Fatalf("LastModel = %q while discovering", s.LastModel)
	}
	close(slow.found)
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Conversation(id).Model == "codex:haiku" })
}

func TestNoBuiltinSkillsWiresDiscoveredDriversAndLeavesSuppliedAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=" + bin}

	// Discovered drivers receive h.opts.NoBuiltinSkills (false by default, true when enabled).
	for _, want := range []bool{false, true} {
		h := &Host{opts: Options{Home: t.TempDir(), NoBuiltinSkills: want}}
		cInfo := h.discoverTool(agent.Claude, env)
		cd, ok := cInfo.driver.(*claude.Driver)
		if !ok || cd.NoBuiltinSkills != want {
			t.Fatalf("claude NoBuiltinSkills (want %v): driver=%#v err=%v", want, cInfo.driver, cInfo.err)
		}
		xInfo := h.discoverTool(agent.Codex, env)
		xd, ok := xInfo.driver.(*codex.Driver)
		if !ok || xd.NoBuiltinSkills != want {
			t.Fatalf("codex NoBuiltinSkills (want %v): driver=%#v err=%v", want, xInfo.driver, xInfo.err)
		}
	}

	// Drivers supplied in Options.Drivers are left untouched.
	suppliedClaude := &claude.Driver{Path: filepath.Join(bin, "claude"), NoBuiltinSkills: false}
	suppliedCodex := &codex.Driver{Path: filepath.Join(bin, "codex"), NoBuiltinSkills: false}
	h := &Host{opts: Options{
		Home:            t.TempDir(),
		NoBuiltinSkills: true,
		Drivers: map[agent.Tool]agent.Driver{
			agent.Claude: suppliedClaude,
			agent.Codex:  suppliedCodex,
		},
	}}
	_ = h.discoverTool(agent.Claude, env)
	_ = h.discoverTool(agent.Codex, env)
	if suppliedClaude.NoBuiltinSkills || suppliedCodex.NoBuiltinSkills {
		t.Fatalf("supplied drivers were mutated: claude=%v codex=%v", suppliedClaude.NoBuiltinSkills, suppliedCodex.NoBuiltinSkills)
	}
}

func TestNoAttributionWiresDiscoveredClaudeAndLeavesSuppliedAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin}
	for _, want := range []bool{false, true} {
		h := &Host{opts: Options{Home: t.TempDir(), NoAttribution: want}}
		info := h.discoverTool(agent.Claude, env)
		d, ok := info.driver.(*claude.Driver)
		if !ok || d.NoAttribution != want {
			t.Fatalf("claude NoAttribution (want %v): driver=%#v err=%v", want, info.driver, info.err)
		}
	}

	supplied := &claude.Driver{Path: filepath.Join(bin, "claude")}
	h := &Host{opts: Options{
		Home:          t.TempDir(),
		NoAttribution: true,
		Drivers:       map[agent.Tool]agent.Driver{agent.Claude: supplied},
	}}
	h.discoverTool(agent.Claude, env)
	if supplied.NoAttribution {
		t.Fatal("supplied driver was mutated")
	}
}

type closableDriver struct {
	*fakeagent.Driver
	mu     sync.Mutex
	pooled bool
	closed int
}

func (d *closableDriver) SetPoolHistory(on bool) {
	d.mu.Lock()
	d.pooled = on
	d.mu.Unlock()
}

func (d *closableDriver) Close() error {
	d.mu.Lock()
	d.closed++
	d.mu.Unlock()
	return nil
}

func (d *closableDriver) closeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func TestHostPoolsHistoryOnDiscoveredDriversAndClosesReplacedOrStoppedDrivers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	bin := t.TempDir()
	for _, name := range []string{"agy", "codebuddy"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=" + bin}

	probe := &Host{opts: Options{Home: t.TempDir()}}
	for _, tool := range []agent.Tool{agent.Antigravity, agent.CodeBuddy} {
		info := probe.discoverTool(tool, env)
		ad, ok := info.driver.(*acp.Driver)
		if !ok || !ad.PoolHistory {
			t.Fatalf("%s discovered driver = %#v, want *acp.Driver with PoolHistory=true", tool, info.driver)
		}
		_ = ad.Close()
	}

	// Supplied drivers keep their caller-configured PoolHistory and are not
	// closed when rediscovery keeps the same driver instance, only on Close
	// or replacement.
	d1 := &closableDriver{Driver: &fakeagent.Driver{}}
	drivers := map[agent.Tool]agent.Driver{agent.Claude: d1}
	h := New(Options{
		Env:     []string{},
		Tools:   []agent.Tool{agent.Claude},
		Drivers: drivers,
		Home:    t.TempDir(),
	})
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	if d1.pooled {
		t.Fatal("SetPoolHistory was forced onto a supplied driver")
	}

	// Rediscovering the same supplied driver instance must not close it.
	h.Discover()
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	if got := d1.closeCount(); got != 0 {
		t.Fatalf("unchanged driver closed on Discover: %d", got)
	}

	// Replacing the driver on Discover closes the previous driver.
	d2 := &closableDriver{Driver: &fakeagent.Driver{}}
	drivers[agent.Claude] = d2
	h.Discover()
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	deadline := time.Now().Add(2 * time.Second)
	for d1.closeCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := d1.closeCount(); got != 1 {
		t.Fatalf("replaced driver closeCount = %d, want 1", got)
	}
	if got := d2.closeCount(); got != 0 {
		t.Fatalf("active driver closeCount = %d, want 0", got)
	}

	// Clearing the driver (tool no longer available) closes the previous driver.
	delete(drivers, agent.Claude)
	h.Discover()
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && !s.Ready() })
	deadline = time.Now().Add(2 * time.Second)
	for d2.closeCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := d2.closeCount(); got != 1 {
		t.Fatalf("cleared driver closeCount = %d, want 1", got)
	}

	// Restoring an active driver and closing Host closes it synchronously.
	d3 := &closableDriver{Driver: &fakeagent.Driver{}}
	drivers[agent.Claude] = d3
	h.Discover()
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if got := d3.closeCount(); got != 1 {
		t.Fatalf("Host.Close driver closeCount = %d, want 1", got)
	}
}

func TestApplyEventStampsTimeOnStreamDeltaWithoutAddingSegments(t *testing.T) {
	now := time.Unix(42, 0)
	h := &Host{opts: Options{Now: func() time.Time { return now }}}
	turn := transcript.New("t1", "run tool", nil, time.Unix(40, 0))
	c := &conversation{id: "c1", current: turn, running: true}
	h.applyEvent(c, nil, agent.Event{Type: agent.StreamDelta, Text: `{"path":"main.go"}`})
	if len(turn.Segments) != 0 {
		t.Fatalf("StreamDelta created segments: %+v", turn.Segments)
	}
	if !turn.Stream.Since.Equal(now) || turn.Stream.Tokens() != 4 {
		t.Fatalf("StreamDelta stream = %+v, want Since=%v Tokens=4", turn.Stream, now)
	}
}

func TestStateAndConversationTurnsSnapshotIsolation(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	h := New(Options{
		Env:     []string{},
		Tools:   []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}},
		Home:    t.TempDir(),
		Now:     func() time.Time { return now },
	})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

	id, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
	})

	snap1 := h.State().Conversation(id)
	snap1Again := h.State().Conversation(id)
	if len(snap1.Turns) != 1 || len(snap1Again.Turns) != 1 || snap1.Turns[0].Final().Text != "echo: first" {
		t.Fatalf("initial snapshots = %+v %+v", snap1, snap1Again)
	}

	// Simulate an active second turn streaming deltas and verify snap1 stays isolated
	// while settled turn 0 pointer is reused across incremental snapshots.
	h.mu.Lock()
	c := h.find(id)
	t2 := transcript.New("t2", "second", nil, now.Add(time.Second))
	c.appendTurn(t2)
	c.current = t2
	c.running = true
	h.applyEvent(c, nil, agent.Event{Type: agent.TextDelta, Segment: "s0", Text: "hello ", Time: now.Add(2 * time.Second)})
	h.mu.Unlock()

	_, revA, turnsA, changedA, okA := h.ConversationTurns(id, 0)
	if !okA || !changedA || len(turnsA) != 2 || turnsA[1].Segments[0].Text != "hello " {
		t.Fatalf("turnsA = (rev=%d, len=%d, changed=%v, ok=%v)", revA, len(turnsA), changedA, okA)
	}

	h.mu.Lock()
	h.applyEvent(c, nil, agent.Event{Type: agent.TextDelta, Segment: "s0", Text: "world", Time: now.Add(3 * time.Second)})
	h.mu.Unlock()

	_, revB, turnsB, changedB, okB := h.ConversationTurns(id, revA)
	if !okB || !changedB || revB <= revA || len(turnsB) != 2 {
		t.Fatalf("turnsB = (rev=%d, len=%d, changed=%v, ok=%v)", revB, len(turnsB), changedB, okB)
	}
	if turnsA[1].Segments[0].Text != "hello " {
		t.Fatalf("turnsA mutated after subsequent delta: %q", turnsA[1].Segments[0].Text)
	}
	if turnsB[1].Segments[0].Text != "hello world" {
		t.Fatalf("turnsB text = %q, want %q", turnsB[1].Segments[0].Text, "hello world")
	}
	if turnsA[0] != turnsB[0] {
		t.Fatal("settled turn 0 snapshot was not reused across streaming ticks")
	}
	if len(snap1.Turns) != 1 {
		t.Fatalf("snap1 mutated: len=%d", len(snap1.Turns))
	}
}
