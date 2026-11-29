//go:build !windows && !linux

package childproc

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// startTime is when pid started, as ps reports it.
func startTime(pid int) (string, error) {
	cmd := exec.Command("/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	if s := strings.TrimSpace(string(out)); s != "" {
		return s, nil
	}
	return "", errors.New("no such process")
}
