//go:build !windows

package host

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
)

// processDriver is the fake agent, beside which each session runs a real
// process group whose background child reports its PID.
type processDriver struct {
	*fakeagent.Driver
	pids chan int
}

func (d processDriver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 >/dev/null & echo $!; wait")
	if _, err := agent.StartProcess(cmd, func(line []byte) {
		if pid, err := strconv.Atoi(string(line)); err == nil {
			d.pids <- pid
		}
	}, nil); err != nil {
		return nil, agent.Info{}, err
	}
	return d.Driver.Start(o, onEvent, onExit)
}

func TestNewHostEndsAgentsADroppedHostLeft(t *testing.T) {
	state := t.TempDir()
	d := processDriver{&fakeagent.Driver{}, make(chan int, 1)}
	old := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: d},
		Home: t.TempDir(), StateDir: state})
	waitFor(t, old, func(s agio.State) bool { return !s.Discovering && s.Ready() })
	id, err := old.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Send(id, agio.Message{Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	var pid int
	select {
	case pid = <-d.pids:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent never started")
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	if records, _ := os.ReadDir(state); len(records) != 1 {
		t.Fatalf("records = %v", records)
	}

	// The old host is dropped without Close, as when its app crashes.
	h := New(Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}},
		Home: t.TempDir(), StateDir: state})
	t.Cleanup(func() { h.Close() })
	// New returns once the group has exited; init reaps it shortly after.
	for deadline := time.Now().Add(time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("agent child %d outlived its host", pid)
		}
	}
	if records, _ := os.ReadDir(state); len(records) != 0 {
		t.Fatalf("records left = %v", records)
	}
}
