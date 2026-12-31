// Package host runs conversations with coding agents in this process. It
// finds the agent CLIs on the login PATH, starts a conversation's agent with
// its first message and folds what the agent reports into turns. A Host is
// an agio.Backend: show it directly in a single-process application, or
// serve it to other processes with package wire.
package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/internal/childproc"
	"github.com/nsgo-dev/nsgo-agio/quota"
)

// publishInterval coalesces change reports, so a streamed reply reaches
// watchers about 30 times a second.
const publishInterval = 33 * time.Millisecond

// closeGrace is how long a closing agent may take before its process group
// is terminated.
const closeGrace = 3 * time.Second

// defaultHistoryConcurrency caps parallel history loads when Options.HistoryConcurrency <= 0.
const defaultHistoryConcurrency = 4

// Options configure a Host.
type Options struct {
	// Env is the agents' environment; nil reads the login shell's.
	Env []string
	// Tools are the CLIs looked for, in the order models list; nil is
	// agent.Tools.
	Tools []agent.Tool
	// Disabled are tools turned off from the start, DisabledModels model
	// keys (agent.Key), and LastModel the model key last used before this
	// run, which new conversations start on while it is offered.
	Disabled       []agent.Tool
	DisabledModels []string
	LastModel      string
	// ReadQuota reads an account's limits, such as quota.Reader; nil reads
	// none.
	ReadQuota func(ctx context.Context, env []string, p quota.Provider) (quota.Usage, error)
	// Quotas are the accounts whose limits are polled and emitted in
	// State.Quotas. When empty, no quota accounts are polled or emitted.
	Quotas []quota.Provider
	// Drivers replace looking for a tool's CLI, such as for tests or a
	// driver of the application's own.
	Drivers map[agent.Tool]agent.Driver
	// Dir is where a conversation created without a directory works;
	// empty refuses such conversations.
	Dir string
	// SystemPrompt is appended to every agent's system prompt, before a
	// conversation's own.
	SystemPrompt string
	// Skills are skill directories, each holding SKILL.md, offered to
	// every agent beside a conversation's own.
	Skills []string
	// MCPServers are offered to every agent beside a conversation's own,
	// which replace them by name.
	MCPServers []agent.MCPServer
	// NoMemory turns off the memory agents keep across sessions where
	// their CLI can: Claude Code's and CodeBuddy Code's auto memory and
	// Codex's memories. Drivers given in Drivers are left as they are.
	NoMemory bool
	// NoBuiltinSkills turns off the built-in and cloud-synced skills
	// agents load by default where their CLI can without hiding user or
	// host skills: Claude Code and Codex. Drivers given in Drivers are
	// left as they are.
	NoBuiltinSkills bool
	// NoAttribution turns off the attribution Claude Code adds to the
	// commits and pull requests it writes. The other CLIs, and drivers
	// given in Drivers, are left as they are.
	NoAttribution bool
	// StateDir is where the agents' process groups are recorded while
	// they run. New first terminates those an earlier process left
	// running there, such as after a crash, so a resumed session never has
	// two agents writing it. Empty records nothing.
	StateDir string
	// Home is where catalogs are read and paths shortened to ~; empty is
	// the user's home directory.
	Home string
	// Now is the clock, time.Now when nil.
	Now func() time.Time
	// HistoryConcurrency bounds how many conversations read saved history
	// concurrently. Zero or negative defaults to 4.
	HistoryConcurrency int
	// LazyHistory defers reading saved history for resumed conversations
	// until LoadHistory is called or an agent handoff needs earlier turns.
	LazyHistory bool
}

// Host runs conversations in this process. All its state is guarded by mu;
// what agents report is queued and applied in order by one goroutine, so
// their callbacks never wait for the host.
type Host struct {
	opts Options

	mu             sync.Mutex
	discovering    int
	rediscover     bool
	tools          map[agent.Tool]*toolInfo
	disabled       map[agent.Tool]bool
	models         map[string]bool // turned off
	disabledByTool map[agent.Tool][]string
	lastModel      string
	// env is the login environment once read.
	env           []string
	enabledQuotas []quota.Provider
	quotas        map[quota.Provider]*quotaState
	conversations []*conversation
	convByID      map[string]*conversation
	closed        bool
	historySem    chan struct{}

	queueMu sync.Mutex
	queue   []func()
	wake    chan struct{}

	watchMu   sync.Mutex
	watchers  map[int]func()
	nextWatch int
	kick      chan struct{}
	done      chan struct{}
}

// New starts a host and looks for its agent CLIs in the background.
func New(o Options) *Host {
	if o.Tools == nil {
		o.Tools = agent.Tools
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Home == "" {
		o.Home, _ = os.UserHomeDir()
	}
	concurrency := o.HistoryConcurrency
	if concurrency <= 0 {
		concurrency = defaultHistoryConcurrency
	}
	h := &Host{opts: o, tools: map[agent.Tool]*toolInfo{}, disabled: map[agent.Tool]bool{},
		models: map[string]bool{}, disabledByTool: map[agent.Tool][]string{}, lastModel: o.LastModel, enabledQuotas: canonicalQuotas(o.Quotas), quotas: map[quota.Provider]*quotaState{}, convByID: map[string]*conversation{}, wake: make(chan struct{}, 1),
		historySem: make(chan struct{}, concurrency),
		watchers:   map[int]func(){}, kick: make(chan struct{}, 1), done: make(chan struct{})}
	if o.StateDir != "" {
		// Without the directory agents still run; only a crash's leftovers
		// go unnoticed.
		childproc.Record(o.StateDir)
	}
	for _, tool := range o.Disabled {
		h.disabled[tool] = true
	}
	for _, key := range o.DisabledModels {
		h.models[key] = true
	}
	h.rebuildDisabledByTool()
	go h.loop()
	go h.publish()
	h.Discover()
	h.watchQuotas()
	return h
}

// post queues fn to run under the lock after what is already queued. It
// never blocks, so agents' callbacks may call it from anywhere.
func (h *Host) post(fn func()) {
	h.queueMu.Lock()
	h.queue = append(h.queue, fn)
	h.queueMu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Host) rebuildDisabledByTool() {
	clear(h.disabledByTool)
	for key := range h.models {
		kt, id := agent.ParseKey(key)
		h.disabledByTool[kt] = append(h.disabledByTool[kt], id)
	}
	for _, list := range h.disabledByTool {
		slices.Sort(list)
	}
}

func (h *Host) loop() {
	var scratch []func()
	for {
		select {
		case <-h.wake:
		case <-h.done:
			return
		}
		for {
			h.queueMu.Lock()
			batch := h.queue
			h.queue = scratch[:0]
			h.queueMu.Unlock()
			if len(batch) == 0 {
				scratch = batch
				break
			}
			h.mu.Lock()
			for _, fn := range batch {
				fn()
			}
			h.mu.Unlock()
			clear(batch)
			scratch = batch[:0]
			h.changed()
		}
	}
}

// do runs fn under the lock and reports the change.
func (h *Host) do(fn func() error) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errClosed
	}
	err := fn()
	h.mu.Unlock()
	h.changed()
	return err
}

// changed tells watchers, coalescing reports close together.
func (h *Host) changed() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

func (h *Host) publish() {
	timer := time.NewTimer(publishInterval)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		select {
		case <-h.kick:
		case <-h.done:
			return
		}
		h.watchMu.Lock()
		fns := make([]func(), 0, len(h.watchers))
		for _, fn := range h.watchers {
			fns = append(fns, fn)
		}
		h.watchMu.Unlock()
		for _, fn := range fns {
			fn()
		}
		timer.Reset(publishInterval)
		select {
		case <-timer.C:
		case <-h.done:
			return
		}
	}
}

// Watch implements agio.Backend.
func (h *Host) Watch(fn func()) (stop func()) {
	h.watchMu.Lock()
	id := h.nextWatch
	h.nextWatch++
	h.watchers[id] = fn
	h.watchMu.Unlock()
	return func() {
		h.watchMu.Lock()
		delete(h.watchers, id)
		h.watchMu.Unlock()
	}
}

// State implements agio.Backend.
func (h *Host) State() agio.State { return h.state(true) }

// StateSummary implements agio.StateReader.
func (h *Host) StateSummary() agio.State { return h.state(false) }

func (h *Host) state(withTurns bool) agio.State {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := agio.State{
		Discovering: h.discovering > 0,
		LastModel:   h.lastModel,
	}
	if len(h.opts.Tools) > 0 {
		totalDisabled := 0
		for _, tool := range h.opts.Tools {
			totalDisabled += len(h.disabledByTool[tool])
		}
		var disabledBuf []string
		if totalDisabled > 0 {
			disabledBuf = make([]string, totalDisabled)
		}
		dOff := 0
		s.Tools = make([]agio.Tool, len(h.opts.Tools))
		for i, tool := range h.opts.Tools {
			t := agio.Tool{Tool: tool}
			if info := h.tools[tool]; info != nil {
				t = info.state(tool)
			}
			t.Disabled = h.disabled[tool]
			if off := h.disabledByTool[tool]; len(off) > 0 {
				copy(disabledBuf[dOff:], off)
				t.DisabledModels = disabledBuf[dOff : dOff+len(off) : dOff+len(off)]
				dOff += len(off)
			}
			s.Tools[i] = t
		}
	}
	s.Quotas = h.quotaStates()
	if n := len(h.conversations); n > 0 {
		s.Conversations = make([]*agio.Conversation, n)
		convsBuf := make([]agio.Conversation, n)
		lastTurnCount := 0
		for _, c := range h.conversations {
			if c.lastTurn != nil {
				lastTurnCount++
			}
		}
		var lastTurnsBuf []agio.TurnSummary
		if lastTurnCount > 0 {
			lastTurnsBuf = make([]agio.TurnSummary, lastTurnCount)
		}
		ltIdx := 0
		for i, c := range h.conversations {
			var lt *agio.TurnSummary
			if c.lastTurn != nil {
				lastTurnsBuf[ltIdx] = *c.lastTurn
				lt = &lastTurnsBuf[ltIdx]
				ltIdx++
			}
			h.snapshotInto(&convsBuf[i], c, lt, withTurns)
			s.Conversations[i] = &convsBuf[i]
		}
	}
	return s
}

// Close implements agio.Backend: it closes every agent, waiting for them to
// exit or be terminated.
func (h *Host) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	var sessions []agent.Session
	for _, c := range h.conversations {
		if c.session != nil {
			sessions = append(sessions, c.session)
		}
	}
	var closers []io.Closer
	for _, info := range h.tools {
		if info != nil {
			if closer, ok := info.driver.(io.Closer); ok {
				closers = append(closers, closer)
			}
		}
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(func() { s.Close(closeGrace) })
	}
	for _, closer := range closers {
		wg.Go(func() { _ = closer.Close() })
	}
	wg.Wait()
	close(h.done)
	return nil
}

var (
	errClosed         = errors.New("the host is closed")
	errNoConversation = errors.New("no such conversation")
	errEmpty          = errors.New("empty message")
)

// Create implements agio.Backend.
func (h *Host) Create(o agio.Create) (string, error) {
	var id string
	err := h.do(func() error {
		if o.Dir == "" {
			o.Dir = h.opts.Dir
		}
		if o.Dir == "" {
			return errors.New("a conversation needs a directory")
		}
		if info, err := os.Stat(o.Dir); err != nil || !info.IsDir() {
			return errors.New("not a directory: " + o.Dir)
		}
		resumed := o.Cursor != "" || len(o.Earlier) > 0
		if resumed && o.Model == "" {
			return errors.New("resuming a session needs its model")
		}
		skills := joinSkills(h.opts.Skills, o.Skills)
		for _, skill := range skills {
			if err := agent.CheckSkill(skill); err != nil {
				return err
			}
		}
		servers, err := agent.JoinMCPServers(h.opts.MCPServers, o.MCPServers)
		if err != nil {
			return err
		}
		if err := agent.CheckEnv(o.Env); err != nil {
			return err
		}
		now := h.opts.Now()
		created, updated := o.Created, o.Updated
		if created.IsZero() {
			created = now
		}
		if updated.IsZero() {
			updated = created
		}
		c := &conversation{id: newID(), title: o.Title, dir: o.Dir, system: joinPrompts(h.opts.SystemPrompt, o.SystemPrompt), skills: skills, mcp: servers, env: maps.Clone(o.Env), model: o.Model, effort: o.Effort, tier: o.Tier,
			cursor: o.Cursor, earlier: slices.Clone(o.Earlier), bound: resumed, created: created, updated: updated, loaded: !resumed,
			handoff: o.Cursor == "" && len(o.Earlier) > 0}
		h.conversations = slices.Insert(h.conversations, 0, c)
		h.convByID[c.id] = c
		if !h.opts.LazyHistory {
			h.loadHistory(c)
		}
		id = c.id
		return nil
	})
	return id, err
}

// Remove implements agio.Backend.
func (h *Host) Remove(id string) error {
	var session agent.Session
	err := h.do(func() error {
		i := slices.IndexFunc(h.conversations, func(c *conversation) bool { return c.id == id })
		if i < 0 {
			return errNoConversation
		}
		c := h.conversations[i]
		h.conversations = slices.Delete(h.conversations, i, i+1)
		delete(h.convByID, id)
		c.stopGen++
		c.pending, c.steered = nil, nil
		session, c.session, c.removed = c.session, nil, true
		return nil
	})
	if session != nil {
		go session.Close(closeGrace)
	}
	return err
}

func (h *Host) find(id string) *conversation {
	return h.convByID[id]
}

func newID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// titleFromPrompt uses the first nonempty line, shortened for a list.
func titleFromPrompt(prompt string) string {
	for line := range strings.Lines(prompt) {
		if line = strings.TrimSpace(line); line != "" {
			r := []rune(line)
			if len(r) > 60 {
				return strings.TrimSpace(string(r[:60])) + "…"
			}
			return line
		}
	}
	return ""
}

// joinPrompts separates the nonempty prompts with a blank line.
func joinPrompts(prompts ...string) string {
	var parts []string
	for _, p := range prompts {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n\n")
}

// joinSkills lists each skill directory once, in order.
func joinSkills(lists ...[]string) []string {
	var skills []string
	for _, list := range lists {
		for _, skill := range list {
			if skill = filepath.Clean(skill); !slices.Contains(skills, skill) {
				skills = append(skills, skill)
			}
		}
	}
	return skills
}

// background runs fn off the lock with a fresh context.
func background(fn func(ctx context.Context)) { go fn(context.Background()) }
