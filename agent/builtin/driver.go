// Package builtin is Agio's built-in minimalist coding agent, modeled after
// Microsoft FreeHand: a short runtime prompt, one shell tool, model-editable
// context in transcript.json, per-turn status meters and automatic context
// compaction, talking directly to OpenAI-compatible Chat Completions endpoints.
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

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/shellenv"
)

// DefaultBaseURL is used when a ModelConfig leaves BaseURL empty.
const DefaultBaseURL = "https://api.openai.com/v1"

// DefaultEfforts are the reasoning efforts offered when a ModelConfig does not
// specify its own.
var DefaultEfforts = []string{"low", "medium", "high"}

const (
	defaultBashTimeout       = 120 * time.Second
	defaultToolOutputMaxChar = 32_000
)

// ModelConfig configures one OpenAI-compatible model offered by Driver.
type ModelConfig struct {
	// ID uniquely identifies this model within the built-in agent (for example
	// "<providerID>/<modelID>"). If empty, Model is used.
	ID string
	// Name is shown in the UI; defaults to Model.
	Name string
	// Provider groups models under the built-in agent (e.g. "OpenAI", "Local").
	Provider string
	// BaseURL is the OpenAI-compatible base URL; empty uses DefaultBaseURL.
	BaseURL string
	// APIKey is sent as a Bearer token when non-empty.
	APIKey string
	// Model is the remote model identifier sent in chat completion requests.
	Model string
	// ContextWindow is the model's context window in tokens, 0 when unknown.
	ContextWindow int64
	// Efforts are the accepted reasoning levels; nil uses DefaultEfforts.
	Efforts []string
	// DefaultEffort is the default reasoning level when Efforts is non-empty.
	DefaultEffort string
	// Images reports whether the model accepts inline images.
	Images bool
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
	// SessionsDir is where session directories (transcript.json, journal.jsonl,
	// log/outputs/, .state/) live. Empty falls back to a subdirectory of the
	// user cache directory or os.TempDir().
	SessionsDir string
	// Env is the base login environment for shell commands and stdio MCP
	// servers; nil falls back to shellenv.Load().
	Env []string
	// Client is the HTTP client used for model API calls; nil uses
	// http.DefaultClient.
	Client *http.Client
	// BashTimeout is the default command timeout when a bash call omits
	// timeout_s; zero uses 120s.
	BashTimeout time.Duration
	// ToolOutputMaxChar bounds tool output kept in transcript.json (truncated
	// in the middle with a pointer to the full output file); zero uses 32000.
	ToolOutputMaxChar int
	// MaxTurns bounds ReAct iterations per user message; zero is unlimited.
	MaxTurns int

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

	mcpHub, err := startMCP(context.Background(), o.MCPServers, o.Dir, env)
	if err != nil {
		return nil, agent.Info{}, err
	}

	s := &session{
		driver:    d,
		cursor:    cursor,
		dir:       o.Dir,
		root:      dir,
		env:       env,
		settings:  agent.Settings{Model: mc.id(), Effort: o.Settings.Effort, Tier: o.Settings.Tier},
		system:    buildSystemPrompt(dir, o.Dir, o.SystemPrompt, o.Skills, mcpHub),
		mcp:       mcpHub,
		emit:      agent.NewEmitter(onEvent),
		onExit:    onExit,
		meta:      sessionMeta{StartTime: time.Now().Unix()},
		httpCli:   d.httpClient(),
		bashLimit: d.bashTimeout(),
		maxOut:    d.toolOutputMaxChar(),
	}
	s.loadState()
	if err := s.saveTranscript(true); err != nil {
		mcpHub.Close()
		return nil, agent.Info{}, err
	}
	s.saveMeta()
	s.emit.Open()

	info := agent.Info{
		Cursor:        cursor,
		Settings:      s.settings,
		ContextWindow: mc.ContextWindow,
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
	return http.DefaultClient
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

func newCursor() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
