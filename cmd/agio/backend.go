//go:build !agiodemo

package main

import (
	"log"
	"os"
	"path/filepath"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/builtin"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/shellenv"
)

// shownFirst is the task the window opens on, "" for New task.
const shownFirst = ""

// openBackend runs the agents in this process, as the settings left them,
// with the signed-in accounts' limits, recording them in Agio's directory so
// a crash's agents end at the next launch; a demo build shows a scripted one
// instead (demo.go).
func openBackend(dir, home, lastModel string, st *store[settings]) (agio.Backend, func(before, after settings)) {
	s := st.get()
	o := host.Options{
		Dir:            dir,
		Disabled:       s.disabledAgents(),
		DisabledModels: s.DisabledModels,
		LastModel:      lastModel,
		ReadQuota:      quotaReader(home, st.get, quota.Reader(home)),
		Quotas:         s.enabledQuotas(),
	}
	var sessionsDir, piDir, userPi string
	if config, err := os.UserConfigDir(); err == nil {
		base := filepath.Join(config, "Agio")
		o.StateDir = filepath.Join(base, "agents")
		sessionsDir = filepath.Join(base, "sessions")
		env := shellenv.Load()
		piDir, userPi = filepath.Join(base, "pi"), userPiDir(env, home)
		if err := writePiDir(piDir, userPi, s.Pi); err != nil {
			log.Printf("write pi's configuration: %v", err)
		}
		o.Env = withPiDir(env, piDir)
	}
	o.Drivers = map[agent.Tool]agent.Driver{
		agent.Builtin: &builtin.Driver{
			SessionsDir: sessionsDir,
			Models:      func() []builtin.ModelConfig { return st.get().builtinModelConfigs() },
		},
	}
	h := host.New(o)
	var piSync func(before, after settings)
	if piDir != "" {
		piSync = func(_, after settings) {
			if err := writePiDir(piDir, userPi, after.Pi); err != nil {
				log.Printf("write pi's configuration: %v", err)
			}
			h.Discover()
		}
	}
	return h, piSync
}

// quotaFilter limits the sidebar's quota rings to the accounts and model
// services enabled in settings; a demo build shows every scripted account
// instead (demo.go).
func quotaFilter(a *app) func(quota.Provider) bool { return a.quotaEnabled }
