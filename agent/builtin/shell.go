package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/internal/childproc"
)

// shellCommand builds the platform's shell command for cmd.
func shellCommand(cmd string, env []string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		if ps := agent.LookPath("powershell", env); ps != "" {
			return exec.Command(ps, "-NoProfile", "-NonInteractive", "-Command", cmd)
		}
		if pwsh := agent.LookPath("pwsh", env); pwsh != "" {
			return exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", cmd)
		}
		return exec.Command("cmd", "/C", cmd)
	}
	shell := agent.LookPath("bash", env)
	if shell == "" {
		shell = agent.LookPath("sh", env)
	}
	if shell == "" {
		shell = "/bin/sh"
	}
	return exec.Command(shell, "-lc", cmd)
}

// runBash executes command in workDir with env, recording full output to
// outPath, streaming live output through onOutput, and killing the entire
// process group on timeout or context cancellation.
func runBash(ctx context.Context, command, workDir string, env []string, timeout time.Duration, outPath string, maxChars int, onOutput func(string)) (output string, failed bool, cancelled bool) {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Sprintf("bash: could not create output directory: %v", err), true, false
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Sprintf("bash: could not open output file: %v", err), true, false
	}
	_, _ = fmt.Fprintf(f, "$ %s\n", command)

	cmd := shellCommand(command, env)
	cmd.Dir = workDir
	cmd.Env = env

	var (
		bufMu   sync.Mutex
		buf     bytes.Buffer
		lastPub time.Time
	)
	writer := &liveWriter{
		file: f,
		onWrite: func(p []byte) {
			bufMu.Lock()
			buf.Write(p)
			shouldEmit := onOutput != nil && time.Since(lastPub) >= 150*time.Millisecond
			var snap string
			if shouldEmit {
				lastPub = time.Now()
				snap = buf.String()
			}
			bufMu.Unlock()
			if shouldEmit {
				onOutput(snap)
			}
		},
	}
	cmd.Stdout = writer
	cmd.Stderr = writer

	if err := childproc.Start(cmd); err != nil {
		f.Close()
		return fmt.Sprintf("bash: could not start shell: %v", err), true, false
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- childproc.Wait(cmd)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var (
		waitErr  error
		timedOut bool
	)
	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		timedOut = true
		childproc.Terminate(cmd, time.Second)
		waitErr = <-waitCh
	case <-ctx.Done():
		cancelled = true
		childproc.Terminate(cmd, time.Second)
		waitErr = <-waitCh
	}
	f.Close()

	bufMu.Lock()
	raw := buf.String()
	bufMu.Unlock()

	if cancelled {
		return "[cancelled]", true, true
	}

	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}

	body := strings.TrimRight(raw, "\r\n")
	if maxChars > 0 {
		body = truncateMiddle(body, maxChars, outPath)
	}

	var footer string
	switch {
	case timedOut:
		footer = fmt.Sprintf("[timed out after %ds; process group killed]", int(timeout.Seconds()))
		failed = true
	case exitCode != 0:
		footer = fmt.Sprintf("[exit code %d]", exitCode)
		failed = true
	default:
		footer = "[exit code 0]"
	}
	if body == "" {
		return footer, failed, false
	}
	return body + "\n" + footer, failed, false
}

type liveWriter struct {
	file    *os.File
	onWrite func([]byte)
}

func (w *liveWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if n > 0 && w.onWrite != nil {
		w.onWrite(p[:n])
	}
	return n, err
}

// truncateMiddle keeps the head and tail of text when longer than limit runes,
// inserting a pointer to fullPath so the model can inspect the complete output.
func truncateMiddle(text string, limit int, fullPath string) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	head := limit / 2
	tail := limit - head
	removed := len(runes) - head - tail
	where := ""
	if fullPath != "" {
		where = "; full output: " + fullPath
	}
	return fmt.Sprintf("%s\n…[%d chars truncated%s]…\n%s", string(runes[:head]), removed, where, string(runes[len(runes)-tail:]))
}
