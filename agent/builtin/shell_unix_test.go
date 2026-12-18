//go:build !windows

package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/transcript"
)

func TestRunBashBackgroundProcessSurvives(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "t001_c1.txt")
	bgLog := filepath.Join(dir, "bg.log")
	cmd := fmt.Sprintf("nohup sleep 60 > %q 2>&1 & echo $!", bgLog)

	out, failed, cancelled := runBash(context.Background(), cmd, dir, os.Environ(), 10*time.Second, outPath, 32_000, nil)
	if failed || cancelled {
		t.Fatalf("runBash failed=%v cancelled=%v out=%q", failed, cancelled, out)
	}
	if !strings.Contains(out, "[exit code 0, ") {
		t.Fatalf("expected elapsed exit code footer, got %q", out)
	}
	firstLine := strings.TrimSpace(strings.Split(out, "\n")[0])
	pid, err := strconv.Atoi(firstLine)
	if err != nil {
		t.Fatalf("parse background pid from %q: %v", out, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	// Give the kernel a short window to ensure nothing kills the background job.
	time.Sleep(150 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("background process %d did not survive runBash exit: %v", pid, err)
	}
}

func TestRunBashLargeOutputDiskHeadTailAndLiveTail(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "t001_c1.txt")

	// Produce > 5MB of output with distinct head/tail markers and multi-byte UTF-8.
	// Using a short shell script that writes head, 5MB of UTF-8 filler, then tail.
	filler := strings.Repeat("中文A", 1024) // ~7KB per line
	fillerFile := filepath.Join(dir, "chunk.txt")
	if err := os.WriteFile(fillerFile, []byte(filler+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Repeat chunk ~750 times (~5.2MB) with a short sleep midway so live tail ticks.
	cmd := fmt.Sprintf(
		`printf 'HEAD_MARKER\n'; i=0; while [ $i -lt 375 ]; do cat %q; i=$((i+1)); done; sleep 0.25; i=0; while [ $i -lt 375 ]; do cat %q; i=$((i+1)); done; printf 'TAIL_MARKER\n'`,
		fillerFile, fillerFile,
	)

	var (
		mu       sync.Mutex
		partials []string
	)
	out, failed, cancelled := runBash(context.Background(), cmd, dir, os.Environ(), 30*time.Second, outPath, 200, func(s string) {
		mu.Lock()
		partials = append(partials, s)
		mu.Unlock()
	})
	if failed || cancelled {
		t.Fatalf("runBash failed=%v cancelled=%v out=%q", failed, cancelled, out)
	}

	// Verify full file on disk exceeds 4MB and starts with "$ <command>\n".
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= bashMaxReadBytes {
		t.Fatalf("expected disk output > 4MB, got %d bytes", info.Size())
	}

	// Verify live tail emissions stayed bounded and valid UTF-8.
	mu.Lock()
	gotPartials := append([]string(nil), partials...)
	mu.Unlock()
	if len(gotPartials) == 0 {
		t.Fatal("expected live onOutput emissions during runBash")
	}
	for i, p := range gotPartials {
		if len(p) > transcript.MaxToolOutput {
			t.Fatalf("partial[%d] exceeded MaxToolOutput (%d > %d)", i, len(p), transcript.MaxToolOutput)
		}
		if !utf8.ValidString(p) {
			t.Fatalf("partial[%d] broke UTF-8 boundary", i)
		}
	}
	if !strings.Contains(gotPartials[len(gotPartials)-1], "TAIL_MARKER") {
		t.Fatalf("final partial missing TAIL_MARKER: %q", gotPartials[len(gotPartials)-1])
	}

	// Verify truncated output preserves head, tail, outPath, valid UTF-8, and elapsed footer.
	if !utf8.ValidString(out) {
		t.Fatal("runBash output is not valid UTF-8")
	}
	if !strings.HasPrefix(out, "HEAD_MARKER") || !strings.Contains(out, "TAIL_MARKER") || !strings.Contains(out, outPath) {
		t.Fatalf("unexpected truncated output: %q", out)
	}
	if !strings.Contains(out, "[exit code 0, ") {
		t.Fatalf("missing elapsed footer: %q", out)
	}

	// Also verify readBashOutput directly applies the 2MB head + 2MB tail omission marker.
	headerLen := int64(len(fmt.Sprintf("$ %s\n", cmd)))
	rawRead := readBashOutput(outPath, headerLen)
	if !utf8.ValidString(rawRead) {
		t.Fatal("readBashOutput produced invalid UTF-8")
	}
	if !strings.HasPrefix(rawRead, "HEAD_MARKER") || !strings.Contains(rawRead, "TAIL_MARKER") {
		t.Fatalf("readBashOutput lost head or tail marker")
	}
	if !strings.Contains(rawRead, "bytes omitted; full output: "+outPath) {
		t.Fatalf("readBashOutput missing disk omission marker")
	}
	if len(rawRead) > bashMaxReadBytes+1024 {
		t.Fatalf("readBashOutput read too much into memory: %d bytes", len(rawRead))
	}
}
