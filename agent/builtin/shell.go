package builtin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/internal/childproc"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

const (
	bashMaxReadBytes  = 4 << 20 // 4MB cap when reading command output back from disk
	bashReadEdgeBytes = 2 << 20 // 2MB head + 2MB tail when output exceeds bashMaxReadBytes
	bashLiveInterval  = 150 * time.Millisecond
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

// runBash executes command in workDir with env, writing stdout and stderr
// directly to outPath, tailing the file tail through onOutput while running,
// leaving detached background jobs alive on normal exit, and killing the entire
// process group on timeout or context cancellation.
func runBash(ctx context.Context, command, workDir string, env []string, timeout time.Duration, outPath string, maxChars int, onOutput func(string)) (output string, failed bool, cancelled bool) {
	output, _, failed, cancelled = runBashExec(ctx, command, workDir, env, timeout, outPath, maxChars, onOutput)
	return output, failed, cancelled
}

func runBashExec(ctx context.Context, command, workDir string, env []string, timeout time.Duration, outPath string, maxChars int, onOutput func(string)) (output string, exitCode int, failed bool, cancelled bool) {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Sprintf("bash: could not create output directory: %v", err), 1, true, false
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Sprintf("bash: could not open output file: %v", err), 1, true, false
	}
	header := fmt.Sprintf("$ %s\n", command)
	headerLen := int64(len(header))
	if _, err := f.WriteString(header); err != nil {
		f.Close()
		return fmt.Sprintf("bash: could not write output header: %v", err), 1, true, false
	}

	cmd := shellCommand(command, env)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = f

	started := time.Now()
	if err := childproc.Start(cmd); err != nil {
		f.Close()
		return fmt.Sprintf("bash: could not start shell: %v", err), 1, true, false
	}

	var (
		stopTail chan struct{}
		tailDone chan struct{}
	)
	if onOutput != nil {
		stopTail = make(chan struct{})
		tailDone = make(chan struct{})
		go func() {
			defer close(tailDone)
			rf, err := os.Open(outPath)
			if err != nil {
				return
			}
			defer rf.Close()
			var last string
			emit := func() {
				cur := readTailFromFile(rf, headerLen, transcript.MaxToolOutput)
				if cur != "" && cur != last {
					last = cur
					onOutput(cur)
				}
			}
			ticker := time.NewTicker(bashLiveInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					emit()
				case <-stopTail:
					if ctx.Err() == nil {
						emit()
					}
					return
				}
			}
		}()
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
	elapsed := time.Since(started)
	f.Close()

	if stopTail != nil {
		close(stopTail)
		<-tailDone
	}

	if cancelled {
		return "[cancelled]", 1, true, true
	}

	exitCode = 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}

	raw := readBashOutput(outPath, headerLen)
	body := strings.TrimRight(raw, "\r\n")
	if maxChars > 0 {
		body = truncateMiddle(body, maxChars, outPath)
	}

	var footer string
	switch {
	case timedOut:
		footer = fmt.Sprintf("[timed out after %ds; process group killed]", int(timeout.Seconds()))
		failed = true
		if exitCode == 0 {
			exitCode = 124
		}
	case exitCode != 0:
		footer = fmt.Sprintf("[exit code %d, %.1fs]", exitCode, elapsed.Seconds())
		failed = true
	default:
		footer = fmt.Sprintf("[exit code 0, %.1fs]", elapsed.Seconds())
	}
	if body == "" {
		return footer, exitCode, failed, false
	}
	return body + "\n" + footer, exitCode, failed, false
}

// readTailFromFile returns up to maxBytes from the end of rf after bodyStart,
// trimming any split multi-byte UTF-8 rune at either boundary.
func readTailFromFile(rf *os.File, bodyStart, maxBytes int64) string {
	info, err := rf.Stat()
	if err != nil || info.Size() <= bodyStart {
		return ""
	}
	size := info.Size()
	start := bodyStart
	trimmed := false
	if maxBytes > 0 && size-bodyStart > maxBytes {
		start = size - maxBytes
		trimmed = true
	}
	buf := make([]byte, size-start)
	n, _ := rf.ReadAt(buf, start)
	buf = buf[:n]
	if trimmed {
		buf = trimUTF8Front(buf)
	}
	buf = trimUTF8Back(buf)
	return string(buf)
}

// readBashOutput reads the command output body after bodyStart from disk. When
// the body exceeds bashMaxReadBytes, only the first and last bashReadEdgeBytes
// are loaded into memory with an omission marker pointing to path.
func readBashOutput(path string, bodyStart int64) string {
	rf, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer rf.Close()
	info, err := rf.Stat()
	if err != nil || info.Size() <= bodyStart {
		return ""
	}
	bodyLen := info.Size() - bodyStart
	if bodyLen <= bashMaxReadBytes {
		buf := make([]byte, bodyLen)
		n, _ := rf.ReadAt(buf, bodyStart)
		return string(buf[:n])
	}

	head := make([]byte, bashReadEdgeBytes)
	hn, _ := rf.ReadAt(head, bodyStart)
	head = trimUTF8Back(head[:hn])

	tailOffset := info.Size() - bashReadEdgeBytes
	if tailOffset < bodyStart {
		tailOffset = bodyStart
	}
	tail := make([]byte, info.Size()-tailOffset)
	tn, _ := rf.ReadAt(tail, tailOffset)
	tail = trimUTF8Front(tail[:tn])

	omitted := bodyLen - int64(len(head)) - int64(len(tail))
	if omitted < 0 {
		omitted = 0
	}
	return fmt.Sprintf("%s\n…[%d bytes omitted; full output: %s]…\n%s", string(head), omitted, path, string(tail))
}

func trimUTF8Front(b []byte) []byte {
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return b
}

func trimUTF8Back(b []byte) []byte {
	for i := 1; i <= 3 && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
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
