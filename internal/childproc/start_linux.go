package childproc

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// startTime is when pid started, in clock ticks since boot.
func startTime(pid int) (string, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	// The command name may hold spaces and parentheses; fields follow the
	// last ')', starting with the third, so the start time is the 20th.
	s := string(data)
	fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(fields) < 20 {
		return "", errors.New("malformed /proc stat")
	}
	return fields[19], nil
}
