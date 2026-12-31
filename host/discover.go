package host

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"slices"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/acpcli"
	"github.com/nsgo-dev/nsgo-agio/agent/claude"
	"github.com/nsgo-dev/nsgo-agio/agent/codebuddy"
	"github.com/nsgo-dev/nsgo-agio/agent/codex"
	"github.com/nsgo-dev/nsgo-agio/agent/pi"
	"github.com/nsgo-dev/nsgo-agio/shellenv"
)

// toolInfo is what looking for one tool found. A located tool keeps its
// driver even when its catalog failed, so saved conversations stay
// readable.
type toolInfo struct {
	driver     agent.Driver
	path       string
	version    string
	catalog    agent.Catalog
	modelIndex map[string]int
	err        error
}

func (t *toolInfo) ready() bool { return t != nil && t.err == nil && t.driver != nil }

func (t *toolInfo) state(tool agent.Tool) agio.Tool {
	s := agio.Tool{Tool: tool, Path: t.path, Version: t.version, Catalog: t.catalog}
	if t.err != nil {
		s.Err = t.err.Error()
	}
	return s
}

var (
	errUnsupportedPi = errors.New("pi 1.0 or later is required")
	errNoModels      = errors.New("no models are configured")
)

// Discover implements agio.Backend: it reads the login environment once,
// then looks for each enabled tool and reads its models in parallel; each
// tool is usable as soon as its own check ends.
func (h *Host) Discover() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.discovering > 0 {
		h.rediscover = true
		h.mu.Unlock()
		return
	}
	h.rediscover = false
	h.discover(h.enabledTools())
	h.mu.Unlock()
	h.changed()
}

func (h *Host) enabledTools() []agent.Tool {
	var tools []agent.Tool
	for _, tool := range h.opts.Tools {
		if !h.disabled[tool] {
			tools = append(tools, tool)
		}
	}
	return tools
}

// Enable implements agio.Backend. A tool turned on is looked for unless it
// was found before.
func (h *Host) Enable(tool agent.Tool, on bool) error {
	return h.do(func() error {
		if !slices.Contains(h.opts.Tools, tool) {
			return errors.New("unknown tool " + string(tool))
		}
		if h.disabled[tool] != on {
			return nil
		}
		if !on {
			h.disabled[tool] = true
			return nil
		}
		delete(h.disabled, tool)
		if h.tools[tool] == nil {
			h.discover([]agent.Tool{tool})
		}
		return nil
	})
}

// EnableModels implements agio.Backend.
func (h *Host) EnableModels(keys []string, on bool) error {
	return h.do(func() error {
		for _, key := range keys {
			if on {
				delete(h.models, key)
			} else {
				h.models[key] = true
			}
		}
		h.rebuildDisabledByTool()
		return nil
	})
}

// discover looks for tools in the background, under the lock.
func (h *Host) discover(tools []agent.Tool) {
	if len(tools) == 0 {
		// Accounts are read with the login environment, also when no agent
		// is turned on.
		if h.env == nil {
			go func() {
				env := h.loginEnv()
				h.post(func() {
					if h.env == nil {
						h.env = env
						for _, p := range h.enabledQuotas {
							h.readQuota(p, false)
						}
					}
				})
			}()
		}
		return
	}
	h.discovering += len(tools)
	go func() {
		env := h.loginEnv()
		h.post(func() {
			h.env = env
			for _, p := range h.enabledQuotas {
				h.readQuota(p, false)
			}
		})
		for _, tool := range tools {
			go func() {
				info := h.discoverTool(tool, env)
				select {
				case <-h.done:
					closeDriver(info.driver, nil)
					return
				default:
				}
				h.post(func() {
					if h.closed {
						closeDriver(info.driver, nil)
						return
					}
					var prev agent.Driver
					if old := h.tools[tool]; old != nil {
						prev = old.driver
					}
					h.tools[tool] = info
					closeDriver(prev, info.driver)
					h.discovering--
					// Saved conversations of a tool become readable once it is located,
					// and those sent to while it was looked for start.
					for _, c := range h.conversations {
						if !h.opts.LazyHistory || c.wantHistory {
							h.loadHistory(c)
						}
						if t, _ := agent.ParseKey(c.model); t == tool && len(c.waiting) > 0 {
							h.start(c)
						}
					}
					if h.discovering == 0 && h.rediscover && !h.closed {
						h.rediscover = false
						h.discover(h.enabledTools())
					}
				})
			}()
		}
	}()
}

// discoverTool locates a tool on the login PATH and reads its catalog.
func (h *Host) discoverTool(tool agent.Tool, env []string) *toolInfo {
	info := &toolInfo{}
	ctx := context.Background()
	if d := h.opts.Drivers[tool]; d != nil {
		if setter, ok := d.(interface{ SetEnv([]string) }); ok {
			setter.SetEnv(env)
		}
		info.driver = d
	} else {
		switch tool {
		case agent.Builtin:
			info.err = errNoModels
			return info
		case agent.Pi:
			command, err := pi.Locate(env)
			if err != nil {
				info.err = err
				return info
			}
			info.driver, info.path = &pi.Driver{Command: command}, command.Path
			if n := len(command.Args); n > 0 {
				info.path = command.Args[n-1] // run by Bun
			}
			if info.version, info.err = command.Version(ctx); info.err == nil && !pi.Supported(info.version) {
				info.err = errUnsupportedPi
			}
		case agent.Codex:
			d, err := codex.Locate(env)
			if err != nil {
				info.err = err
				return info
			}
			// The version is only shown, so failing to read it is not an error.
			d.NoMemory = h.opts.NoMemory
			d.NoBuiltinSkills = h.opts.NoBuiltinSkills
			info.driver, info.path = d, d.Path
			info.version, _ = d.Version(ctx)
		case agent.Claude:
			d, err := claude.Locate(env)
			if err != nil {
				info.err = err
				return info
			}
			d.NoMemory = h.opts.NoMemory
			d.NoBuiltinSkills = h.opts.NoBuiltinSkills
			d.NoAttribution = h.opts.NoAttribution
			info.driver, info.path = d, d.Path
			info.version, _ = d.Version(ctx)
		case agent.CodeBuddy:
			d, err := codebuddy.Locate(env)
			if err != nil {
				info.err = err
				return info
			}
			d.NoMemory = h.opts.NoMemory
			info.driver, info.path = d, d.Script()
			info.version, _ = d.Version(ctx)
		default:
			d, err := acpcli.Locate(tool, env)
			if err != nil {
				info.err = err
				return info
			}
			d.NoMemory = h.opts.NoMemory
			info.driver, info.path = d, d.Script()
			info.version, _ = d.Version(ctx)
		}
		if pooler, ok := info.driver.(interface{ SetPoolHistory(bool) }); ok {
			pooler.SetPoolHistory(true)
		}
	}
	info.path = homeRelative(info.path, h.opts.Home)
	if info.err == nil {
		info.catalog, info.err = info.driver.Catalog(ctx, h.opts.Home)
	}
	if info.err == nil && len(info.catalog.Models) == 0 {
		info.err = errNoModels
	}
	if len(info.catalog.Models) > 0 {
		info.modelIndex = make(map[string]int, len(info.catalog.Models))
		for i, m := range info.catalog.Models {
			if _, exists := info.modelIndex[m.ID]; !exists {
				info.modelIndex[m.ID] = i
			}
		}
	}
	return info
}

// homeRelative abbreviates the home directory of path to ~.
func homeRelative(path, home string) string {
	if rel, err := filepath.Rel(home, path); home != "" && path != "" && err == nil && filepath.IsLocal(rel) {
		return filepath.Join("~", rel)
	}
	return path
}

func sameDriver(a, b agent.Driver) bool {
	if a == nil || b == nil {
		return a == b
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	return va.Type() == vb.Type() && va.Type().Comparable() && a == b
}

func closeDriver(d, keep agent.Driver) {
	if d == nil || sameDriver(d, keep) {
		return
	}
	if closer, ok := d.(io.Closer); ok {
		go closer.Close()
	}
}

// lookingFor reports whether an enabled tool is still being looked for.
func (h *Host) lookingFor(tool agent.Tool) bool {
	return h.discovering > 0 && h.tools[tool] == nil && !h.disabled[tool] && slices.Contains(h.opts.Tools, tool)
}

// usable returns what was found of an enabled tool that can run, or nil.
func (h *Host) usable(tool agent.Tool) *toolInfo {
	if t := h.tools[tool]; t.ready() && !h.disabled[tool] {
		return t
	}
	return nil
}

// driver returns a usable tool's driver.
func (h *Host) driver(tool agent.Tool) agent.Driver {
	if t := h.usable(tool); t != nil {
		return t.driver
	}
	return nil
}

// historyDriver can read a tool's saved conversations. pi and Claude Code
// keep them in files that need no executable; Codex and ACP agents replay
// them through their own process once located.
func (h *Host) historyDriver(tool agent.Tool) agent.Driver {
	if t := h.tools[tool]; t != nil && t.driver != nil {
		return t.driver
	}
	return nil
}

// model returns a usable model by key.
func (h *Host) model(key string) (agent.Model, bool) {
	tool, id := agent.ParseKey(key)
	if t := h.usable(tool); t != nil {
		if t.modelIndex != nil {
			if i, ok := t.modelIndex[id]; ok {
				return t.catalog.Models[i], true
			}
			return agent.Model{}, false
		}
		for _, m := range t.catalog.Models {
			if m.ID == id {
				return m, true
			}
		}
	}
	return agent.Model{}, false
}

// offered reports whether a usable model is not turned off.
func (h *Host) offered(key string) bool {
	_, ok := h.model(key)
	return ok && !h.models[key]
}

// defaultModel is the model last used while it is offered, else the
// configured default of the first usable tool, else its first model, with
// the tool's default level; models turned off are passed over.
func (h *Host) defaultModel() (string, string) {
	if h.lastModel != "" && h.offered(h.lastModel) {
		tool, _ := agent.ParseKey(h.lastModel)
		return h.lastModel, h.tools[tool].catalog.Effort
	}
	for _, tool := range h.opts.Tools {
		t := h.usable(tool)
		if t == nil {
			continue
		}
		if key := agent.Key(tool, t.catalog.Model); t.catalog.Model != "" && h.offered(key) {
			return key, t.catalog.Effort
		}
		for _, m := range t.catalog.Models {
			if h.offered(m.Key()) {
				return m.Key(), t.catalog.Effort
			}
		}
	}
	return "", ""
}

// loginEnv is the environment agents and account reads run with: the
// options' own, or the login shell's, which takes a few seconds to read.
func (h *Host) loginEnv() []string {
	if h.opts.Env != nil {
		return h.opts.Env
	}
	return shellenv.Load()
}
