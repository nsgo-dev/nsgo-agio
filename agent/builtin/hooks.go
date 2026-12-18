package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/internal/childproc"
)

const (
	defaultHookTimeout = 30 * time.Second
	maxHookReasonRunes = 1000
	maxHookReadBytes   = 64 << 10
)

// HooksConfig configures shell commands executed at session lifecycle points.
// Each hook receives a JSON payload describing the event on stdin.
type HooksConfig struct {
	OnSessionStart []string
	PreBash        []string
	PostBash       []string
	PostTurn       []string
	// Timeout bounds each individual hook execution; zero defaults to 30s.
	Timeout time.Duration
}

func (h *HooksConfig) timeout() time.Duration {
	if h != nil && h.Timeout > 0 {
		return h.Timeout
	}
	return defaultHookTimeout
}

type hookPayload struct {
	Event       string `json:"event"`
	Session     string `json:"session"`
	WorkDir     string `json:"workdir"`
	Turn        int    `json:"turn,omitempty"`
	Command     string `json:"command,omitempty"`
	Description string `json:"description,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
}

// runSingleHook executes one hook command with JSON payload on stdin, capturing
// combined stdout and stderr to a temporary file rather than a pipe so detached
// background processes spawned by the hook cannot hang its completion.
func runSingleHook(ctx context.Context, command, workDir string, env []string, timeout time.Duration, payload hookPayload) (output string, exitCode int, err error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return "", 1, err
	}
	rawPayload = append(rawPayload, '\n')

	tmp, err := os.CreateTemp("", "agio-hook-*.out")
	if err != nil {
		return "", 1, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	cmd := shellCommand(command, env)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(rawPayload)
	cmd.Stdout = tmp
	cmd.Stderr = tmp

	if err := childproc.Start(cmd); err != nil {
		_ = tmp.Close()
		return "", 1, err
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- childproc.WaitLeaveGroup(cmd)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)
	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		timedOut = true
		childproc.Terminate(cmd, time.Second)
		waitErr = <-waitCh
	case <-ctx.Done():
		canceled = true
		childproc.Terminate(cmd, time.Second)
		waitErr = <-waitCh
	}
	_ = tmp.Close()

	if rf, oerr := os.Open(tmpPath); oerr == nil {
		b, _ := io.ReadAll(io.LimitReader(rf, maxHookReadBytes))
		_ = rf.Close()
		output = strings.TrimSpace(string(b))
	}

	if canceled {
		return output, 1, ctx.Err()
	}
	if timedOut {
		return output, 1, fmt.Errorf("hook timed out after %s", timeout)
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			return output, ee.ExitCode(), waitErr
		}
		return output, 1, waitErr
	}
	return output, 0, nil
}

func runPreBashHooks(ctx context.Context, cfg *HooksConfig, workDir string, env []string, payload hookPayload) (blocked bool, reason string) {
	if cfg == nil || len(cfg.PreBash) == 0 {
		return false, ""
	}
	timeout := cfg.timeout()
	for _, cmd := range cfg.PreBash {
		if strings.TrimSpace(cmd) == "" {
			continue
		}
		out, code, err := runSingleHook(ctx, cmd, workDir, env, timeout, payload)
		if err != nil || code != 0 {
			msg := out
			if msg == "" {
				if err != nil {
					msg = err.Error()
				} else {
					msg = fmt.Sprintf("exit code %d", code)
				}
			}
			if cut, omitted := truncateRunes(msg, maxHookReasonRunes); omitted > 0 {
				msg = cut
			}
			return true, msg
		}
	}
	return false, ""
}

func runAdvisoryHooks(ctx context.Context, cfg *HooksConfig, cmds []string, workDir string, env []string, payload hookPayload) []string {
	if cfg == nil || len(cmds) == 0 {
		return nil
	}
	timeout := cfg.timeout()
	var warnings []string
	for _, cmd := range cmds {
		if strings.TrimSpace(cmd) == "" {
			continue
		}
		out, code, err := runSingleHook(ctx, cmd, workDir, env, timeout, payload)
		if err != nil || code != 0 {
			detail := out
			if detail == "" && err != nil {
				detail = err.Error()
			}
			if cut, omitted := truncateRunes(detail, 300); omitted > 0 {
				detail = cut + "…"
			}
			if detail != "" {
				warnings = append(warnings, fmt.Sprintf("[harness] %s hook failed (exit %d): %s", payload.Event, code, detail))
			} else {
				warnings = append(warnings, fmt.Sprintf("[harness] %s hook failed (exit %d)", payload.Event, code))
			}
		}
	}
	return warnings
}
