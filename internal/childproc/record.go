package childproc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// orphanGrace is how long a group left by an earlier process may take to
// exit after being asked.
const orphanGrace = time.Second

// record names a started group, and the process that started it. Start
// times tell a live process from a later one given the same PID.
type record struct {
	PID        int    `json:"pid"`
	Start      string `json:"start"`
	Owner      int    `json:"owner"`
	OwnerStart string `json:"ownerStart"`
}

var (
	recordDir string
	self      record
)

// Record keeps a file in dir for each group started from now on until Wait
// has cleaned it up, so a process that dies without Shutdown leaves its
// groups recorded. Before that it terminates the groups recorded in dir by
// a process that is gone, or by this one, and returns once they have exited:
// a later run must not resume a session its predecessor's agent still
// writes. Groups of another live process sharing dir are left alone. A
// process records into the directory it gave last.
func Record(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	pid := os.Getpid()
	start, err := startTime(pid)
	if err != nil {
		return err
	}
	me := record{Owner: pid, OwnerStart: start}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		var r record
		if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &r) != nil || r.PID <= 0 {
			os.Remove(path)
			continue
		}
		if r.Owner != me.Owner || r.OwnerStart != me.OwnerStart {
			if s, err := startTime(r.Owner); err == nil && s == r.OwnerStart {
				continue
			}
		}
		wg.Go(func() {
			endGroup(r.PID, r.Start, orphanGrace)
			os.Remove(path)
		})
	}
	wg.Wait()
	mu.Lock()
	recordDir, self = dir, me
	mu.Unlock()
	return nil
}

// writeRecord records the group pid leads in dir and returns the record's
// path, or "" when nothing is recorded.
func writeRecord(dir string, owner record, pid int) string {
	if dir == "" {
		return ""
	}
	r := owner
	r.PID = pid
	start, err := startTime(pid)
	if err != nil {
		return ""
	}
	r.Start = start
	data, _ := json.Marshal(r)
	path := filepath.Join(dir, strconv.Itoa(r.PID)+".json")
	if os.WriteFile(path, data, 0o600) != nil {
		return ""
	}
	return path
}
