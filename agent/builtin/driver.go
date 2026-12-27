// Package builtin is Agio's built-in minimalist coding agent, modeled after
// Microsoft FreeHand: a short runtime prompt, one shell tool, model-editable
// context in transcript.json, per-turn status meters and automatic context
// compaction, talking directly to OpenAI Chat Completions, OpenAI Responses,
// and Anthropic Messages endpoints.
package builtin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/shellenv"
)

// DefaultBaseURL is used when a ModelConfig leaves BaseURL empty.
const DefaultBaseURL = "https://api.openai.com/v1"

// DefaultEfforts are the reasoning efforts offered when a ModelConfig does not
// specify its own.
var DefaultEfforts = []string{"low", "medium", "high"}

const (
	defaultBashTimeout       = 120 * time.Second
	defaultToolOutputMaxChar = 32_000
	defaultCacheKeepalive    = 240 * time.Second
)

// ModelConfig configures one model offered by Driver.
type ModelConfig struct {
	// ID uniquely identifies this model within the built-in agent (for example
	// "<providerID>/<modelID>"). If empty, Model is used.
	ID string
	// Name is shown in the UI; defaults to Model.
	Name string
	// Provider groups models under the built-in agent (e.g. "OpenAI", "Local").
	Provider string
	// API selects the wire protocol; empty defaults to APIChat.
	API API
	// BaseURL is the API base URL; empty uses the protocol's default base URL.
	BaseURL string
	// APIKey is sent as the default credential when non-empty.
	APIKey string
	// Headers adds or overrides HTTP headers sent to the model endpoint.
	Headers map[string]string
	// Model is the remote model identifier sent in API requests.
	Model string
	// ContextWindow is the model's context window in tokens, 0 when unknown.
	ContextWindow int64
	// MaxTokens optionally bounds output tokens per response.
	MaxTokens int
	// Transport selects the Responses API transport: ""/"http" for HTTP SSE, or
	// "websocket"/"auto" to prefer WebSocket with automatic fallback to HTTP SSE.
	Transport string
	// Efforts are the accepted reasoning levels; nil uses DefaultEfforts.
	Efforts []string
	// DefaultEffort is the default reasoning level when Efforts is non-empty.
	DefaultEffort string
	// Images reports whether the model accepts inline images.
	Images bool
	// Pricing is what the model costs; nil looks the model up in the offline catalog, and a zero price says that it costs nothing. A cost the endpoint reports itself comes first.
	Pricing *ModelPricing
}

// pricing returns what the model costs, as far as that is known.
func (m ModelConfig) pricing() (ModelPricing, bool) {
	if m.Pricing != nil {
		return *m.Pricing, true
	}
	spec, ok := LookupModelSpec(m.Provider, m.Model)
	return spec.Pricing, ok && spec.Pricing != (ModelPricing{})
}

func (m ModelConfig) resolvedAPI() API {
	return resolveAPI(m.API, m.Model)
}

func (m ModelConfig) id() string {
	if id := strings.TrimSpace(m.ID); id != "" {
		return id
	}
	return strings.TrimSpace(m.Model)
}

func (m ModelConfig) displayName() string {
	if name := strings.TrimSpace(m.Name); name != "" {
		return name
	}
	return strings.TrimSpace(m.Model)
}

func (m ModelConfig) contextWindow() int64 {
	if m.ContextWindow > 0 {
		return m.ContextWindow
	}
	if spec, ok := LookupModelSpec(m.Provider, m.Model); ok {
		return spec.ContextWindow
	}
	return 0
}

func (m ModelConfig) endpoint() string {
	base := strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

// Driver implements agent.Driver for Agio's built-in minimalist agent.
type Driver struct {
	// Models returns the models currently available to the built-in agent.
	Models func() []ModelConfig
	// Identity opens the system prompt by saying who the agent is, such as "You
	// are Ada, a personal assistant."; empty says it is a coding agent. How the
	// harness works always follows. Sessions do not store it, so a resumed one
	// uses the current value.
	Identity string
	// SessionsDir is where session directories (transcript.json, journal.jsonl,
	// log/outputs/, .state/) live. Empty falls back to a subdirectory of the
	// user cache directory or os.TempDir().
	SessionsDir string
	// Env is the base login environment for shell commands and stdio MCP
	// servers; nil falls back to shellenv.Load().
	Env []string
	// Client is the HTTP client used for model API calls; nil uses a dedicated
	// client with connection and response-header timeouts and no total request
	// timeout so long streaming turns are not cut off.
	Client *http.Client
	// StreamIdleTimeout bounds how long an SSE stream may go without meaningful
	// progress before it is aborted and handed to retry logic; zero uses 5m.
	StreamIdleTimeout time.Duration
	// BashTimeout is the default command timeout when a bash call omits
	// timeout_s; zero uses 120s.
	BashTimeout time.Duration
	// ToolOutputMaxChar bounds tool output kept in transcript.json (truncated
	// in the middle with a pointer to the full output file); zero uses 32000.
	ToolOutputMaxChar int
	// MaxTurns bounds ReAct iterations per user message; zero is unlimited.
	MaxTurns int
	// MaxCostUSD bounds cumulative session spend in USD; zero is unlimited.
	// Checked before each model call and before Anthropic cache keepalive pings.
	MaxCostUSD float64
	// CacheKeepalive is the interval between Anthropic prompt-cache keepalive
	// pings while a bash command runs. Zero defaults to 240s; a negative value
	// disables keepalive.
	CacheKeepalive time.Duration
	// AutoCompact enables proactive context compaction before reaching the
	// context window edge. Nil defaults to true; when false, compaction only
	// runs as a last resort near the window edge or on API overflow errors.
	AutoCompact *bool
	// ProgressUpdates appends brief progress guidance to the system prompt and
	// injects gentle [harness] reminders during long silent tool loops.
	ProgressUpdates bool
	// CallTraceDir, when set to a path outside the session directory, records
	// deduplicated append-only call traces (blobs.jsonl + requests.jsonl) under
	// <CallTraceDir>/<cursor>/.
	CallTraceDir string
	// ShellEnvPolicy optionally filters environment variables exposed to bash
	// subprocesses while keeping AGIO_SESSION and explicit Set entries. Nil
	// preserves the full session environment.
	ShellEnvPolicy *ShellEnvPolicy
	// ApproveTool, when set, decides whether each shell command and MCP tool
	// call may run; an error keeps it from running and is what the model reads
	// instead of a result. It is called after the call's ToolStart event and
	// before PreBash hooks, may block, such as on a user, and must return once
	// ctx ends. It must not wait for the session's Abort or Close.
	ApproveTool func(ctx context.Context, call ToolCall) error
	// Tools are functions of the application that the model can call.
	Tools []HostTool
	// Hooks optionally configures shell commands run at session lifecycle points
	// (OnSessionStart, PreBash, PostBash, PostTurn).
	Hooks *HooksConfig
	// MCPDiscovery selects how MCP tools are exposed to the model: "" or "eager"
	// injects all tool schemas upfront; "lazy" exposes a single lightweight mcp
	// meta-tool for on-demand schema discovery and invocation.
	MCPDiscovery string

	// Internal overrides used by tests to shorten progress reminder thresholds.
	progressSilentTurns int
	progressSilentDur   time.Duration

	envMu   sync.RWMutex
	hostEnv []string
}

// Tool implements agent.Driver.
func (d *Driver) Tool() agent.Tool { return agent.Builtin }

// SetEnv records the login shell environment discovered by host.Host.
func (d *Driver) SetEnv(env []string) {
	d.envMu.Lock()
	d.hostEnv = slices.Clone(env)
	d.envMu.Unlock()
}

func (d *Driver) baseEnv() []string {
	if d.Env != nil {
		return slices.Clone(d.Env)
	}
	d.envMu.RLock()
	env := d.hostEnv
	d.envMu.RUnlock()
	if env != nil {
		return slices.Clone(env)
	}
	return shellenv.Load()
}

func (d *Driver) models() []ModelConfig {
	if d.Models == nil {
		return nil
	}
	raw := d.Models()
	out := make([]ModelConfig, 0, len(raw))
	for _, m := range raw {
		if strings.TrimSpace(m.Model) == "" {
			continue
		}
		if m.ContextWindow <= 0 {
			m.ContextWindow = m.contextWindow()
		}
		out = append(out, m)
	}
	return out
}

func (d *Driver) lookupModel(id string) (ModelConfig, bool) {
	models := d.models()
	for _, m := range models {
		if m.id() == id {
			return m, true
		}
	}
	if id == "" && len(models) > 0 {
		return models[0], true
	}
	return ModelConfig{}, false
}

// Catalog implements agent.Driver.
func (d *Driver) Catalog(context.Context, string) (agent.Catalog, error) {
	configs := d.models()
	var cat agent.Catalog
	for i, c := range configs {
		efforts := c.Efforts
		defEffort := c.DefaultEffort
		if efforts == nil {
			efforts = DefaultEfforts
			if defEffort == "" {
				defEffort = "medium"
			}
		}
		m := agent.Model{
			Tool:          agent.Builtin,
			ID:            c.id(),
			Name:          c.displayName(),
			Provider:      strings.TrimSpace(c.Provider),
			Efforts:       slices.Clone(efforts),
			DefaultEffort: defEffort,
			ContextWindow: c.ContextWindow,
			Images:        c.Images,
			Default:       i == 0,
		}
		cat.Models = append(cat.Models, m)
	}
	if len(cat.Models) > 0 {
		cat.Model = cat.Models[0].ID
		cat.Effort = cat.Models[0].DefaultEffort
	}
	return cat, nil
}

func (d *Driver) sessionsRoot() (string, error) {
	if d.SessionsDir != "" {
		return d.SessionsDir, nil
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, agent.Client.Title, "sessions"), nil
	}
	return filepath.Join(os.TempDir(), agent.Client.Name+"-sessions"), nil
}

func (d *Driver) sessionDir(cursor string) (string, error) {
	if cursor == "" || strings.ContainsAny(cursor, `/\`) || cursor == "." || cursor == ".." {
		return "", fmt.Errorf("invalid session cursor: %q", cursor)
	}
	root, err := d.sessionsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, cursor), nil
}

// Start implements agent.Driver.
func (d *Driver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	if o.Dir == "" {
		return nil, agent.Info{}, errors.New("a working directory is required")
	}
	if err := checkHostTools(d.Tools); err != nil {
		return nil, agent.Info{}, err
	}
	mc, ok := d.lookupModel(o.Settings.Model)
	if !ok {
		return nil, agent.Info{}, fmt.Errorf("built-in model %q is not configured", o.Settings.Model)
	}
	cursor := o.Cursor
	if cursor == "" {
		cursor = newCursor()
	}
	dir, err := d.sessionDir(cursor)
	if err != nil {
		return nil, agent.Info{}, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "log", "outputs"), 0o755); err != nil {
		return nil, agent.Info{}, err
	}
	if err := os.MkdirAll(filepath.Join(dir, ".state"), 0o755); err != nil {
		return nil, agent.Info{}, err
	}

	env := agent.MergeEnv(d.baseEnv(), o.Env)
	env = append(env, "AGIO_SESSION="+dir)
	bashEnv := applyShellEnvPolicy(env, d.ShellEnvPolicy)

	mcpHub := startMCP(context.Background(), o.MCPServers, o.Dir, env)

	providers := newProviderSet(d.httpClient(), d.streamIdleTimeout())
	targetAPI := mc.resolvedAPI()

	s := &session{
		driver:      d,
		cursor:      cursor,
		dir:         o.Dir,
		root:        dir,
		env:         env,
		bashEnv:     bashEnv,
		extraSystem: o.SystemPrompt,
		skills:      slices.Clone(o.Skills),
		settings:    agent.Settings{Model: mc.id(), Effort: o.Settings.Effort, Tier: o.Settings.Tier},
		mcp:         mcpHub,
		mcpLazy:     d.mcpLazy(),
		hooks:       d.Hooks,
		hostTools:   slices.Clone(d.Tools),
		callTrace:   newCallTracer(d.CallTraceDir, cursor, dir),
		emit:        agent.NewEmitter(onEvent),
		onExit:      onExit,
		meta:        sessionMeta{API: targetAPI, StartTime: time.Now().Unix()},
		httpCli:     d.httpClient(),
		bashLimit:   d.bashTimeout(),
		maxOut:      d.toolOutputMaxChar(),
		providers:   providers,
	}
	s.loadState(targetAPI)
	s.meta.MCPWarnings = mcpHub.warningLines()
	if s.hooks != nil && len(s.hooks.OnSessionStart) > 0 {
		warnings := runAdvisoryHooks(context.Background(), s.hooks, s.hooks.OnSessionStart, o.Dir, env, hookPayload{
			Event:   "session_start",
			Session: cursor,
			WorkDir: o.Dir,
		})
		s.notes = append(s.notes, warnings...)
	}
	if err := s.saveTranscript(true); err != nil {
		mcpHub.Close()
		return nil, agent.Info{}, err
	}
	s.saveMeta()
	s.emit.Open()

	info := agent.Info{
		Cursor:        cursor,
		Settings:      s.settings,
		ContextWindow: mc.contextWindow(),
		ContextTokens: s.meta.LastContextTokens,
	}
	return s, info, nil
}

// History implements agent.Driver.
func (d *Driver) History(cursor, _ string) ([]agent.Event, error) {
	dir, err := d.sessionDir(cursor)
	if err != nil {
		return nil, err
	}
	return readJournal(filepath.Join(dir, "journal.jsonl"))
}

func (d *Driver) httpClient() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return defaultHTTPCli
}

func (d *Driver) streamIdleTimeout() time.Duration {
	if d.StreamIdleTimeout > 0 {
		return d.StreamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

func (d *Driver) autoCompact() bool {
	return d.AutoCompact == nil || *d.AutoCompact
}

func (d *Driver) mcpLazy() bool {
	return strings.EqualFold(strings.TrimSpace(d.MCPDiscovery), "lazy")
}

func (d *Driver) bashTimeout() time.Duration {
	if d.BashTimeout > 0 {
		return d.BashTimeout
	}
	return defaultBashTimeout
}

func (d *Driver) toolOutputMaxChar() int {
	if d.ToolOutputMaxChar > 0 {
		return d.ToolOutputMaxChar
	}
	return defaultToolOutputMaxChar
}

func (d *Driver) cacheKeepalive() time.Duration {
	if d.CacheKeepalive < 0 {
		return 0
	}
	if d.CacheKeepalive > 0 {
		return d.CacheKeepalive
	}
	return defaultCacheKeepalive
}

func newCursor() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
