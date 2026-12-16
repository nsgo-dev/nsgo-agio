//go:build !windows

package childproc

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// started is a shell run by Start whose background child's PID it printed.
type started struct {
	cmd    *exec.Cmd
	stdin  io.Closer
	pid    int
	exited chan error
}

// startShell runs script, which prints its background child's PID first.
func startShell(t *testing.T, script string) started {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- Wait(cmd) }()
	t.Cleanup(func() {
		stdin.Close()
		syscall.Kill(pid, syscall.SIGKILL)
	})
	return started{cmd, stdin, pid, exited}
}

// gone waits for pid to disappear; an orphan is reaped by init shortly
// after it dies.
func gone(pid int) bool {
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestTerminateStopsDescendants(t *testing.T) {
	s := startShell(t, "sleep 60 >/dev/null & echo $!; wait")
	Terminate(s.cmd, 2*time.Second)
	select {
	case <-s.exited:
	case <-time.After(time.Second):
		t.Fatal("leader was not reaped")
	}
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
}

func TestTerminateKillsAfterGrace(t *testing.T) {
	s := startShell(t, "trap '' TERM; sleep 60 >/dev/null & echo $!; while :; do sleep 1; done")
	start := time.Now()
	Terminate(s.cmd, 300*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("terminate took %v", elapsed)
	}
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
}

func TestWaitCleansUpAfterExitedLeader(t *testing.T) {
	s := startShell(t, "sleep 60 >/dev/null & echo $!; read x")
	// Closing stdin ends the leader, like an agent asked to shut down.
	s.stdin.Close()
	<-s.exited
	// No explicit Terminate: an unexpectedly exited agent is removed from
	// the UI's sessions, so quit can no longer close it through that path.
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
}

func TestWaitEndsGroupBeforeReaping(t *testing.T) {
	// The background child holds the output, so reaping first would wait on
	// it for a minute.
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & echo $!")
	var out strings.Builder
	cmd.Stdout = &out
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- Wait(cmd) }()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("Wait reaped the leader before ending its group")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	if !gone(pid) {
		t.Fatalf("descendant %d survived", pid)
	}
}

func TestWaitReturnsPromptlyWithoutDescendants(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := Wait(cmd); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Wait took %v", elapsed)
	}
}

func TestTerminateLeavesAReusedPIDAlone(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := Wait(cmd); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("/bin/sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		other.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		other.Process.Kill()
		<-exited
	})
	// The kernel gave the reaped command's PID to another group's leader.
	cmd.Process.Pid = other.Process.Pid
	Terminate(cmd, 100*time.Millisecond)
	select {
	case <-exited:
		t.Fatal("another group was signalled")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestShutdownTerminatesAndRefuses(t *testing.T) {
	t.Cleanup(func() {
		mu.Lock()
		shutdown = false
		mu.Unlock()
	})
	s := startShell(t, "sleep 60 >/dev/null & echo $!; wait")
	Shutdown(time.Second)
	<-s.exited
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
	if err := Start(exec.Command("/bin/true")); !errors.Is(err, ErrShutdown) {
		t.Fatalf("start after shutdown: %v", err)
	}
}

func TestStartSetsPWDFromDir(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", `printf %s "$PWD"`)
	cmd.Dir, cmd.Env = dir, []string{"PWD=/", "PATH=/usr/bin:/bin"}
	var out strings.Builder
	cmd.Stdout = &out
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := Wait(cmd); err != nil {
		t.Fatal(err)
	}
	if out.String() != dir {
		t.Fatalf("PWD = %q, want %q", out.String(), dir)
	}
}

// recordIn starts recording into a new directory until the test ends.
func recordIn(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := Record(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		mu.Lock()
		recordDir = ""
		mu.Unlock()
	})
	return dir
}

func writeTestRecord(t *testing.T, dir string, r record) string {
	t.Helper()
	data, _ := json.Marshal(r)
	path := filepath.Join(dir, strconv.Itoa(r.PID)+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestRecordEndsGroupsOfAGoneOwner(t *testing.T) {
	dir := recordIn(t)
	s := startShell(t, "sleep 60 >/dev/null & echo $!; wait")
	path := filepath.Join(dir, strconv.Itoa(s.cmd.Process.Pid)+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r record
	json.Unmarshal(data, &r)
	r.Owner, r.OwnerStart = 1<<30, "gone"
	writeTestRecord(t, dir, r)
	if err := Record(dir); err != nil {
		t.Fatal(err)
	}
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
	<-s.exited
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("record kept: %v", err)
	}
}

func TestRecordSparesLiveOwnersAndReusedPIDs(t *testing.T) {
	dir := recordIn(t)
	// Started without recording, so only the records below name it.
	mu.Lock()
	recordDir = ""
	mu.Unlock()
	s := startShell(t, "sleep 60 >/dev/null & echo $!; wait")
	leader := s.cmd.Process.Pid
	start, err := startTime(leader)
	if err != nil {
		t.Fatal(err)
	}
	parent := os.Getppid()
	parentStart, err := startTime(parent)
	if err != nil {
		t.Fatal(err)
	}
	owned := writeTestRecord(t, dir, record{PID: leader, Start: start, Owner: parent, OwnerStart: parentStart})
	if err := Record(dir); err != nil {
		t.Fatal(err)
	}
	if !alive(s.pid) {
		t.Fatal("a live owner's group was ended")
	}
	if _, err := os.Stat(owned); err != nil {
		t.Fatalf("a live owner's record was removed: %v", err)
	}
	reused := writeTestRecord(t, dir, record{PID: leader, Start: "earlier", Owner: 1 << 30, OwnerStart: "gone"})
	if err := Record(dir); err != nil {
		t.Fatal(err)
	}
	if !alive(s.pid) {
		t.Fatal("a process reusing a recorded PID was ended")
	}
	if _, err := os.Stat(reused); !os.IsNotExist(err) {
		t.Fatalf("a stale record was kept: %v", err)
	}
}

func TestRecordKeepsRecordsItCannotLookUp(t *testing.T) {
	dir := recordIn(t)
	mu.Lock()
	recordDir = ""
	mu.Unlock()
	s := startShell(t, "sleep 60 >/dev/null & echo $!; wait")
	leader := s.cmd.Process.Pid
	start, err := startTime(leader)
	if err != nil {
		t.Fatal(err)
	}
	parent := os.Getppid()
	unreadable := map[int]bool{}
	startTime = func(pid int) (string, error) {
		if unreadable[pid] {
			return "", errors.New("ps did not start")
		}
		return processStart(pid)
	}
	t.Cleanup(func() { startTime = processStart })
	check := func(r record) string {
		t.Helper()
		path := writeTestRecord(t, dir, r)
		if err := Record(dir); err != nil {
			t.Fatal(err)
		}
		if !alive(s.pid) {
			t.Fatal("a group was ended without looking up its processes")
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the record was removed: %v", err)
		}
		return path
	}
	unreadable[leader] = true
	check(record{PID: leader, Start: start, Owner: 1 << 30, OwnerStart: "gone"})
	delete(unreadable, leader)
	unreadable[parent] = true
	check(record{PID: leader, Start: start, Owner: parent, OwnerStart: "unknown"})
	// The next start, able to look them up, ends the group.
	delete(unreadable, parent)
	path := writeTestRecord(t, dir, record{PID: leader, Start: start, Owner: 1 << 30, OwnerStart: "gone"})
	if err := Record(dir); err != nil {
		t.Fatal(err)
	}
	if !gone(s.pid) {
		t.Fatalf("descendant %d survived", s.pid)
	}
	<-s.exited
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("record kept: %v", err)
	}
}

func TestWaitLeaveGroupKeepsBackgroundChildAlive(t *testing.T) {
	outFile := filepath.Join(t.TempDir(), "out.txt")
	f, err := os.Create(outFile)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", "nohup sleep 60 >/dev/null 2>&1 & echo $!")
	cmd.Stdout = f
	cmd.Stderr = f
	if err := Start(cmd); err != nil {
		f.Close()
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- WaitLeaveGroup(cmd) }()
	select {
	case err := <-waited:
		if err != nil {
			f.Close()
			t.Fatalf("WaitLeaveGroup: %v", err)
		}
	case <-time.After(3 * time.Second):
		Terminate(cmd, 300*time.Millisecond)
		f.Close()
		t.Fatal("WaitLeaveGroup blocked waiting on background child")
	}
	f.Close()

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse pid from %q: %v", string(raw), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	// Give the kernel a moment to confirm nothing killed the detached child.
	time.Sleep(100 * time.Millisecond)
	if !alive(pid) {
		t.Fatalf("background child %d was killed by WaitLeaveGroup", pid)
	}
	// Terminate after WaitLeaveGroup must be a no-op.
	Terminate(cmd, 100*time.Millisecond)
	if !alive(pid) {
		t.Fatalf("background child %d was killed by late Terminate", pid)
	}
}

func TestWaitLeaveGroupTerminateStillStopsGroup(t *testing.T) {
	// Leader exits on SIGTERM, while descendant traps SIGTERM: Terminate must
	// still escalate to SIGKILL and stop the whole group.
	cmd := exec.Command("/bin/sh", "-c", "(trap '' TERM; sleep 60 >/dev/null) & echo $!; wait")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	exited := make(chan error, 1)
	go func() { exited <- WaitLeaveGroup(cmd) }()

	Terminate(cmd, 250*time.Millisecond)
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("WaitLeaveGroup did not finish after Terminate")
	}
	if !gone(pid) {
		t.Fatalf("stubborn descendant %d survived Terminate", pid)
	}
}
