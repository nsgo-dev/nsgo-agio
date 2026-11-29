//go:build windows

package childproc

import (
	"errors"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// startTime is when pid was created, if it is still running.
func startTime(pid int) (string, error) {
	const queryLimited = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	h, err := syscall.OpenProcess(queryLimited, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return "", err
	}
	const stillActive = 259
	if code != stillActive {
		return "", errors.New("process has exited")
	}
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return "", err
	}
	return strconv.FormatInt(created.Nanoseconds(), 10), nil
}

// endGroup ends the tree rooted at pid if it is the process recorded.
// Windows has no groups, so a tree whose root has exited is not found.
func endGroup(pid int, start string, grace time.Duration) {
	if s, err := startTime(pid); err != nil || s != start {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	HideConsole(kill)
	kill.Run()
}
