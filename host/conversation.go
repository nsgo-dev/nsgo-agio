package host

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// conversation is the live state of one conversation, guarded by the
// host's lock.
type conversation struct {
	id, title, dir string
	// system is appended to its agent's system prompt.
	system string
	// skills and mcp servers are offered to its agent.
	skills []string
	mcp    []agent.MCPServer
	// env is set over its agent's environment.
	env map[string]string
	// model is a model key (agent.Key), empty to follow the default until
	// the first message binds it; effort and tier are its choices.
	model, effort, tier string
	cursor              string
	// earlier are the sessions of agents it switched from; handoff is set
	// until the current agent's first prompt carries the turns so far.
	earlier          []agio.Session
	handoff          bool
	bound            bool
	created, updated time.Time
	err              string

	turns         []*transcript.Turn
	turnsSnap     []*transcript.Turn
	turnsSnapSrc  []*transcript.Turn
	turnsSnapRev  uint64
	current       *transcript.Turn
	loaded        bool
	loading       bool
	wantHistory   bool
	historyGen    uint64
	savedTurns    int
	hasSavedTurns bool
	turnCount     int
	lastTurn      *agio.TurnSummary
	turnsRev      uint64

	session  agent.Session
	starting bool
	running  bool
	removed  bool
	// waiting holds prompts accepted before the agent was ready.
	waiting []func()
	// aborting is set while Abort runs. queued is the prompt to send
	// afterwards, nil when the abort is a stop.
	aborting bool
	queued   *queuedPrompt
	// pending holds non-interrupting follow-up messages waiting to be sent
	// once the current run settles.
	pending []pendingMessage
	// steered holds messages sent to a Steerer whose UserMessage event has
	// not arrived yet, preserving their original text and attachments.
	steered []pendingMessage
	// steering counts in-flight Steer calls on the active session.
	steering int
	// promptEcho is set while the current turn still awaits its initial
	// UserMessage echo (if the driver sends one).
	promptEcho bool
	// stopGen increments on Stop, interrupt, failure or removal so in-flight
	// Steer fallbacks from earlier runs are discarded.
	stopGen uint64

	// wantSettings are the settings the live agent should have,
	// sentSettings those it was given; configuring is set while they are
	// applied.
	wantSettings, sentSettings agent.Settings
	configuring                bool

	contextTokens, contextWindow int64
}

// pendingMessage is a queued or in-flight steered user message.
type pendingMessage struct {
	id    string
	text  string
	files []string
	queue bool
}

var (
	_ agio.QueueController   = (*Host)(nil)
	_ agio.HistoryController = (*Host)(nil)
	_ agio.StateReader       = (*Host)(nil)
)

func (c *conversation) syncTurnMeta() {
	if c.loaded {
		c.turnCount = len(c.turns)
	} else if len(c.turns) > c.turnCount {
		c.turnCount = len(c.turns)
	}
	if n := len(c.turns); n > 0 {
		last := c.turns[n-1]
		if c.lastTurn == nil {
			c.lastTurn = &agio.TurnSummary{ID: last.ID, Status: last.Status, Err: last.Err}
		} else {
			c.lastTurn.ID, c.lastTurn.Status, c.lastTurn.Err = last.ID, last.Status, last.Err
		}
	} else if c.loaded {
		c.lastTurn = nil
	}
}

func (c *conversation) appendTurn(t *transcript.Turn) {
	c.turns = append(c.turns, t)
	if c.loaded {
		c.turnCount = len(c.turns)
	} else {
		c.turnCount++
	}
	if c.lastTurn == nil {
		c.lastTurn = &agio.TurnSummary{ID: t.ID, Status: t.Status, Err: t.Err}
	} else {
		c.lastTurn.ID, c.lastTurn.Status, c.lastTurn.Err = t.ID, t.Status, t.Err
	}
	c.turnsRev++
}

func (c *conversation) touchTurns() {
	c.syncTurnMeta()
	c.turnsRev++
}

// snapshotTurns returns a detached snapshot of c.turns, caching the full slice
// across unchanged revisions and reusing immutable settled turn snapshots when
// only trailing active turns changed. Caller holds h.mu.
func (c *conversation) snapshotTurns() []*transcript.Turn {
	if len(c.turns) == 0 {
		return []*transcript.Turn{}
	}
	if c.turnsSnap != nil && c.turnsSnapRev == c.turnsRev && len(c.turnsSnap) == len(c.turns) {
		return c.turnsSnap
	}
	reuse := 0
	limit := min(len(c.turns), min(len(c.turnsSnap), len(c.turnsSnapSrc)))
	for reuse < limit {
		src := c.turns[reuse]
		if c.turnsSnapSrc[reuse] != src ||
			c.turnsSnap[reuse].Status == transcript.Running ||
			src == c.current ||
			(c.queued != nil && src == c.queued.turn) {
			break
		}
		reuse++
	}
	var snap []*transcript.Turn
	if reuse == len(c.turns) && reuse == len(c.turnsSnap) {
		snap = c.turnsSnap
	} else if reuse > 0 {
		snap = make([]*transcript.Turn, len(c.turns))
		copy(snap[:reuse], c.turnsSnap[:reuse])
		if reuse < len(c.turns) {
			copy(snap[reuse:], transcript.Clone(c.turns[reuse:]))
		}
	} else {
		snap = transcript.Clone(c.turns)
	}
	c.turnsSnap = snap
	c.turnsSnapSrc = append(c.turnsSnapSrc[:0], c.turns...)
	c.turnsSnapRev = c.turnsRev
	return snap
}

func (c *conversation) invalidateTurnsSnap() {
	c.turnsSnap = nil
	c.turnsSnapSrc = nil
	c.turnsSnapRev = 0
}

// snapshotInto populates dst from c for State or StateSummary.
func (h *Host) snapshotInto(dst *agio.Conversation, c *conversation, lastTurn *agio.TurnSummary, withTurns bool) {
	model, effort, tier, m, ok := h.effectiveModel(c)
	window := c.contextWindow
	if ok && window == 0 {
		window = m.ContextWindow
	}
	var queued []agio.QueuedMessage
	if len(c.pending) > 0 {
		queued = make([]agio.QueuedMessage, len(c.pending))
		for i, q := range c.pending {
			queued[i] = agio.QueuedMessage{ID: q.id, Text: q.text, Files: slices.Clone(q.files)}
		}
	}
	*dst = agio.Conversation{ID: c.id, Title: c.title, Dir: c.dir, Model: model, Effort: effort, Tier: tier,
		Cursor: c.cursor, Earlier: slices.Clone(c.earlier), Bound: c.bound, Starting: c.starting, Running: c.running, Loading: c.loading, Queued: queued, Err: c.err,
		ContextTokens: c.contextTokens, ContextWindow: window, Created: c.created, Updated: c.updated,
		TurnCount: c.turnCount, LastTurn: lastTurn, HistoryLoaded: c.loaded, TurnsRev: c.turnsRev}
	if withTurns {
		dst.Turns = c.snapshotTurns()
	}
}

// ConversationTurns implements agio.StateReader.
func (h *Host) ConversationTurns(id string, sinceRev uint64) (dir string, rev uint64, turns []*transcript.Turn, changed, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.find(id)
	if c == nil {
		return "", 0, nil, false, false
	}
	if c.turnsRev == sinceRev {
		return c.dir, c.turnsRev, nil, false, true
	}
	return c.dir, c.turnsRev, c.snapshotTurns(), true, true
}

// LoadHistory implements agio.HistoryController.
func (h *Host) LoadHistory(id string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	c := h.find(id)
	if c == nil || c.loaded || c.loading {
		h.mu.Unlock()
		return
	}
	c.wantHistory = true
	h.loadHistory(c)
	changed := c.loading
	h.mu.Unlock()
	if changed {
		h.changed()
	}
}

// UnloadHistory implements agio.HistoryController.
func (h *Host) UnloadHistory(id string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	c := h.find(id)
	if c == nil || c.running || c.starting || c.aborting || c.queued != nil || c.steering > 0 ||
		len(c.pending) > 0 || len(c.waiting) > 0 || c.handoff ||
		(c.cursor == "" && len(c.earlier) == 0) {
		h.mu.Unlock()
		return
	}
	if !c.loaded && !c.loading && len(c.turns) == 0 && !c.wantHistory {
		h.mu.Unlock()
		return
	}
	hadTurns := len(c.turns) > 0
	if c.loaded {
		c.savedTurns = len(c.turns)
		c.hasSavedTurns = true
	} else if hadTurns {
		c.savedTurns = 0
		c.hasSavedTurns = false
	}
	c.turns = nil
	c.invalidateTurnsSnap()
	c.loaded = false
	c.loading = false
	c.wantHistory = false
	c.historyGen++
	if hadTurns {
		c.turnsRev++
	}
	h.mu.Unlock()
	h.changed()
}

// effective resolves the conversation's model, reasoning level and tier:
// its own choices where its model offers them, else the tools' defaults.
// A bound conversation keeps its model even while its tool is unavailable.
func (h *Host) effective(c *conversation) (model, effort, tier string) {
	model, effort, tier, _, _ = h.effectiveModel(c)
	return model, effort, tier
}

func (h *Host) effectiveModel(c *conversation) (model, effort, tier string, m agent.Model, ok bool) {
	model, effort, tier = c.model, c.effort, c.tier
	m, ok = h.model(model)
	if ok && !c.bound && h.models[model] {
		ok = false // turned off before it was bound
	}
	if !ok {
		if c.bound {
			return model, effort, tier, agent.Model{}, false
		}
		var fallback string
		model, fallback = h.defaultModel()
		if m, ok = h.model(model); !ok {
			return "", "", "", agent.Model{}, false
		}
		if !m.HasEffort(effort) {
			effort = fallback
		}
	}
	if len(m.Efforts) == 0 {
		effort = ""
	} else if !m.HasEffort(effort) {
		tool, _ := agent.ParseKey(model)
		effort = m.DefaultEffort
		if t := h.tools[tool]; t != nil && m.HasEffort(t.catalog.Effort) {
			effort = t.catalog.Effort
		}
	}
	if !m.HasTier(tier) {
		tier = ""
	}
	return model, effort, tier, m, true
}

// settings are the tool-level settings of the conversation's choices.
func (h *Host) settings(c *conversation) agent.Settings {
	model, effort, tier := h.effective(c)
	_, id := agent.ParseKey(model)
	return agent.Settings{Model: id, Effort: effort, Tier: tier}
}

// loadHistory reads a resumed conversation's saved turns off the lock once
// its tools can read them: every earlier agent's, then the current one's.
// An earlier tool that cannot be found is passed over, so its turns are
// missing but the rest still read.
func (h *Host) loadHistory(c *conversation) {
	if c.loaded || c.loading {
		return
	}
	type source struct {
		d       agent.Driver
		cursor  string
		index   int // its place among the sessions, even when one is passed over
		current bool
	}
	var sources []source
	sessions := slices.Clone(c.earlier)
	if c.cursor != "" {
		tool, _ := agent.ParseKey(c.model)
		sessions = append(sessions, agio.Session{Tool: tool, Cursor: c.cursor})
	}
	for i, s := range sessions {
		d := h.historyDriver(s.Tool)
		current := c.cursor != "" && i == len(sessions)-1
		if d == nil && (current || h.lookingFor(s.Tool)) {
			return // retried when the tool is discovered
		}
		if d != nil && s.Cursor != "" {
			sources = append(sources, source{d, s.Cursor, i, current})
		}
	}
	c.loading = true
	dir := c.dir
	gen := c.historyGen
	go func() {
		select {
		case h.historySem <- struct{}{}:
			defer func() { <-h.historySem }()
		case <-h.done:
			return
		}
		h.mu.Lock()
		stale := h.closed || c.removed || c.historyGen != gen
		h.mu.Unlock()
		if stale {
			return
		}
		var turns []*transcript.Turn
		currentStart := -1
		var tokens int64
		var failure error
		for _, s := range sources {
			if s.current {
				currentStart = len(turns)
			}
			events, err := s.d.History(s.cursor, dir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				failure = err
				continue
			}
			read := transcript.FromHistory(events)
			if s.index > 0 {
				// Every session's history numbers its turns from the start.
				for _, t := range read {
					t.ID += "-" + strconv.Itoa(s.index)
				}
			}
			turns = append(turns, read...)
			tokens = 0
			for i := len(events) - 1; i >= 0; i-- {
				if e := events[i]; e.Type == agent.Usage && e.Tokens > 0 {
					tokens = e.Tokens
					break
				}
			}
		}
		if currentStart < 0 {
			currentStart = len(turns)
		}
		for _, t := range turns {
			t.Prompt = stripHandoff(t.Prompt)
		}
		h.post(func() {
			if c.removed || c.historyGen != gen {
				return
			}
			c.loading, c.loaded, c.wantHistory = false, true, false
			if failure != nil {
				c.err = failure.Error()
			}
			turns = trimLoadedHistory(turns, currentStart, c.turns, c.steered, c.savedTurns, c.hasSavedTurns)
			c.savedTurns, c.hasSavedTurns = 0, false
			// Live turns started before loading finished stay after history.
			if len(turns) > 0 {
				c.turns = append(turns, c.turns...)
				c.invalidateTurnsSnap()
			}
			c.syncTurnMeta()
			if len(turns) > 0 {
				c.turnsRev++
			}
			if tokens > 0 && c.cursor != "" {
				c.contextTokens = tokens
			}
			if len(c.waiting) > 0 {
				h.start(c) // a handoff waited for the turns
			}
		})
	}()
}

// trimLoadedHistory removes trailing current-session turns from loaded that are
// already represented by live turns in c.turns or in-flight steered messages.
// Turns before currentStart belong to earlier sessions and are never removed.
func trimLoadedHistory(loaded []*transcript.Turn, currentStart int, live []*transcript.Turn, steered []pendingMessage, savedTurns int, hasSavedTurns bool) []*transcript.Turn {
	if len(live) == 0 || currentStart >= len(loaded) {
		return loaded
	}
	if hasSavedTurns {
		extraStart := max(currentStart, savedTurns)
		if extraStart >= len(loaded) {
			return loaded
		}
		return loaded[:extraStart+trimSuffixStart(loaded[extraStart:], live, steered, false)]
	}
	return loaded[:currentStart+trimSuffixStart(loaded[currentStart:], live, steered, true)]
}

// trimSuffixStart returns the index in extra where the longest trailing suffix
// matching an ordered subsequence of live (followed by steered) begins. When
// matchContent is true, each historical turn must also be content-compatible
// with the live turn it matches so an unrelated older turn with the same prompt
// is not dropped.
func trimSuffixStart(extra []*transcript.Turn, live []*transcript.Turn, steered []pendingMessage, matchContent bool) int {
	for start := range extra {
		if matchesLiveSubsequence(extra[start:], live, steered, matchContent) {
			return start
		}
	}
	return len(extra)
}

func matchesLiveSubsequence(suffix []*transcript.Turn, live []*transcript.Turn, steered []pendingMessage, matchContent bool) bool {
	li, si := 0, 0
	for _, h := range suffix {
		matched := false
		for li < len(live) {
			l := live[li]
			li++
			if (!matchContent && matchesPrompt(h.Prompt, l.Prompt)) || (matchContent && histMatchesLive(h, l)) {
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		for si < len(steered) {
			sm := steered[si]
			si++
			if !matchContent {
				if matchesPrompt(h.Prompt, sm.text) {
					matched = true
					break
				}
			} else if matchesPrompt(h.Prompt, sm.text) && len(h.Segments) == 0 && h.Err == "" && h.Status != transcript.Cancelled {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func histMatchesLive(h, l *transcript.Turn) bool {
	if !matchesPrompt(h.Prompt, l.Prompt) {
		return false
	}
	if h.Err != "" && h.Err != l.Err {
		return false
	}
	if h.Status == transcript.Cancelled && l.Status != transcript.Cancelled {
		return false
	}
	if len(h.Segments) > len(l.Segments) {
		return false
	}
	for i, hs := range h.Segments {
		if !segmentMatches(hs, l.Segments[i]) {
			return false
		}
	}
	return true
}

func segmentMatches(histSeg, liveSeg *transcript.Segment) bool {
	if histSeg.Kind != liveSeg.Kind {
		return false
	}
	switch histSeg.Kind {
	case transcript.Tool:
		if histSeg.Tool != liveSeg.Tool {
			return false
		}
		if histSeg.Preview != "" && histSeg.Preview != liveSeg.Preview {
			return false
		}
		if histSeg.Text != "" && !strings.HasPrefix(liveSeg.Text, histSeg.Text) {
			return false
		}
		return true
	default:
		return strings.HasPrefix(liveSeg.Text, histSeg.Text)
	}
}

// Send implements agio.Backend.
func (h *Host) Send(id string, m agio.Message) error {
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return errEmpty
	}
	return h.do(func() error {
		c := h.find(id)
		if c == nil {
			return errNoConversation
		}
		if !c.bound {
			model, effort, tier := h.effective(c)
			if model == "" {
				return errors.New("no coding agent is available")
			}
			c.model, c.effort, c.tier, c.bound = model, effort, tier, true
		}
		if h.offered(c.model) {
			h.lastModel = c.model
		}
		now := h.opts.Now()
		if c.title == "" {
			c.title = titleFromPrompt(text)
		}
		c.updated, c.err = now, ""
		h.toFront(c)
		files := slices.Clone(m.Files)
		if m.Interrupt && c.session != nil && (c.running || c.aborting) {
			t := transcript.New(newID(), text, files, now)
			c.appendTurn(t)
			if c.queued != nil {
				c.queued.turn.Finish(transcript.Cancelled, now)
				c.touchTurns()
			}
			c.pending, c.steered = nil, nil
			c.stopGen++
			h.interrupt(c, t, text, files)
			return nil
		}
		if !m.Interrupt && c.session != nil && c.running && !c.aborting {
			msg := pendingMessage{id: newID(), text: text, files: files, queue: m.Queue}
			if !m.Queue {
				if steerer, ok := c.session.(agent.Steerer); ok && c.steering == 0 && !hasSteerablePending(c.pending) {
					h.steer(c, c.session, steerer, msg)
					return nil
				}
			}
			c.pending = append(c.pending, msg)
			return nil
		}
		if c.session != nil && c.aborting {
			if m.Interrupt || c.queued == nil {
				if c.queued != nil {
					c.queued.turn.Finish(transcript.Cancelled, now)
					c.touchTurns()
				}
				c.pending, c.steered = nil, nil
				c.stopGen++
				t := transcript.New(newID(), text, files, now)
				c.appendTurn(t)
				h.interrupt(c, t, text, files)
				return nil
			}
			c.pending = append(c.pending, pendingMessage{id: newID(), text: text, files: files, queue: m.Queue})
			return nil
		}
		if prev := c.current; prev != nil {
			if !m.Interrupt {
				c.pending = append(c.pending, pendingMessage{id: newID(), text: text, files: files, queue: m.Queue})
				return nil
			}
			// The agent is still starting: the earlier prompt never reached it.
			prev.Finish(transcript.Cancelled, now)
			c.touchTurns()
			c.waiting = nil
			c.pending, c.steered = nil, nil
			c.stopGen++
		}
		t := transcript.New(newID(), text, files, now)
		c.appendTurn(t)
		c.current, c.running, c.promptEcho = t, true, true
		run := func() { h.prompt(c, text, files) }
		if c.session != nil {
			run()
			return nil
		}
		c.waiting = append(c.waiting, run)
		h.start(c)
		return nil
	})
}

// toFront keeps conversations newest first.
func (h *Host) toFront(c *conversation) {
	for i, x := range h.conversations {
		if x == c {
			copy(h.conversations[1:i+1], h.conversations[:i])
			h.conversations[0] = c
			return
		}
	}
}

// start launches the conversation's tool in its directory.
func (h *Host) start(c *conversation) {
	if c.starting || c.session != nil {
		return
	}
	tool, _ := agent.ParseKey(c.model)
	d := h.driver(tool)
	if tool.Retired() {
		h.failRun(c, tool.Name()+" is no longer supported. Choose another agent to continue this conversation.")
		return
	}
	if d == nil && h.disabled[tool] {
		h.failRun(c, tool.Name()+" is turned off. Turn it on to continue this conversation.")
		return
	}
	if d == nil && h.lookingFor(tool) {
		// The tool is still being looked for, as just after launch, when
		// conversations resume: it starts once the tool is found.
		if c.handoff && !c.loaded {
			c.wantHistory = true
			h.loadHistory(c)
		}
		return
	}
	if d == nil {
		if tool == agent.Builtin {
			h.failRun(c, tool.Name()+" has no models configured. Add a model in settings, then try again.")
			return
		}
		h.failRun(c, tool.Name()+" is not available. Install it, then look for agents again.")
		return
	}
	if c.handoff && !c.loaded {
		c.wantHistory = true
		h.loadHistory(c)
		return // the new agent is handed the turns once they are read
	}
	c.starting = true
	options := agent.StartOptions{Dir: c.dir, Cursor: c.cursor, Title: c.title, SystemPrompt: c.system, Skills: c.skills, MCPServers: c.mcp, Env: c.env, Settings: h.settings(c)}
	go func() {
		// Drivers may report events before Start returns, even from inside
		// it, so callbacks must not block on it. They are held until the
		// session they belong to is known, then follow the start result.
		var (
			mu      sync.Mutex
			session agent.Session
			started bool
			held    []func(agent.Session)
		)
		deliver := func(fn func(agent.Session)) {
			mu.Lock()
			defer mu.Unlock()
			if !started {
				held = append(held, fn)
				return
			}
			s := session
			h.post(func() { fn(s) })
		}
		session, info, err := d.Start(options,
			func(e agent.Event) { deliver(func(s agent.Session) { h.applyEvent(c, s, e) }) },
			func(err error) { deliver(func(s agent.Session) { h.agentExited(c, s, err) }) })
		mu.Lock()
		started = true
		h.post(func() {
			c.starting = false
			if err != nil {
				h.failRun(c, "Could not start the agent: "+err.Error())
				return
			}
			if c.removed || h.closed {
				go session.Close(closeGrace)
				return
			}
			c.session, c.sentSettings = session, options.Settings
			if info.Cursor != "" {
				c.cursor = info.Cursor
			}
			if info.Settings.Model != "" {
				c.model = agent.Key(tool, info.Settings.Model)
			}
			if info.Settings.Effort != "" {
				c.effort = info.Settings.Effort
			}
			if info.ContextWindow > 0 {
				c.contextWindow = info.ContextWindow
			}
			if info.ContextTokens > 0 {
				c.contextTokens = info.ContextTokens
			}
			waiting := c.waiting
			c.waiting = nil
			for _, fn := range waiting {
				fn()
			}
		})
		for _, fn := range held {
			s := session
			h.post(func() { fn(s) })
		}
		held = nil
		mu.Unlock()
	}()
}

// queuedPrompt is sent after an in-flight abort.
type queuedPrompt struct {
	turn  *transcript.Turn
	text  string
	files []string
}

// interrupt aborts the running agent, then sends the next prompt. Events of
// the aborted run settle the previous turn before the new one becomes
// current.
func (h *Host) interrupt(c *conversation, next *transcript.Turn, text string, files []string) {
	now := h.opts.Now()
	if t := c.current; t != nil {
		t.Finish(transcript.Cancelled, now)
		c.touchTurns()
	}
	c.current = nil
	c.queued = &queuedPrompt{turn: next, text: text, files: files}
	c.running = true
	h.beginAbort(c)
}

// beginAbort starts Abort unless one is already in flight. aborted then
// sends queued, or leaves the conversation stopped.
func (h *Host) beginAbort(c *conversation) {
	if c.aborting || c.session == nil {
		return
	}
	c.aborting = true
	s := c.session
	background(func(ctx context.Context) {
		err := s.Abort(ctx)
		h.post(func() {
			if !c.aborting || c.session != nil && c.session != s {
				return // the conversation switched from s
			}
			h.aborted(c, err)
		})
	})
}

func (h *Host) aborted(c *conversation, err error) {
	c.aborting = false
	q := c.queued
	c.queued = nil
	if c.removed {
		return
	}
	if err != nil {
		if q != nil {
			c.current = q.turn
		}
		h.failRun(c, err.Error())
		return
	}
	if q == nil {
		return
	}
	q.turn.Replacing = true
	c.current, c.running, c.promptEcho = q.turn, true, true
	h.prompt(c, q.text, q.files)
}

// buildPrompt turns text and file paths into an agent.Prompt, inlining images
// when the model accepts them.
func buildPrompt(text string, files []string, images bool) agent.Prompt {
	p := agent.Prompt{Text: text}
	for _, path := range files {
		if image := inlineImage(path); image != nil && images {
			p.Images = append(p.Images, *image)
		} else {
			p.Paths = append(p.Paths, path)
		}
	}
	return p
}

// steer sends msg mid-turn through steerer. When steerer reports
// ErrSteerUnsupported, msg falls back to c.pending (or runs immediately if
// the active run already settled while Steer was in flight).
func (h *Host) steer(c *conversation, s agent.Session, steerer agent.Steerer, msg pendingMessage) {
	c.steering++
	c.steered = append(c.steered, msg)
	gen := c.stopGen
	model, _ := h.model(c.model)
	background(func(ctx context.Context) {
		p := buildPrompt(msg.text, msg.files, model.Images)
		err := steerer.Steer(ctx, p)
		h.post(func() {
			c.steering--
			if c.removed || c.stopGen != gen || c.session != s {
				return
			}
			if err == nil {
				if c.running && !c.aborting {
					if i := slices.IndexFunc(c.pending, func(m pendingMessage) bool { return !m.queue }); i >= 0 {
						next := c.pending[i]
						c.pending = slices.Delete(c.pending, i, i+1)
						h.steer(c, s, steerer, next)
						return
					}
				}
				if !c.running && !c.aborting && c.steering == 0 {
					c.steered = nil
					h.deliverNext(c)
				}
				return
			}
			c.steered = slices.DeleteFunc(c.steered, func(m pendingMessage) bool { return m.id == msg.id })
			if errors.Is(err, agent.ErrSteerUnsupported) {
				c.pending = append([]pendingMessage{msg}, c.pending...)
				if !c.running && !c.aborting && c.steering == 0 {
					h.deliverNext(c)
				}
				return
			}
			c.err = err.Error()
			if !c.running && !c.aborting && c.steering == 0 {
				h.deliverNext(c)
			}
		})
	})
}

func hasSteerablePending(pending []pendingMessage) bool {
	return slices.ContainsFunc(pending, func(m pendingMessage) bool { return !m.queue })
}

// deliverNext starts the oldest queued follow-up message once the
// conversation is idle.
func (h *Host) deliverNext(c *conversation) {
	if c.removed || c.running || c.aborting || len(c.pending) == 0 {
		return
	}
	next := c.pending[0]
	c.pending = c.pending[1:]
	now := h.opts.Now()
	t := transcript.New(newID(), next.text, next.files, now)
	c.appendTurn(t)
	c.current, c.running, c.promptEcho = t, true, true
	c.updated = now
	if c.session != nil {
		h.prompt(c, next.text, next.files)
		return
	}
	c.waiting = append(c.waiting, func() { h.prompt(c, next.text, next.files) })
	h.start(c)
}

// CancelQueued implements agio.QueueController: it removes one queued
// follow-up message by ID, or every queued message when messageID is empty.
func (h *Host) CancelQueued(id, messageID string) error {
	return h.do(func() error {
		c := h.find(id)
		if c == nil {
			return errNoConversation
		}
		if messageID == "" {
			c.pending = nil
			return nil
		}
		c.pending = slices.DeleteFunc(c.pending, func(m pendingMessage) bool { return m.id == messageID })
		return nil
	})
}

// prompt sends text, images and attached paths; images go inline only to
// models that accept them.
func (h *Host) prompt(c *conversation, text string, files []string) {
	s := c.session
	if s == nil {
		h.failRun(c, "The agent exited unexpectedly")
		return
	}
	model, _ := h.model(c.model)
	if c.handoff {
		c.handoff = false
		earlier := c.turns
		if i := slices.Index(c.turns, c.current); i >= 0 {
			earlier = c.turns[:i]
		}
		text = handoff(earlier, text)
	}
	background(func(ctx context.Context) {
		p := buildPrompt(text, files, model.Images)
		if err := s.Prompt(ctx, p); err != nil {
			h.post(func() {
				if c.session == s {
					h.failRun(c, err.Error())
				}
			})
		}
	})
}

// Stop implements agio.Backend. The run ends in State at once; Abort
// continues in the background until the agent settles, and queued follow-up
// messages are discarded so they are never auto-sent after a stop.
func (h *Host) Stop(id string) error {
	return h.do(func() error {
		c := h.find(id)
		if c == nil {
			return errNoConversation
		}
		if !c.running && c.queued == nil && len(c.pending) == 0 && !c.aborting && c.steering == 0 {
			return nil
		}
		now := h.opts.Now()
		c.stopGen++
		c.pending, c.steered = nil, nil
		if q := c.queued; q != nil {
			q.turn.Finish(transcript.Cancelled, now)
			c.queued = nil
			c.touchTurns()
		}
		if t := c.current; t != nil {
			t.Finish(transcript.Cancelled, now)
			c.current = nil
			c.touchTurns()
		}
		c.waiting = nil
		c.running = false
		c.promptEcho = false
		c.updated = now
		h.beginAbort(c)
		return nil
	})
}

// failRun ends the current turn with an error and keeps the conversation
// usable.
func (h *Host) failRun(c *conversation, message string) {
	c.stopGen++
	c.waiting = nil
	c.pending, c.steered = nil, nil
	c.running = false
	c.promptEcho = false
	if t := c.current; t != nil {
		t.Err = message
		t.Finish(transcript.Failed, h.opts.Now())
		c.current = nil
		c.touchTurns()
	} else {
		c.err = message
	}
}

func (h *Host) agentExited(c *conversation, s agent.Session, err error) {
	if c.session != s && s != nil {
		return
	}
	c.session = nil
	if h.closed {
		return
	}
	if c.running {
		message := "The agent exited unexpectedly"
		if err != nil {
			message += ": " + err.Error()
		}
		h.failRun(c, message)
	}
}

// applyEvent folds one agent event into the conversation.
func (h *Host) applyEvent(c *conversation, s agent.Session, e agent.Event) {
	if s != nil && c.session != s {
		return // a session closed, such as the agent's switched from
	}
	if c.aborting {
		switch e.Type {
		case agent.Usage, agent.Title:
		default:
			// Late events of the aborted run, including Settled and a
			// nested tool call ending, must not revive it.
			return
		}
	}
	t := c.current
	if t != nil && t.Replacing {
		switch e.Type {
		case agent.Started:
			t.Replacing = false
		case agent.Usage, agent.Title:
		default:
			// A late event of the aborted run, such as a nested tool call
			// ending, must neither join nor duplicate the new turn.
			return
		}
	}
	switch e.Type {
	case agent.Started:
		c.running = true
	case agent.UserMessage:
		if t != nil && c.promptEcho && len(t.Segments) == 0 && len(c.steered) == 0 {
			c.promptEcho = false
			return // the optimistic turn for this prompt
		}
		if t != nil && c.promptEcho && len(t.Segments) == 0 && e.Text != "" && matchesPrompt(e.Text, t.Prompt) && !matchesPrompt(e.Text, c.steered[0].text) {
			c.promptEcho = false
			return
		}
		c.promptEcho = false
		text, files := e.Text, []string(nil)
		if len(c.steered) > 0 {
			idx := 0
			for i, sm := range c.steered {
				if matchesPrompt(e.Text, sm.text) {
					idx = i
					break
				}
			}
			text, files = c.steered[idx].text, c.steered[idx].files
			c.steered = slices.Delete(c.steered, idx, idx+1)
		}
		now := h.opts.Now()
		// A steered message, or one the agent started on its own, starts a
		// new visible turn.
		if t != nil {
			t.Finish(transcript.Completed, now)
			c.touchTurns()
		}
		t = transcript.New(newID(), text, files, now)
		c.appendTurn(t)
		c.current, c.running = t, true
	case agent.Usage:
		if e.Tokens > 0 {
			c.contextTokens = e.Tokens
		}
		if e.Window > 0 {
			c.contextWindow = e.Window
		}
		// Tokens add to the turn, not to one waiting for an aborted run to end.
		if t != nil && !t.Replacing {
			if e.Time.IsZero() {
				// The turn times a call's writing up to its report.
				e.Time = h.opts.Now()
			}
			t.Apply(e)
			c.touchTurns()
		}
	case agent.Title:
		if e.Text != "" {
			c.title = e.Text
		}
	case agent.Settled:
		now := h.opts.Now()
		c.running = false
		c.promptEcho = false
		if c.steering == 0 {
			c.steered = nil
		}
		if t != nil {
			status := transcript.Completed
			if e.Aborted {
				status = transcript.Cancelled
			}
			t.Finish(status, now)
			c.touchTurns()
		}
		c.current = nil
		c.updated = now
		if e.Aborted {
			c.pending = nil
		} else if c.steering == 0 {
			h.deliverNext(c)
		}
	default:
		if t != nil {
			c.promptEcho = false
			if e.Time.IsZero() && (e.Type == agent.TextDelta || e.Type == agent.ThinkingDelta || e.Type == agent.StreamDelta) {
				// The turn times how fast its reply streams.
				e.Time = h.opts.Now()
			}
			t.Apply(e)
			c.touchTurns()
		}
	}
}

func matchesPrompt(eventText, promptText string) bool {
	if eventText == promptText {
		return true
	}
	return promptText != "" && strings.HasPrefix(eventText, promptText+"\n\nAttached files:\n")
}

// Choose implements agio.Backend.
func (h *Host) Choose(id string, ch agio.Choice) error {
	return h.do(func() error {
		c := h.find(id)
		if c == nil {
			return errNoConversation
		}
		if ch.Title != nil {
			if title := strings.TrimSpace(*ch.Title); title != "" {
				c.title = title
			}
			if ch == (agio.Choice{Title: ch.Title}) {
				return nil
			}
		}
		if ch.Dir != nil {
			if c.bound || len(c.turns) > 0 || c.turnCount > 0 {
				return errors.New("a conversation keeps the directory of its first message")
			}
			if info, err := os.Stat(*ch.Dir); err != nil || !info.IsDir() {
				return errors.New("not a directory: " + *ch.Dir)
			}
			c.dir = *ch.Dir
		}
		if ch.Model != nil {
			key := *ch.Model
			if !h.offered(key) {
				return errors.New("no such model: " + key)
			}
			tool, _ := agent.ParseKey(c.model)
			if next, _ := agent.ParseKey(key); c.bound && next != tool {
				if err := h.switchAgent(c, tool); err != nil {
					return err
				}
			}
			c.model = key
			c.contextWindow = 0
			h.lastModel = key
		}
		if ch.Effort != nil {
			c.effort = *ch.Effort
		}
		if ch.Tier != nil {
			c.tier = *ch.Tier
		}
		// Choices the new model lacks fall back to its defaults.
		_, c.effort, c.tier = h.effective(c)
		h.configure(c)
		return nil
	})
}

// switchAgent ends the conversation's agent of tool between runs, so the
// next message starts the new tool's agent, handed the turns so far.
func (h *Host) switchAgent(c *conversation, tool agent.Tool) error {
	if c.running || c.starting || c.queued != nil || len(c.waiting) > 0 || len(c.pending) > 0 || c.steering > 0 {
		return errors.New("a conversation switches its agent only between runs")
	}
	// A stopped run still aborting ends with its agent.
	c.aborting = false
	if c.cursor != "" {
		c.earlier = append(c.earlier, agio.Session{Tool: tool, Cursor: c.cursor})
	}
	if s := c.session; s != nil {
		go s.Close(closeGrace)
	}
	c.cursor, c.session, c.sentSettings, c.contextTokens = "", nil, agent.Settings{}, 0
	c.savedTurns, c.hasSavedTurns = 0, false
	c.handoff = len(c.turns) > 0 || len(c.earlier) > 0
	return nil
}

// configure applies the conversation's settings to its live agent. One
// goroutine at a time applies them, the latest first, so quick changes
// never land out of order.
func (h *Host) configure(c *conversation) {
	s := c.session
	if s == nil {
		return
	}
	c.wantSettings = h.settings(c)
	if c.configuring {
		return
	}
	c.configuring = true
	go func() {
		for {
			h.mu.Lock()
			want := c.wantSettings
			done := want == c.sentSettings || c.session != s
			if done {
				c.configuring = false
			}
			h.mu.Unlock()
			if done {
				return
			}
			err := s.Configure(context.Background(), want)
			// The next round reads what was sent, so it waits for this.
			applied := make(chan struct{})
			h.post(func() {
				c.sentSettings = want
				if err != nil {
					c.err = err.Error()
				}
				close(applied)
			})
			<-applied
		}
	}()
}

// maxInlineImage is the largest image sent inline rather than by path.
const maxInlineImage = 20 << 20

// inlineImage reads an attached image for models that accept images, or
// returns nil for anything else.
func inlineImage(path string) *agent.Image {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > maxInlineImage {
		return nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
	default:
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return nil
	}
	return &agent.Image{Path: path, Data: base64.StdEncoding.EncodeToString(data), MimeType: mime}
}
