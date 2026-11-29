//go:build !windows

package childproc

import (
	"syscall"
	"time"
)

// endGroup terminates the group led by pid unless pid now names a process
// started at another time. A group whose leader has exited keeps its ID, and
// no new process can take that ID while the group lives.
func endGroup(pid int, start string, grace time.Duration) {
	if s, err := startTime(pid); err == nil && s != start {
		return
	}
	if syscall.Kill(-pid, syscall.SIGTERM) != nil {
		return
	}
	if groupGone(pid, grace) {
		return
	}
	syscall.Kill(-pid, syscall.SIGKILL)
	groupGone(pid, time.Second)
}

// groupGone waits up to d for the group to be empty.
func groupGone(pgid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}
