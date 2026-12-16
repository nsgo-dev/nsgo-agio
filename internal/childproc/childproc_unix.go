//go:build !windows

package childproc

import (
	"os/exec"
	"syscall"
	"time"
)

// HideConsole is a no-op on platforms where child processes do not create
// console windows.
func HideConsole(*exec.Cmd) {}

func setGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminate signals the group whose ID is the leader's PID, until Wait
// begins reaping the leader; Wait ends what is left of the group first.
func terminate(e *entry, grace time.Duration) {
	mu.Lock()
	if e.reaping {
		mu.Unlock()
		reaped(e.done)
		return
	}
	e.terminating = true
	if grace > 0 {
		e.termGrace = grace
	}
	ok := syscall.Kill(-e.cmd.Process.Pid, syscall.SIGTERM) == nil
	mu.Unlock()
	if !ok {
		reaped(e.done)
		return
	}
	select {
	case <-e.done:
		return
	case <-time.After(grace):
	}
	signal(e, syscall.SIGKILL)
	reaped(e.done)
}

// signal sends sig to e's group while its leader is unreaped: the leader,
// even as a zombie, keeps the group ID from being given to another group.
func signal(e *entry, sig syscall.Signal) bool {
	mu.Lock()
	defer mu.Unlock()
	return !e.reaping && syscall.Kill(-e.cmd.Process.Pid, sig) == nil
}

// finishWait waits for e's leader to exit without reaping it. When killGroup
// is true or Terminate was requested, it ends the rest of the group before
// marking e as reaping. If the leader cannot be waited for this way, the group
// is left alone rather than signalled after its ID may have been reused.
func finishWait(e *entry, killGroup bool) {
	pgid := e.cmd.Process.Pid
	if waitExit(pgid) != nil {
		mu.Lock()
		e.reaping = true
		mu.Unlock()
		return
	}
	mu.Lock()
	doKill := killGroup || e.terminating
	grace := e.termGrace
	if !doKill {
		e.reaping = true
	}
	mu.Unlock()
	if doKill {
		if grace <= 0 {
			grace = time.Second
		}
		stop(pgid, grace)
		mu.Lock()
		e.reaping = true
		mu.Unlock()
	}
}

// stop asks the live members of group pgid to exit, and kills the group if
// any remain after grace. Callers make sure pgid is still the group meant.
func stop(pgid int, grace time.Duration) {
	if !groupLive(pgid) || syscall.Kill(-pgid, syscall.SIGTERM) != nil {
		return
	}
	if groupGone(pgid, grace) {
		return
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
	groupGone(pgid, time.Second)
}

// groupGone waits up to d for the group to have no live member.
func groupGone(pgid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !groupLive(pgid) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}
