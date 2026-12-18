package host

import (
	"context"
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
