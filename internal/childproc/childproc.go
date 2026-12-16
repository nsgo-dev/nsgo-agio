// Package childproc configures background commands and tracks long-lived
// child processes in their own process groups, so stopping one also stops
// the processes it started and quitting leaves none of them behind. It only
// ever signals processes it started and their descendants.
package childproc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrShutdown reports a start requested after Shutdown.
var ErrShutdown = errors.New("application is quitting")

// entry is one started process; done closes once Wait has reaped it.
// reaping is set before Wait reaps it: from then on its PID, and so its
// group ID, may be given to another process. record is the file naming it,
// if any.
type entry struct {
	cmd         *exec.Cmd
	done        chan struct{}
	reaping     bool
	terminating bool
	termGrace   time.Duration
	record      string
}

var (
	mu       sync.Mutex
	shutdown bool
	live     = map[*exec.Cmd]*entry{}
)

// Start starts cmd without a console window in a new process group and
// tracks it until Wait returns, recording it once Record was called. It
// refuses once Shutdown has begun, so late starts cannot outlive quit.
func Start(cmd *exec.Cmd) error {
	HideConsole(cmd)
	SetPWD(cmd)
	setGroup(cmd)
	mu.Lock()
	if shutdown {
		mu.Unlock()
		return ErrShutdown
	}
	if err := cmd.Start(); err != nil {
		mu.Unlock()
		return err
	}
	e := &entry{cmd: cmd, done: make(chan struct{})}
	live[cmd] = e
	dir, owner := recordDir, self
	mu.Unlock()
	// Callers wait only after Start returns, so the record is written
	// before Wait looks for it.
	if path := writeRecord(dir, owner, cmd.Process.Pid); path != "" {
		mu.Lock()
		e.record = path
		mu.Unlock()
	}
	return nil
}

// SetPWD points an explicit environment's PWD at cmd.Dir. Go only does this
// when Env is nil, so commands given Agio's environment would otherwise
// inherit its PWD, such as / when opened from Finder.
func SetPWD(cmd *exec.Cmd) {
	if cmd.Env != nil && cmd.Dir != "" {
		cmd.Env = WithPWD(cmd.Env, cmd.Dir)
	}
}

// WithPWD returns a copy of env whose PWD is the absolute form of dir.
// Windows does not use PWD, so env is returned unchanged there.
func WithPWD(env []string, dir string) []string {
	if runtime.GOOS == "windows" {
		return env
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PWD=") {
			out = append(out, kv)
		}
	}
	return append(out, "PWD="+dir)
}

// Wait reaps cmd and cleans up its remaining group before untracking it.
// An agent can exit without Close ever being called (for example, after a
// crash); its tools must not disappear from shutdown tracking with it. The
// group is ended before the leader is reaped, while the leader's zombie
// keeps the group ID from being reused.
func Wait(cmd *exec.Cmd) error {
	return wait(cmd, true)
}

// WaitLeaveGroup reaps cmd and untracks it without ending remaining processes
// in its group, so background jobs detached by a shell command can outlive the
// leader while Terminate still stops the whole group on timeout or cancellation.
func WaitLeaveGroup(cmd *exec.Cmd) error {
	return wait(cmd, false)
}

func wait(cmd *exec.Cmd, killGroup bool) error {
	mu.Lock()
	e := live[cmd]
	mu.Unlock()
	if e != nil {
		finishWait(e, killGroup)
	}
	err := cmd.Wait()
	if e != nil {
		mu.Lock()
		close(e.done)
		delete(live, cmd)
		path := e.record
		mu.Unlock()
		if path != "" {
			os.Remove(path)
		}
	}
	return err
}

// Terminate stops cmd's process group: it asks every member to exit, then
// kills the group after grace. It returns once the leader is reaped, or
// shortly after the kill if a process outside the group holds its output.
// It does nothing once Wait has reaped cmd, which has then ended the group
// already, since cmd's PID may by now name an unrelated process.
func Terminate(cmd *exec.Cmd, grace time.Duration) {
	mu.Lock()
	e := live[cmd]
	mu.Unlock()
	if e != nil {
		terminate(e, grace)
	}
}

// Shutdown refuses later starts and terminates every tracked process group
// in parallel, waiting up to about grace. Callers close processes gracefully
// first; this catches whatever is still running, such as agents that were
// starting when the application quit.
func Shutdown(grace time.Duration) {
	mu.Lock()
	shutdown = true
	cmds := make([]*exec.Cmd, 0, len(live))
	for cmd := range live {
		cmds = append(cmds, cmd)
	}
	mu.Unlock()
	var wg sync.WaitGroup
	for _, cmd := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Terminate(cmd, grace)
		}()
	}
	wg.Wait()
}

// reaped waits a short while for done after a kill, without hanging when a
// process outside the group keeps the output open.
func reaped(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}
