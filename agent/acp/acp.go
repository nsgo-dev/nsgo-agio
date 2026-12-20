// Package acp runs agents speaking the Agent Client Protocol, JSON-RPC 2.0
// over stdio, as agent.Drivers. A Spec describes one agent CLI; its own
// package locates the executable. Sessions run in the agent's most
// permissive mode and approve every permission request, as Agio's other
// agents run with full access.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/internal/childproc"
)

// Spec describes an agent CLI speaking ACP.
type Spec struct {
	Tool agent.Tool
	// Provider groups the agent's models.
	Provider string
	// Args start the CLI's ACP server, such as --acp.
	Args []string
	// Modes are mode IDs that skip permission prompts, most permissive
	// first; a session selects the first one the agent offers.
	Modes []string
	// AppendSystemPrompt is the CLI's option appending to its system
	// prompt, such as --append-system-prompt. Without one, sessions ask
	// for it in _meta.systemPrompt.append, as Claude Code's adapter reads.
	AppendSystemPrompt string
	// PluginDir is the CLI's option loading a plugin directory for one
	// session, such as --plugin-dir; sessions give their skills to it as
	// agent.PluginDir lays them out. Without one, the system prompt lists the skills and where their SKILL.md is, as agent.SkillIndex writes.
	PluginDir string
	// SystemPromptMeta, when set, nests the _meta.systemPrompt.append
	// request under its own key, as Antigravity reads it.
	SystemPromptMeta string
	// SystemPrompt is appended to every session's system prompt, beside any
	// StartOptions.SystemPrompt, without affecting Catalog.
	SystemPrompt string
	// SessionMeta is the _meta every session request carries, such as fx
	// asking to keep the user's own MCP servers.
	SessionMeta map[string]any
	// AuthMethod is the method authenticated with before any session when
	// the agent offers it, reusing the sign-in the CLI keeps.
	AuthMethod string
	// NoMemoryEnv is added to the environment of a driver turning off the
	// memory the CLI keeps across sessions, such as CodeBuddy Code's auto
	// memory.
	NoMemoryEnv []string
	// Options are configuration option values sessions select when the
	// agent offers them, such as Kiro's autopilot.
	Options map[string]string
	// HTTPMCP passes MCP servers over HTTP to an agent that reaches them
	// without declaring it, as Antigravity does.
	HTTPMCP bool
	// FastSuffix ends the IDs of models that run another model in its fast
	// mode, as OpenCode lists them; Agio offers them as that model's fast
	// tier.
	FastSuffix string
}

// Driver runs an ACP agent CLI as an agent.Driver.
type Driver struct {
	Spec
	// Path runs the CLI after PathArgs, such as Bun running its script.
	Path     string
	PathArgs []string
	Env      []string
	// NoMemory adds Spec.NoMemoryEnv to the CLI's environment.
	NoMemory bool
	// PoolHistory keeps an idle-expiring ACP process warm across History
	// calls. Close releases it.
	PoolHistory bool

	historyIdle   time.Duration
	historyRunMu  sync.Mutex
	historyMu     sync.Mutex
	historyConn   *historyConn
	historyInUse  bool
	historyClosed bool
	historyTimer  *time.Timer
	historyGen    uint64
}

// Script is the CLI's own executable or script, as shown to the user.
func (d *Driver) Script() string {
	if n := len(d.PathArgs); n > 0 {
		return d.PathArgs[n-1]
	}
	return d.Path
}

func (d *Driver) Tool() agent.Tool { return d.Spec.Tool }

func (d *Driver) name() string { return d.Spec.Tool.Name() }

func (d *Driver) command(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(d.Path, append(append(append([]string{}, d.PathArgs...), d.Args...), args...)...)
	cmd.Dir, cmd.Env = dir, d.Env
	if d.NoMemory {
		cmd.Env = append(cmd.Environ(), d.NoMemoryEnv...)
	}
	return cmd
}

func (d *Driver) connect(dir string, args []string, env map[string]string, setup func(*conn), onExit func(error)) (*conn, error) {
	cmd := d.command(dir, args...)
	cmd.Env = agent.MergeEnv(cmd.Environ(), env)
	return dial(cmd, d.name(), setup, onExit)
}

func (d *Driver) canAuth(c *conn) bool {
	return d.AuthMethod != "" && slices.Contains(c.authMethods, d.AuthMethod)
}

func (d *Driver) authenticate(c *conn) error {
	if !d.canAuth(c) {
		return nil
	}
	if err := c.callInto(context.Background(), "authenticate", map[string]any{"methodId": d.AuthMethod}, nil); err != nil {
		return d.explain(fmt.Errorf("%w: %w", errSignIn, err))
	}
	return nil
}

// dial starts the CLI in dir and authenticates with the Spec's method when
// the agent offers it.
func (d *Driver) dial(dir string, args []string, env map[string]string, setup func(*conn), onExit func(error)) (*conn, error) {
	c, err := d.connect(dir, args, env, setup, onExit)
	if err != nil {
		return nil, err
	}
	if err := d.authenticate(c); err != nil {
		go c.proc.Close(3 * time.Second)
		return nil, err
	}
	return c, nil
}

// Version runs the CLI with --version and returns the first version-like
// field of its output.
func (d *Driver) Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.Path, append(append([]string{}, d.PathArgs...), "--version")...)
	childproc.HideConsole(cmd)
	cmd.Env = d.Env
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	for _, field := range strings.Fields(string(out)) {
		if v := strings.TrimPrefix(field, "v"); v != "" && v[0] >= '0' && v[0] <= '9' {
			return v, nil
		}
	}
	return "", fmt.Errorf("unrecognized %s version %q", d.name(), out)
}

// errSignIn reports a failed authenticate request.
var errSignIn = errors.New("sign-in failed")

// explain asks for a sign-in the agent needs, which Agio cannot offer.
func (d *Driver) explain(err error) error {
	if authRequired(err) || errors.Is(err, errSignIn) {
		return fmt.Errorf("sign in to %s in a terminal first: %w", d.name(), err)
	}
	return err
}

// maxProbedModels bounds the models whose reasoning levels Catalog reads.
const maxProbedModels = 32

// Catalog opens a session in dir and reads its models. ACP reports the
// reasoning levels of the selected model only, so the probe selects each
// model in turn, then restores the one selected before. The session is
// never prompted.
func (d *Driver) Catalog(ctx context.Context, dir string) (agent.Catalog, error) {
	c, err := d.dial(dir, nil, nil, nil, nil)
	if err != nil {
		return agent.Catalog{}, err
	}
	defer c.proc.Close(time.Second)
	st := state{fast: d.FastSuffix}
	if err := c.callInto(ctx, "session/new", d.withMeta(newSession(dir, nil), ""), &st); err != nil {
		return agent.Catalog{}, d.explain(err)
	}
	choices, current := st.models()
	var listed []choice
	fast := map[string]bool{}
	for _, m := range choices {
		if base, ok := st.fastBase(choices, m.Value); ok {
			fast[base] = true
		} else {
			listed = append(listed, m)
		}
	}
	shown := current
	if base, ok := st.fastBase(choices, current); ok {
		shown = base
	}
	efforts := map[string][]string{shown: st.efforts()}
	if model := st.option(categoryModel); model != nil && st.option(categoryThought) != nil {
		selected := current
		for i, m := range listed {
			if m.Value == shown || i >= maxProbedModels {
				continue
			}
			if st.set(ctx, c, model.ID, m.Value) != nil {
				break
			}
			selected = m.Value
			efforts[m.Value] = st.efforts()
		}
		if selected != current {
			st.set(ctx, c, model.ID, current)
		}
	}
	var catalog agent.Catalog
	for _, m := range listed {
		model := agent.Model{Tool: d.Spec.Tool, ID: m.Value, Name: firstNonEmpty(m.Name, m.Value), Provider: d.Provider,
			Detail: m.Description, Images: c.caps.PromptCapabilities.Image, Efforts: efforts[m.Value]}
		model.DefaultEffort = defaultEffort(model.Efforts)
		if fast[m.Value] {
			model.Tiers = []agent.Tier{fastTier}
		}
		if m.Value == shown {
			model.Default = true
			catalog.Model, catalog.Effort = model.ID, model.DefaultEffort
		}
		catalog.Models = append(catalog.Models, model)
	}
	if catalog.Model == "" && len(catalog.Models) > 0 {
		catalog.Model, catalog.Effort = catalog.Models[0].ID, catalog.Models[0].DefaultEffort
	}
	return catalog, nil
}

// defaultEffort prefers high reasoning, then medium, as for Claude Code.
func defaultEffort(levels []string) string {
	for _, preferred := range []string{"high", "medium"} {
		for _, level := range levels {
			if level == preferred {
				return level
			}
		}
	}
	if len(levels) > 0 {
		return levels[0]
	}
	return ""
}

func newSession(dir string, servers []any) map[string]any {
	if servers == nil {
		servers = []any{}
	}
	return map[string]any{"cwd": dir, "mcpServers": servers}
}

// mcpServers lists servers as sessions take them, failing when the agent
// cannot reach one.
func mcpServers(servers []agent.MCPServer, caps capabilities, http bool) ([]any, error) {
	list := []any{}
	for _, m := range servers {
		if m.HTTP() {
			if !caps.MCPCapabilities.HTTP && !http {
				return nil, fmt.Errorf("%w: %s", agent.ErrMCPHTTP, m.Name)
			}
			list = append(list, map[string]any{"type": "http", "name": m.Name, "url": m.URL, "headers": variables(m.Headers)})
		} else {
			list = append(list, map[string]any{"name": m.Name, "command": m.Command, "args": append([]string{}, m.Args...), "env": variables(m.Env)})
		}
	}
	return list, nil
}

// variables lists values as ACP's name and value pairs, sorted by name.
func variables(values map[string]string) []any {
	list := []any{}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		list = append(list, map[string]string{"name": name, "value": values[name]})
	}
	return list
}

// withMeta adds the Spec's session _meta and asks the agent to append
// system to its system prompt.
func (d *Driver) withMeta(params map[string]any, system string) map[string]any {
	meta := maps.Clone(d.SessionMeta)
	if system != "" {
		if meta == nil {
			meta = map[string]any{}
		}
		target := meta
		if key := d.SystemPromptMeta; key != "" {
			own, _ := meta[key].(map[string]any)
			target = maps.Clone(own)
			if target == nil {
				target = map[string]any{}
			}
			meta[key] = target
		}
		target["systemPrompt"] = map[string]any{"append": system}
	}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	return params
}

// Session configuration option categories ACP defines.
const (
	categoryMode    = "mode"
	categoryModel   = "model"
	categoryThought = "thought_level"
)

// state is a session's configuration, as session/new and session/load
// return it. Agents report configOptions, or the older modes and models.
type state struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	} `json:"modes"`
	Models *struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID     string `json:"modelId"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableModels"`
	} `json:"models"`
	ConfigOptions []configOption `json:"configOptions"`
	// fast is the Spec's FastSuffix.
	fast string
}

// fastTier is the tier of the models a Spec's FastSuffix ends.
var fastTier = agent.Tier{ID: "fast", Name: "Fast"}

// fastBase returns the model value runs in fast mode, when choices offer
// both.
func (st *state) fastBase(choices []choice, value string) (string, bool) {
	if st.fast == "" {
		return "", false
	}
	base, ok := strings.CutSuffix(value, st.fast)
	return base, ok && base != "" && hasChoice(choices, base)
}

// configOption is a session setting the agent offers.
type configOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      json.RawMessage `json:"options"`
}

// choice is one value of a select option.
type choice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// current is the option's value when it is a string.
func (o *configOption) current() string {
	var v string
	json.Unmarshal(o.CurrentValue, &v)
	return v
}

// choices lists a select option's values, flattening groups.
func (o *configOption) choices() []choice {
	var items []struct {
		choice
		Options []choice `json:"options"`
	}
	json.Unmarshal(o.Options, &items)
	var out []choice
	for _, item := range items {
		if item.Value != "" {
			out = append(out, item.choice)
		}
		out = append(out, item.Options...)
	}
	return out
}

func (o *configOption) has(value string) bool {
	for _, c := range o.choices() {
		if c.Value == value {
			return true
		}
	}
	return false
}

// option returns the select option of a category.
func (st *state) option(category string) *configOption {
	for i, o := range st.ConfigOptions {
		if o.Category == category && (o.Type == "" || o.Type == "select") {
			return &st.ConfigOptions[i]
		}
	}
	return nil
}

// models lists the selectable models and the selected one.
func (st *state) models() ([]choice, string) {
	if o := st.option(categoryModel); o != nil {
		return o.choices(), o.current()
	}
	if st.Models == nil {
		return nil, ""
	}
	var out []choice
	for _, m := range st.Models.AvailableModels {
		out = append(out, choice{Value: m.ModelID, Name: m.Name, Description: m.Description})
	}
	return out, st.Models.CurrentModelID
}

// efforts lists the selected model's reasoning levels. Levels turning
// thinking off or deferring to the model's default have no Agio choice.
func (st *state) efforts() []string {
	o := st.option(categoryThought)
	if o == nil {
		return nil
	}
	var levels []string
	for _, c := range o.choices() {
		switch c.Value {
		case "", "disabled", "enabled", "default", "auto":
			continue
		}
		if !agent.ThinkingOff(c.Value) {
			levels = append(levels, c.Value)
		}
	}
	return levels
}

// set changes a configuration option and takes the configuration the agent
// returns.
func (st *state) set(ctx context.Context, c *conn, id, value string) error {
	var res struct {
		ConfigOptions []configOption `json:"configOptions"`
	}
	err := c.callInto(ctx, "session/set_config_option", map[string]any{"sessionId": st.SessionID, "configId": id, "value": value}, &res)
	if err != nil {
		return err
	}
	if res.ConfigOptions != nil {
		st.ConfigOptions = res.ConfigOptions
	} else if o := st.optionByID(id); o != nil {
		o.CurrentValue, _ = json.Marshal(value)
	}
	return nil
}

func (st *state) optionByID(id string) *configOption {
	for i := range st.ConfigOptions {
		if st.ConfigOptions[i].ID == id {
			return &st.ConfigOptions[i]
		}
	}
	return nil
}

// selectMode switches to the first of modes the agent offers.
func (st *state) selectMode(ctx context.Context, c *conn, modes []string) error {
	if o := st.option(categoryMode); o != nil {
		for _, mode := range modes {
			if o.current() == mode {
				return nil
			}
			if o.has(mode) {
				return st.set(ctx, c, o.ID, mode)
			}
		}
		return nil
	}
	if st.Modes == nil {
		return nil
	}
	for _, mode := range modes {
		if st.Modes.CurrentModeID == mode {
			return nil
		}
		for _, m := range st.Modes.AvailableModes {
			if m.ID == mode {
				err := c.callInto(ctx, "session/set_mode", map[string]any{"sessionId": st.SessionID, "modeId": mode}, nil)
				if err == nil {
					st.Modes.CurrentModeID = mode
				}
				return err
			}
		}
	}
	return nil
}

// selectOptions selects the values of options the agent offers.
func (st *state) selectOptions(ctx context.Context, c *conn, values map[string]string) error {
	for _, id := range slices.Sorted(maps.Keys(values)) {
		if o := st.optionByID(id); o != nil && o.current() != values[id] && o.has(values[id]) {
			if err := st.set(ctx, c, id, values[id]); err != nil {
				return err
			}
		}
	}
	return nil
}

// configure applies a model, its tier and a reasoning level the agent
// offers, and returns the settings in effect.
func (st *state) configure(ctx context.Context, c *conn, s agent.Settings) (agent.Settings, error) {
	choices, current := st.models()
	if s.Tier == fastTier.ID && st.fast != "" && hasChoice(choices, s.Model+st.fast) {
		s.Model += st.fast
	}
	if s.Model != "" && s.Model != current && hasChoice(choices, s.Model) {
		var err error
		if o := st.option(categoryModel); o != nil {
			err = st.set(ctx, c, o.ID, s.Model)
		} else {
			err = c.callInto(ctx, "session/set_model", map[string]any{"sessionId": st.SessionID, "modelId": s.Model}, nil)
			if err == nil {
				st.Models.CurrentModelID = s.Model
			}
		}
		if err != nil {
			return st.settings(), err
		}
	}
	if o := st.option(categoryThought); o != nil && s.Effort != "" && s.Effort != o.current() && o.has(s.Effort) {
		if err := st.set(ctx, c, o.ID, s.Effort); err != nil {
			return st.settings(), err
		}
	}
	return st.settings(), nil
}

// settings are the selected model, its tier and reasoning level.
func (st *state) settings() agent.Settings {
	choices, model := st.models()
	s := agent.Settings{Model: model}
	if base, ok := st.fastBase(choices, model); ok {
		s.Model, s.Tier = base, fastTier.ID
	}
	if o := st.option(categoryThought); o != nil {
		for _, level := range st.efforts() {
			if level == o.current() {
				s.Effort = level
			}
		}
	}
	return s
}

func hasChoice(choices []choice, value string) bool {
	for _, c := range choices {
		if c.Value == value {
			return true
		}
	}
	return false
}

// errNoSession reports a saved session the agent cannot reopen.
var errNoSession = errors.New("the agent cannot reopen saved sessions")

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
