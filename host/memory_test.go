package host

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// countingHistoryDriver wraps fakeagent.Driver to observe History calls,
// concurrency and optional blocking during Catalog or History.
type countingHistoryDriver struct {
	*fakeagent.Driver
	catalogHold <-chan struct{}
	historyHold <-chan struct{}

	historyCalls atomic.Int32
	inFlight     atomic.Int32
	maxInFlight  atomic.Int32
	onHistory    func(cursor string)
}

func (d *countingHistoryDriver) Catalog(ctx context.Context, dir string) (agent.Catalog, error) {
	if d.catalogHold != nil {
		<-d.catalogHold
	}
	return d.Driver.Catalog(ctx, dir)
}

func (d *countingHistoryDriver) History(cursor, dir string) ([]agent.Event, error) {
	d.historyCalls.Add(1)
	cur := d.inFlight.Add(1)
	for {
		prev := d.maxInFlight.Load()
		if cur <= prev || d.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer d.inFlight.Add(-1)
	if d.onHistory != nil {
		d.onHistory(cursor)
	}
	if d.historyHold != nil {
		<-d.historyHold
	}
	return d.Driver.History(cursor, dir)
}

func TestLazyHistoryDefersLoadUntilRequestedOrHandoff(t *testing.T) {
	saved := []agent.Event{
		{Type: agent.UserMessage, Text: "saved prompt"},
		{Type: agent.TextDone, Segment: "s1", Text: "saved reply"},
		{Type: agent.Usage, Tokens: 123},
	}
	claude := &countingHistoryDriver{Driver: &fakeagent.Driver{Saved: saved}}
	codex := &countingHistoryDriver{Driver: &fakeagent.Driver{As: agent.Codex}}
	h := New(Options{
		Env:         []string{},
		Tools:       []agent.Tool{agent.Claude, agent.Codex},
		Drivers:     map[agent.Tool]agent.Driver{agent.Claude: claude, agent.Codex: codex},
		Home:        t.TempDir(),
		LazyHistory: true,
	})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && len(s.Models()) == 4 })

	// Resumed conversation with cursor does not load history automatically.
	id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := claude.historyCalls.Load(); got != 0 {
		t.Fatalf("History called %d times on lazy Create, want 0", got)
	}
	c := h.StateSummary().Conversation(id)
	if !c.Bound || c.HistoryLoaded || c.Loading || c.TurnCount != 0 || c.LastTurn != nil {
		t.Fatalf("lazy created conversation = %+v", c)
	}

	// Explicit LoadHistory loads saved turns and updates metadata.
	h.LoadHistory(id)
	waitFor(t, h, func(s agio.State) bool {
		conv := s.Conversation(id)
		return conv != nil && conv.HistoryLoaded && !conv.Loading && len(conv.Turns) == 1
	})
	// Idempotent second call does not re-read history.
	h.LoadHistory(id)
	time.Sleep(40 * time.Millisecond)
	if got := claude.historyCalls.Load(); got != 1 {
		t.Fatalf("History calls = %d, want 1", got)
	}
	summary := h.StateSummary().Conversation(id)
	if !summary.HistoryLoaded || summary.TurnCount != 1 || summary.LastTurn == nil ||
		summary.LastTurn.Status != transcript.Completed || summary.ContextTokens != 123 {
		t.Fatalf("summary after load = %+v", summary)
	}

	// UnloadHistory frees turns when idle while preserving metadata.
	h.UnloadHistory(id)
	afterUnload := h.State().Conversation(id)
	if afterUnload.HistoryLoaded || len(afterUnload.Turns) != 0 {
		t.Fatalf("after UnloadHistory: loaded=%v turns=%d", afterUnload.HistoryLoaded, len(afterUnload.Turns))
	}
	if afterUnload.TurnCount != 1 || afterUnload.LastTurn == nil || afterUnload.LastTurn.ID != summary.LastTurn.ID ||
		afterUnload.LastTurn.Status != transcript.Completed || afterUnload.ContextTokens != 123 {
		t.Fatalf("metadata lost on UnloadHistory: %+v", afterUnload)
	}

	// Handoff (Earlier without Cursor) automatically loads history on Send.
	handoffID, err := h.Create(agio.Create{
		Dir:     t.TempDir(),
		Model:   "codex:opus",
		Earlier: []agio.Session{{Tool: agent.Claude, Cursor: "c1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := claude.historyCalls.Load(); got != 1 {
		t.Fatalf("handoff loaded before Send: calls=%d", got)
	}
	if err := h.Send(handoffID, agio.Message{Text: "continue"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		conv := s.Conversation(handoffID)
		return conv != nil && !conv.Running && conv.HistoryLoaded && len(conv.Turns) == 2
	})
	prompts := codex.Prompted()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "saved reply") || !strings.HasSuffix(prompts[0], "continue") {
		t.Fatalf("handoff prompt = %q", prompts)
	}
}

func TestUnloadHistoryIgnoredWhileActiveOrUnsaved(t *testing.T) {
	hold := make(chan struct{})
	d := &fakeagent.Driver{HoldWait: hold}
	h := newHost(t, d)

	// Unsaved conversation (no cursor yet) is never unloaded.
	unsavedID, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	h.UnloadHistory(unsavedID)
	if !h.StateSummary().Conversation(unsavedID).HistoryLoaded {
		t.Fatal("unsaved conversation was unloaded")
	}

	// Running conversation with a cursor and queued message cannot be unloaded.
	id, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id, agio.Message{Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && c.Running && c.Cursor != "" && len(c.Turns) == 1
	})
	if err := h.Send(id, agio.Message{Text: "queued"}); err != nil {
		t.Fatal(err)
	}
	h.UnloadHistory(id)
	c := h.State().Conversation(id)
	if !c.HistoryLoaded || len(c.Turns) != 1 {
		t.Fatalf("active conversation was unloaded: %+v", c)
	}

	// Once settled and idle, UnloadHistory frees the turns.
	close(hold)
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && !c.Running && len(c.Queued) == 0 && len(c.Turns) == 2 && c.Turns[1].Status == transcript.Completed
	})
	h.UnloadHistory(id)
	c = h.State().Conversation(id)
	if c.HistoryLoaded || len(c.Turns) != 0 || c.TurnCount != 2 || c.LastTurn == nil || c.LastTurn.Status != transcript.Completed {
		t.Fatalf("after idle UnloadHistory: %+v", c)
	}
}

func TestLazyHistoryPrependsSavedTurnsBeforeLiveTurns(t *testing.T) {
	saved := []agent.Event{
		{Type: agent.UserMessage, Text: "old-1"},
		{Type: agent.TextDone, Segment: "a", Text: "old-reply-1"},
		{Type: agent.UserMessage, Text: "old-2"},
		{Type: agent.TextDone, Segment: "b", Text: "old-reply-2"},
	}
	d := &countingHistoryDriver{Driver: &fakeagent.Driver{Saved: saved}}
	h := New(Options{
		Env:         []string{},
		Tools:       []agent.Tool{agent.Claude},
		Drivers:     map[agent.Tool]agent.Driver{agent.Claude: d},
		Home:        t.TempDir(),
		LazyHistory: true,
	})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

	id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	// Run a live turn while saved history is still unloaded.
	if err := h.Send(id, agio.Message{Text: "live-3"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
	})
	if d.historyCalls.Load() != 0 {
		t.Fatalf("History called unexpectedly during live turn: %d", d.historyCalls.Load())
	}

	// Now load history: saved turns must precede the live turn without losing or duplicating it.
	h.LoadHistory(id)
	s := waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && c.HistoryLoaded && !c.Loading
	})
	c := s.Conversation(id)
	if len(c.Turns) != 3 || c.TurnCount != 3 {
		t.Fatalf("turns = %d, turnCount = %d", len(c.Turns), c.TurnCount)
	}
	got := []string{c.Turns[0].Prompt, c.Turns[1].Prompt, c.Turns[2].Prompt}
	if !slices.Equal(got, []string{"old-1", "old-2", "live-3"}) {
		t.Fatalf("turn order = %q", got)
	}
	if c.LastTurn == nil || c.LastTurn.ID != c.Turns[2].ID {
		t.Fatalf("lastTurn = %+v, want ID %q", c.LastTurn, c.Turns[2].ID)
	}

	// Calling LoadHistory again must not duplicate history.
	h.LoadHistory(id)
	time.Sleep(40 * time.Millisecond)
	if c := h.State().Conversation(id); len(c.Turns) != 3 || d.historyCalls.Load() != 1 {
		t.Fatalf("duplicate load: turns=%d calls=%d", len(c.Turns), d.historyCalls.Load())
	}
}

func TestLoadHistoryBeforeDiscoveryTriggersWhenDiscovered(t *testing.T) {
	catalogHold := make(chan struct{})
	d := &countingHistoryDriver{
		Driver: &fakeagent.Driver{Saved: []agent.Event{
			{Type: agent.UserMessage, Text: "before"},
			{Type: agent.TextDone, Segment: "a", Text: "after"},
		}},
		catalogHold: catalogHold,
	}
	h := New(Options{
		Env:         []string{},
		Tools:       []agent.Tool{agent.Claude},
		Drivers:     map[agent.Tool]agent.Driver{agent.Claude: d},
		Home:        t.TempDir(),
		LazyHistory: true,
	})
	t.Cleanup(func() { h.Close() })

	wantedID, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "want"})
	if err != nil {
		t.Fatal(err)
	}
	unwantedID, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "skip"})
	if err != nil {
		t.Fatal(err)
	}
	// Request history for only one conversation before discovery finishes.
	h.LoadHistory(wantedID)

	close(catalogHold)
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(wantedID)
		return !s.Discovering && c != nil && c.HistoryLoaded && len(c.Turns) == 1
	})
	time.Sleep(50 * time.Millisecond)
	if c := h.StateSummary().Conversation(unwantedID); c.HistoryLoaded || c.Loading {
		t.Fatalf("unrequested conversation loaded during discovery: %+v", c)
	}
	if d.historyCalls.Load() != 1 {
		t.Fatalf("history calls = %d, want 1", d.historyCalls.Load())
	}
}

func TestHistoryConcurrencyCapsParallelLoads(t *testing.T) {
	const limit = 2
	const total = 8
	var (
		mu      sync.Mutex
		entered = make(chan struct{}, total)
		release = make(chan struct{})
	)
	d := &countingHistoryDriver{
		Driver: &fakeagent.Driver{Saved: []agent.Event{
			{Type: agent.UserMessage, Text: "hi"},
			{Type: agent.TextDone, Segment: "s", Text: "ok"},
		}},
		historyHold: release,
		onHistory: func(string) {
			mu.Lock()
			entered <- struct{}{}
			mu.Unlock()
		},
	}
	h := New(Options{
		Env:                []string{},
		Tools:              []agent.Tool{agent.Claude},
		Drivers:            map[agent.Tool]agent.Driver{agent.Claude: d},
		Home:               t.TempDir(),
		HistoryConcurrency: limit,
	})
	t.Cleanup(func() { h.Close() })
	waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

	ids := make([]string, total)
	for i := range total {
		id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "c"})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	// Wait for the capped batch to enter History, then check no more enter while blocked.
	for range limit {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial history batch")
		}
	}
	time.Sleep(60 * time.Millisecond)
	if got := d.maxInFlight.Load(); got > limit {
		t.Fatalf("max concurrent History calls = %d, want <= %d", got, limit)
	}
	if got := d.inFlight.Load(); got != limit {
		t.Fatalf("in-flight History calls = %d, want %d", got, limit)
	}

	close(release)
	waitFor(t, h, func(s agio.State) bool {
		for _, id := range ids {
			c := s.Conversation(id)
			if c == nil || !c.HistoryLoaded || len(c.Turns) != 1 {
				return false
			}
		}
		return true
	})
	if got := d.maxInFlight.Load(); got > limit {
		t.Fatalf("max concurrent History calls after drain = %d, want <= %d", got, limit)
	}
	if got := d.historyCalls.Load(); got != total {
		t.Fatalf("total History calls = %d, want %d", got, total)
	}
}

func TestStateSummaryAndConversationTurnsRevision(t *testing.T) {
	h := newHost(t, &fakeagent.Driver{})
	dir := t.TempDir()
	id, err := h.Create(agio.Create{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	// Missing conversation returns ok=false.
	if _, _, _, _, ok := h.ConversationTurns("missing", 0); ok {
		t.Fatal("missing conversation reported ok=true")
	}

	// Newly created conversation has TurnsRev=0, TurnCount=0, LastTurn=nil, HistoryLoaded=true.
	sum := h.StateSummary()
	c := sum.Conversation(id)
	if c == nil || c.Turns != nil || c.TurnsRev != 0 || c.TurnCount != 0 || c.LastTurn != nil || !c.HistoryLoaded {
		t.Fatalf("initial summary = %+v", c)
	}
	gotDir, rev, turns, changed, ok := h.ConversationTurns(id, 0)
	if !ok || changed || rev != 0 || turns != nil || gotDir != dir {
		t.Fatalf("ConversationTurns(0) = (%q, %d, %v, %v, %v)", gotDir, rev, turns, changed, ok)
	}

	// Sending a message bumps TurnsRev and populates TurnCount and LastTurn.
	if err := h.Send(id, agio.Message{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func(s agio.State) bool {
		c := s.Conversation(id)
		return c != nil && !c.Running && c.TurnCount == 1 && c.LastTurn != nil && c.LastTurn.Status == transcript.Completed
	})

	sum = h.StateSummary()
	c = sum.Conversation(id)
	if c.Turns != nil {
		t.Fatalf("StateSummary populated Turns: %+v", c.Turns)
	}
	if c.TurnsRev == 0 || c.TurnCount != 1 || c.LastTurn == nil || c.LastTurn.Status != transcript.Completed {
		t.Fatalf("summary after send = %+v", c)
	}

	gotDir, rev1, turns, changed, ok := h.ConversationTurns(id, 0)
	if !ok || !changed || rev1 != c.TurnsRev || gotDir != dir || len(turns) != 1 || turns[0].Final().Text != "echo: hello" {
		t.Fatalf("ConversationTurns(0) after send = (%q, %d, %+v, %v, %v)", gotDir, rev1, turns, changed, ok)
	}

	// Passing current rev skips cloning and returns changed=false.
	gotDir, rev2, turns, changed, ok := h.ConversationTurns(id, rev1)
	if !ok || changed || rev2 != rev1 || turns != nil || gotDir != dir {
		t.Fatalf("ConversationTurns(rev1) = (%q, %d, %v, %v, %v)", gotDir, rev2, turns, changed, ok)
	}

	// Mutating turns via UnloadHistory bumps TurnsRev again.
	h.UnloadHistory(id)
	sum = h.StateSummary()
	c = sum.Conversation(id)
	if c.TurnsRev <= rev1 || c.HistoryLoaded || c.TurnCount != 1 || c.LastTurn == nil {
		t.Fatalf("summary after unload = %+v (prev rev=%d)", c, rev1)
	}
	_, rev3, turns, changed, ok := h.ConversationTurns(id, rev1)
	if !ok || !changed || rev3 != c.TurnsRev || len(turns) != 0 {
		t.Fatalf("ConversationTurns after unload = (%d, %v, %v, %v)", rev3, turns, changed, ok)
	}
}

// persistingDriver models a real agent driver whose History dynamically
// reflects prompts sent via Prompt, optionally holding a turn in flight so
// LoadHistory can run concurrently.
type persistingDriver struct {
	as agent.Tool

	mu           sync.Mutex
	history      []agent.Event
	persistLimit int // < 0 persists all prompts; >= 0 caps persisted prompts
	persisted    int
	promptCount  int
	holdPrompt   <-chan struct{}
	emitTool     bool
	prompted     chan struct{}
	replyFn      func(n int, prompt string) string
}

func newPersistingDriver(as agent.Tool, initial []agent.Event) *persistingDriver {
	return &persistingDriver{
		as:           as,
		history:      slices.Clone(initial),
		persistLimit: -1,
		prompted:     make(chan struct{}, 16),
	}
}

func (d *persistingDriver) setPersistLimit(limit int) {
	d.mu.Lock()
	d.persistLimit = limit
	d.persisted = 0
	d.mu.Unlock()
}

func (d *persistingDriver) setHold(hold <-chan struct{}, emitTool bool) {
	d.mu.Lock()
	d.holdPrompt = hold
	d.emitTool = emitTool
	d.mu.Unlock()
}

func (d *persistingDriver) Tool() agent.Tool {
	if d.as == "" {
		return agent.Claude
	}
	return d.as
}

func (d *persistingDriver) Catalog(context.Context, string) (agent.Catalog, error) {
	return agent.Catalog{Model: "opus", Effort: "high", Models: []agent.Model{
		{Tool: d.Tool(), ID: "opus", Name: "Opus", Efforts: []string{"low", "high"}, ContextWindow: 1000},
		{Tool: d.Tool(), ID: "haiku", Name: "Haiku"},
	}}, nil
}

func (d *persistingDriver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	return &persistingSession{d: d, emit: onEvent, exit: onExit, closed: make(chan struct{})},
		agent.Info{Cursor: string(d.Tool()) + "-session", Settings: o.Settings}, nil
}

func (d *persistingDriver) History(cursor, dir string) ([]agent.Event, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.history), nil
}

type persistingSession struct {
	d         *persistingDriver
	emit      func(agent.Event)
	exit      func(error)
	closeOnce sync.Once
	closed    chan struct{}
}

func (s *persistingSession) Prompt(_ context.Context, p agent.Prompt) error {
	d := s.d
	d.mu.Lock()
	d.promptCount++
	n := d.promptCount
	shouldPersist := d.persistLimit < 0 || d.persisted < d.persistLimit
	hold := d.holdPrompt
	emitTool := d.emitTool
	prompted := d.prompted
	replyFn := d.replyFn
	if shouldPersist {
		d.persisted++
		d.history = append(d.history, agent.Event{Type: agent.UserMessage, Text: p.Message()})
	}
	d.mu.Unlock()

	seg := fmt.Sprintf("p%d", n)
	s.emit(agent.Event{Type: agent.Started})
	if hold != nil {
		if emitTool {
			ev := agent.Event{Type: agent.ToolStart, Segment: "tool-" + seg, Tool: "bash", Preview: "run " + p.Text}
			if shouldPersist {
				d.mu.Lock()
				d.history = append(d.history, ev)
				d.mu.Unlock()
			}
			s.emit(ev)
		}
		select {
		case prompted <- struct{}{}:
		default:
		}
		select {
		case <-hold:
		case <-s.closed:
			return nil
		}
		if emitTool {
			ev := agent.Event{Type: agent.ToolEnd, Segment: "tool-" + seg, Tool: "bash", Text: "ok"}
			if shouldPersist {
				d.mu.Lock()
				d.history = append(d.history, ev)
				d.mu.Unlock()
			}
			s.emit(ev)
		}
	}

	reply := fmt.Sprintf("reply-%d: %s", n, p.Text)
	if replyFn != nil {
		reply = replyFn(n, p.Text)
	}
	ev := agent.Event{Type: agent.TextDone, Segment: "reply-" + seg, Text: reply}
	if shouldPersist {
		d.mu.Lock()
		d.history = append(d.history, ev)
		d.mu.Unlock()
	}
	s.emit(ev)
	s.emit(agent.Event{Type: agent.Settled})
	if hold == nil {
		select {
		case prompted <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *persistingSession) Abort(context.Context) error { return nil }
func (s *persistingSession) Configure(context.Context, agent.Settings) error {
	return nil
}
func (s *persistingSession) Close(time.Duration) {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.exit(nil)
	})
}

func waitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for driver signal")
	}
}

func turnPrompts(turns []*transcript.Turn) []string {
	out := make([]string, len(turns))
	for i, turn := range turns {
		out[i] = turn.Prompt
	}
	return out
}

func TestUnloadSendLoadDeduplicatesPersistedLiveTurn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hold      bool
		emitTool  bool
		withFiles bool
	}{
		{name: "empty_in_flight", hold: true, emitTool: false, withFiles: true},
		{name: "partial_in_flight", hold: true, emitTool: true},
		{name: "completed_before_load", hold: false, emitTool: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newPersistingDriver(agent.Claude, nil)
			h := New(Options{
				Env:     []string{},
				Tools:   []agent.Tool{agent.Claude},
				Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
				Home:    t.TempDir(),
			})
			t.Cleanup(func() { h.Close() })
			waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

			id, err := h.Create(agio.Create{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			// Run an initial turn and let it settle so the session has saved history.
			if err := h.Send(id, agio.Message{Text: "first"}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
			})
			waitSignal(t, d.prompted)

			// Unload history while the live session stays open.
			h.UnloadHistory(id)
			if c := h.State().Conversation(id); c.HistoryLoaded || len(c.Turns) != 0 || c.TurnCount != 1 {
				t.Fatalf("after UnloadHistory: %+v", c)
			}

			var hold chan struct{}
			if tc.hold {
				hold = make(chan struct{})
				d.setHold(hold, tc.emitTool)
			}
			var files []string
			if tc.withFiles {
				files = []string{"/tmp/notes.txt"}
			}
			if err := h.Send(id, agio.Message{Text: "second", Files: files}); err != nil {
				t.Fatal(err)
			}
			waitSignal(t, d.prompted)

			if tc.hold {
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					if c == nil || !c.Running || len(c.Turns) != 1 {
						return false
					}
					if tc.emitTool {
						return len(c.Turns[0].Segments) == 1
					}
					return true
				})
			} else {
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
				})
			}
			beforeLoad := h.State().Conversation(id)
			liveTurnID := beforeLoad.Turns[0].ID
			revBeforeLoad := beforeLoad.TurnsRev

			// LoadHistory while driver.History() already contains the live turn.
			h.LoadHistory(id)
			afterLoad := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && c.HistoryLoaded && !c.Loading
			}).Conversation(id)

			if len(afterLoad.Turns) != 2 || afterLoad.TurnCount != 2 {
				t.Fatalf("after LoadHistory: turns=%d turnCount=%d prompts=%q", len(afterLoad.Turns), afterLoad.TurnCount, turnPrompts(afterLoad.Turns))
			}
			if got := turnPrompts(afterLoad.Turns); !slices.Equal(got, []string{"first", "second"}) {
				t.Fatalf("turn prompts = %q, want [first second]", got)
			}
			if afterLoad.Turns[1].ID != liveTurnID {
				t.Fatalf("live turn ID changed: got %q, want %q", afterLoad.Turns[1].ID, liveTurnID)
			}
			if tc.withFiles && !slices.Equal(afterLoad.Turns[1].Files, files) {
				t.Fatalf("live turn files = %q, want %q", afterLoad.Turns[1].Files, files)
			}
			if afterLoad.LastTurn == nil || afterLoad.LastTurn.ID != liveTurnID {
				t.Fatalf("lastTurn = %+v, want ID %q", afterLoad.LastTurn, liveTurnID)
			}
			if afterLoad.TurnsRev <= revBeforeLoad {
				t.Fatalf("turnsRev = %d, want > %d", afterLoad.TurnsRev, revBeforeLoad)
			}
			if tc.hold {
				if afterLoad.Turns[1].Status != transcript.Running || afterLoad.LastTurn.Status != transcript.Running {
					t.Fatalf("live turn status after load = %v / lastTurn=%+v, want Running", afterLoad.Turns[1].Status, afterLoad.LastTurn)
				}
				// Release the live turn and verify subsequent events still apply to c.current.
				close(hold)
				settled := waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running && c.LastTurn != nil && c.LastTurn.Status == transcript.Completed
				}).Conversation(id)
				if len(settled.Turns) != 2 || settled.TurnCount != 2 {
					t.Fatalf("after settle: turns=%d turnCount=%d prompts=%q", len(settled.Turns), settled.TurnCount, turnPrompts(settled.Turns))
				}
				if settled.Turns[1].ID != liveTurnID {
					t.Fatalf("live turn ID after settle = %q, want %q", settled.Turns[1].ID, liveTurnID)
				}
				if final := settled.Turns[1].Final(); final == nil || final.Text != "reply-2: second" {
					t.Fatalf("live turn final = %+v, want reply-2: second", final)
				}
				if tc.emitTool && (len(settled.Turns[1].Segments) < 2 || settled.Turns[1].Segments[0].Text != "ok") {
					t.Fatalf("live turn segments = %+v, want completed tool segment", settled.Turns[1].Segments)
				}
			}
		})
	}
}

func TestUnloadSendRepeatedIdenticalPromptBeforeAndAfterPersistence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persisted bool
	}{
		{name: "before_persistence", persisted: false},
		{name: "after_persistence", persisted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newPersistingDriver(agent.Claude, nil)
			// Use identical reply text to ensure deduplication relies on savedTurns, not reply differences.
			d.replyFn = func(int, string) string { return "same reply" }
			h := New(Options{
				Env:     []string{},
				Tools:   []agent.Tool{agent.Claude},
				Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
				Home:    t.TempDir(),
			})
			t.Cleanup(func() { h.Close() })
			waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

			id, err := h.Create(agio.Create{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Send(id, agio.Message{Text: "continue"}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && !c.Running && len(c.Turns) == 1
			})
			waitSignal(t, d.prompted)

			h.UnloadHistory(id)
			if !tc.persisted {
				d.setPersistLimit(0)
			}
			hold := make(chan struct{})
			d.setHold(hold, false)

			if err := h.Send(id, agio.Message{Text: "continue"}); err != nil {
				t.Fatal(err)
			}
			waitSignal(t, d.prompted)
			liveTurnID := h.State().Conversation(id).Turns[0].ID

			h.LoadHistory(id)
			afterLoad := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && c.HistoryLoaded && !c.Loading
			}).Conversation(id)

			if len(afterLoad.Turns) != 2 || afterLoad.TurnCount != 2 {
				t.Fatalf("turns=%d turnCount=%d prompts=%q, want 2", len(afterLoad.Turns), afterLoad.TurnCount, turnPrompts(afterLoad.Turns))
			}
			if got := turnPrompts(afterLoad.Turns); !slices.Equal(got, []string{"continue", "continue"}) {
				t.Fatalf("prompts = %q", got)
			}
			if afterLoad.Turns[1].ID != liveTurnID || afterLoad.Turns[1].Status != transcript.Running {
				t.Fatalf("live turn = %+v, want ID %q Running", afterLoad.Turns[1], liveTurnID)
			}

			close(hold)
			settled := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && !c.Running && c.LastTurn != nil && c.LastTurn.Status == transcript.Completed
			}).Conversation(id)
			if len(settled.Turns) != 2 || settled.TurnCount != 2 || settled.Turns[1].ID != liveTurnID {
				t.Fatalf("after settle: turns=%d turnCount=%d lastID=%q", len(settled.Turns), settled.TurnCount, settled.Turns[len(settled.Turns)-1].ID)
			}
		})
	}
}

func TestUnloadMultipleLiveTurnsPartialAndFullPersistence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		persistLimit int
	}{
		{name: "none_persisted", persistLimit: 0},
		{name: "partial_persisted", persistLimit: 2},
		{name: "all_persisted", persistLimit: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newPersistingDriver(agent.Claude, nil)
			h := New(Options{
				Env:     []string{},
				Tools:   []agent.Tool{agent.Claude},
				Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
				Home:    t.TempDir(),
			})
			t.Cleanup(func() { h.Close() })
			waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

			id, err := h.Create(agio.Create{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{"saved-1", "saved-2"} {
				if err := h.Send(id, agio.Message{Text: p}); err != nil {
					t.Fatal(err)
				}
				waitSignal(t, d.prompted)
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running
				})
			}

			h.UnloadHistory(id)
			d.setPersistLimit(tc.persistLimit)

			// Send three live turns while unloaded, including a repeated prompt.
			livePrompts := []string{"live-3", "live-4", "live-4"}
			for i, p := range livePrompts {
				if err := h.Send(id, agio.Message{Text: p}); err != nil {
					t.Fatal(err)
				}
				waitSignal(t, d.prompted)
				wantLive := i + 1
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running && len(c.Turns) == wantLive
				})
			}
			liveIDs := make([]string, len(livePrompts))
			for i, turn := range h.State().Conversation(id).Turns {
				liveIDs[i] = turn.ID
			}

			h.LoadHistory(id)
			afterLoad := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && c.HistoryLoaded && !c.Loading
			}).Conversation(id)

			wantPrompts := []string{"saved-1", "saved-2", "live-3", "live-4", "live-4"}
			if got := turnPrompts(afterLoad.Turns); !slices.Equal(got, wantPrompts) || afterLoad.TurnCount != len(wantPrompts) {
				t.Fatalf("prompts = %q (turnCount=%d), want %q", got, afterLoad.TurnCount, wantPrompts)
			}
			for i, wantID := range liveIDs {
				if gotID := afterLoad.Turns[2+i].ID; gotID != wantID {
					t.Fatalf("live turn %d ID = %q, want %q", i, gotID, wantID)
				}
			}
			if afterLoad.LastTurn == nil || afterLoad.LastTurn.ID != liveIDs[len(liveIDs)-1] {
				t.Fatalf("lastTurn = %+v, want ID %q", afterLoad.LastTurn, liveIDs[len(liveIDs)-1])
			}
		})
	}
}

func TestLazyHistoryDeduplicatesPersistedAndPreservesOlderIdenticalPrompt(t *testing.T) {
	initial := []agent.Event{
		{Type: agent.UserMessage, Text: "old-1"},
		{Type: agent.TextDone, Segment: "s1", Text: "old-reply-1"},
		{Type: agent.UserMessage, Text: "continue"},
		{Type: agent.TextDone, Segment: "s2", Text: "old-continue-reply"},
	}

	for _, tc := range []struct {
		name      string
		prompt    string
		persisted bool
		hold      bool
		emitTool  bool
	}{
		{name: "distinct_persisted_empty_in_flight", prompt: "live-3", persisted: true, hold: true},
		{name: "distinct_persisted_partial_in_flight", prompt: "live-3", persisted: true, hold: true, emitTool: true},
		{name: "distinct_persisted_completed", prompt: "live-3", persisted: true, hold: false},
		{name: "identical_not_persisted_in_flight", prompt: "continue", persisted: false, hold: true},
		{name: "identical_not_persisted_completed", prompt: "continue", persisted: false, hold: false},
		{name: "identical_persisted_in_flight", prompt: "continue", persisted: true, hold: true},
		{name: "identical_persisted_completed", prompt: "continue", persisted: true, hold: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newPersistingDriver(agent.Claude, initial)
			if !tc.persisted {
				d.setPersistLimit(0)
			}
			var hold chan struct{}
			if tc.hold {
				hold = make(chan struct{})
				d.setHold(hold, tc.emitTool)
			}
			h := New(Options{
				Env:         []string{},
				Tools:       []agent.Tool{agent.Claude},
				Drivers:     map[agent.Tool]agent.Driver{agent.Claude: d},
				Home:        t.TempDir(),
				LazyHistory: true,
			})
			t.Cleanup(func() { h.Close() })
			waitFor(t, h, func(s agio.State) bool { return !s.Discovering && s.Ready() })

			id, err := h.Create(agio.Create{Dir: t.TempDir(), Model: "claude:opus", Cursor: "c1"})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Send(id, agio.Message{Text: tc.prompt}); err != nil {
				t.Fatal(err)
			}
			waitSignal(t, d.prompted)
			if tc.hold {
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					if c == nil || !c.Running || len(c.Turns) != 1 {
						return false
					}
					if tc.emitTool {
						return len(c.Turns[0].Segments) == 1
					}
					return true
				})
			} else {
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running && len(c.Turns) == 1 && c.Turns[0].Status == transcript.Completed
				})
			}
			liveTurnID := h.State().Conversation(id).Turns[0].ID

			h.LoadHistory(id)
			afterLoad := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && c.HistoryLoaded && !c.Loading
			}).Conversation(id)

			wantPrompts := []string{"old-1", "continue", tc.prompt}
			if got := turnPrompts(afterLoad.Turns); !slices.Equal(got, wantPrompts) || afterLoad.TurnCount != 3 {
				t.Fatalf("prompts = %q (turnCount=%d), want %q", got, afterLoad.TurnCount, wantPrompts)
			}
			if afterLoad.Turns[1].Final() == nil || afterLoad.Turns[1].Final().Text != "old-continue-reply" {
				t.Fatalf("older identical turn lost/corrupted: %+v", afterLoad.Turns[1])
			}
			if afterLoad.Turns[2].ID != liveTurnID {
				t.Fatalf("live turn ID = %q, want %q", afterLoad.Turns[2].ID, liveTurnID)
			}
			if tc.hold {
				close(hold)
				settled := waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && !c.Running && c.LastTurn != nil && c.LastTurn.Status == transcript.Completed
				}).Conversation(id)
				if len(settled.Turns) != 3 || settled.TurnCount != 3 || settled.Turns[2].ID != liveTurnID {
					t.Fatalf("after settle: turns=%d turnCount=%d liveID=%q", len(settled.Turns), settled.TurnCount, settled.Turns[2].ID)
				}
				if final := settled.Turns[2].Final(); final == nil || final.Text != "reply-1: "+tc.prompt {
					t.Fatalf("live turn final = %+v, want reply-1: %s", final, tc.prompt)
				}
			}
		})
	}
}

func TestEarlierSessionsUnloadSendLoadDeduplicatesCurrentOnly(t *testing.T) {
	earlierEvents := []agent.Event{
		{Type: agent.UserMessage, Text: "claude-1"},
		{Type: agent.TextDone, Segment: "c1", Text: "claude-reply-1"},
		{Type: agent.UserMessage, Text: "repeat-earlier"},
		{Type: agent.TextDone, Segment: "c2", Text: "claude-reply-2"},
	}
	earlierTurns := transcript.FromHistory(earlierEvents)
	codexInitial := []agent.Event{
		{Type: agent.UserMessage, Text: handoff(earlierTurns, "codex-1")},
		{Type: agent.TextDone, Segment: "x1", Text: "codex-reply-1"},
	}

	for _, tc := range []struct {
		name      string
		lazy      bool
		persisted bool
		prompt    string
	}{
		{name: "unload_persisted", lazy: false, persisted: true, prompt: "codex-2"},
		{name: "unload_unpersisted_matching_earlier", lazy: false, persisted: false, prompt: "repeat-earlier"},
		{name: "lazy_persisted_matching_earlier", lazy: true, persisted: true, prompt: "repeat-earlier"},
		{name: "lazy_unpersisted_matching_earlier", lazy: true, persisted: false, prompt: "repeat-earlier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claude := newPersistingDriver(agent.Claude, earlierEvents)
			codex := newPersistingDriver(agent.Codex, codexInitial)
			h := New(Options{
				Env:         []string{},
				Tools:       []agent.Tool{agent.Claude, agent.Codex},
				Drivers:     map[agent.Tool]agent.Driver{agent.Claude: claude, agent.Codex: codex},
				Home:        t.TempDir(),
				LazyHistory: tc.lazy,
			})
			t.Cleanup(func() { h.Close() })
			waitFor(t, h, func(s agio.State) bool { return !s.Discovering && len(s.Models()) == 4 })

			id, err := h.Create(agio.Create{
				Dir:     t.TempDir(),
				Model:   "codex:opus",
				Cursor:  "codex-session",
				Earlier: []agio.Session{{Tool: agent.Claude, Cursor: "claude-session"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.lazy {
				waitFor(t, h, func(s agio.State) bool {
					c := s.Conversation(id)
					return c != nil && c.HistoryLoaded && len(c.Turns) == 3
				})
				h.UnloadHistory(id)
			}

			if !tc.persisted {
				codex.setPersistLimit(0)
			}
			hold := make(chan struct{})
			codex.setHold(hold, false)

			if err := h.Send(id, agio.Message{Text: tc.prompt}); err != nil {
				t.Fatal(err)
			}
			waitSignal(t, codex.prompted)
			liveTurnID := h.State().Conversation(id).Turns[0].ID

			h.LoadHistory(id)
			afterLoad := waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && c.HistoryLoaded && !c.Loading
			}).Conversation(id)

			wantPrompts := []string{"claude-1", "repeat-earlier", "codex-1", tc.prompt}
			if got := turnPrompts(afterLoad.Turns); !slices.Equal(got, wantPrompts) || afterLoad.TurnCount != 4 {
				t.Fatalf("prompts = %q (turnCount=%d), want %q", got, afterLoad.TurnCount, wantPrompts)
			}
			if afterLoad.Turns[3].ID != liveTurnID {
				t.Fatalf("live turn ID = %q, want %q", afterLoad.Turns[3].ID, liveTurnID)
			}

			close(hold)
			waitFor(t, h, func(s agio.State) bool {
				c := s.Conversation(id)
				return c != nil && !c.Running && c.LastTurn != nil && c.LastTurn.Status == transcript.Completed
			})
		})
	}
}

func TestTrimLoadedHistoryCancelledAndSteeredEdgeCases(t *testing.T) {
	t.Run("cancelled_live_turn_never_reached_agent", func(t *testing.T) {
		loaded := []*transcript.Turn{
			{ID: "h0", Prompt: "saved", Status: transcript.Completed},
			{ID: "h1", Prompt: "second", Status: transcript.Completed},
		}
		live := []*transcript.Turn{
			{ID: "l0", Prompt: "cancelled-before-start", Status: transcript.Cancelled},
			{ID: "l1", Prompt: "second", Status: transcript.Running},
		}
		got := trimLoadedHistory(loaded, 0, live, nil, 1, true)
		if prompts := turnPrompts(got); !slices.Equal(prompts, []string{"saved"}) {
			t.Fatalf("trimmed = %q, want [saved]", prompts)
		}
		// Same scenario without savedTurns (lazy history).
		gotLazy := trimLoadedHistory(loaded, 0, live, nil, 0, false)
		if prompts := turnPrompts(gotLazy); !slices.Equal(prompts, []string{"saved"}) {
			t.Fatalf("lazy trimmed = %q, want [saved]", prompts)
		}
	})

	t.Run("steered_turn_persisted_before_user_message_event", func(t *testing.T) {
		loaded := []*transcript.Turn{
			{ID: "h0", Prompt: "saved", Status: transcript.Completed},
			{ID: "h1", Prompt: "first", Status: transcript.Completed},
			{ID: "h2", Prompt: "steer-msg", Status: transcript.Completed},
		}
		live := []*transcript.Turn{
			{ID: "l0", Prompt: "first", Status: transcript.Running},
		}
		steered := []pendingMessage{{id: "s1", text: "steer-msg"}}
		got := trimLoadedHistory(loaded, 0, live, steered, 1, true)
		if prompts := turnPrompts(got); !slices.Equal(prompts, []string{"saved"}) {
			t.Fatalf("trimmed = %q, want [saved]", prompts)
		}
		gotLazy := trimLoadedHistory(loaded, 0, live, steered, 0, false)
		if prompts := turnPrompts(gotLazy); !slices.Equal(prompts, []string{"saved"}) {
			t.Fatalf("lazy trimmed = %q, want [saved]", prompts)
		}
	})

	t.Run("earlier_turns_never_removed_when_current_session_empty", func(t *testing.T) {
		loaded := []*transcript.Turn{
			{ID: "h0", Prompt: "same", Status: transcript.Completed},
		}
		live := []*transcript.Turn{
			{ID: "l0", Prompt: "same", Status: transcript.Running},
		}
		got := trimLoadedHistory(loaded, 1, live, nil, 0, false)
		if len(got) != 1 || got[0].ID != "h0" {
			t.Fatalf("earlier turn was dropped: %+v", got)
		}
	})
}
