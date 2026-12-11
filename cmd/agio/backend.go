//go:build !agiodemo

package main

import (
	"os"
	"path/filepath"

	agio "github.com/oneo-me/nsgo-agio"
	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/agent/builtin"
	"github.com/oneo-me/nsgo-agio/host"
	"github.com/oneo-me/nsgo-agio/quota"
)

// shownFirst is the task the window opens on, "" for New task.
const shownFirst = ""

// openBackend runs the agents in this process, as the settings left them,
// with the signed-in accounts' limits, recording them in Agio's directory so
// a crash's agents end at the next launch; a demo build shows a scripted one
// instead (demo.go).
func openBackend(dir, home string, st *store[settings]) agio.Backend {
	s := st.get()
	o := host.Options{Dir: dir, Disabled: s.Disabled, DisabledModels: s.DisabledModels,
		ReadQuota: quota.Reader(home)}
	var sessionsDir string
	if config, err := os.UserConfigDir(); err == nil {
		o.StateDir = filepath.Join(config, "Agio", "agents")
		sessionsDir = filepath.Join(config, "Agio", "sessions")
	}
	o.Drivers = map[agent.Tool]agent.Driver{
		agent.Builtin: &builtin.Driver{
			SessionsDir: sessionsDir,
			Models:      func() []builtin.ModelConfig { return st.get().builtinModelConfigs() },
		},
	}
	return host.New(o)
}
