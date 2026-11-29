//go:build !agiodemo

package main

import (
	"os"
	"path/filepath"

	agio "github.com/oneo-me/nsgo-agio"
	"github.com/oneo-me/nsgo-agio/host"
	"github.com/oneo-me/nsgo-agio/quota"
)

// shownFirst is the task the window opens on, "" for New task.
const shownFirst = ""

// openBackend runs the agents in this process, as the settings left them,
// with the signed-in accounts' limits, recording them in Agio's directory so
// a crash's agents end at the next launch; a demo build shows a scripted one
// instead (demo.go).
func openBackend(dir, home string, s settings) agio.Backend {
	o := host.Options{Dir: dir, Disabled: s.Disabled, DisabledModels: s.DisabledModels,
		ReadQuota: quota.Reader(home)}
	if config, err := os.UserConfigDir(); err == nil {
		o.StateDir = filepath.Join(config, "Agio", "agents")
	}
	return host.New(o)
}
