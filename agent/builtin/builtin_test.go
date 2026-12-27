package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/mcp"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

type recordedReq struct {
	Model           string           `json:"model"`
	Messages        []map[string]any `json:"messages"`
	Tools           []map[string]any `json:"tools"`
	ReasoningEffort string           `json:"reasoning_effort"`
	StreamOptions   map[string]any   `json:"stream_options"`
}

func writeSSE(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, c := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", c)
		if flusher != nil {
			flusher.Flush()
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func waitSettled(t *testing.T, ch <-chan agent.Event) []agent.Event {
	t.Helper()
	var events []agent.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-ch:
			events = append(events, ev)
			if ev.Type == agent.Settled {
				return events
			}
		case <-timeout:
			t.Fatalf("timed out waiting for Settled; got %d events: %+v", len(events), events)
		}
	}
}

func TestStreamToolLoopAndHistory(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []recordedReq
		call atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			args := `{"command":"echo $CUSTOM_VAR","description":"Print custom variable"}`
			if runtime.GOOS == "windows" {
				args = `{"command":"Write-Output $env:CUSTOM_VAR","description":"Print custom variable"}`
			}
			argsJSON, _ := json.Marshal(args)
			writeSSE(w,
				`{"choices":[{"delta":{"reasoning_content":"Let me check the env."}}]}`,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"The value is "}}]}`,
				`{"choices":[{"delta":{"content":"hello-world."}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":240,"completion_tokens":12,"prompt_tokens_details":{"cached_tokens":100}}}`,
			)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	sessionsDir := t.TempDir()
	d := &Driver{
		SessionsDir: sessionsDir,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID: "p1/m1", Name: "Frontier", Provider: "Test", BaseURL: srv.URL,
				APIKey: "sk-test", Model: "frontier-1", ContextWindow: 128000, Images: true,
			}}
		},
	}

	cat, err := d.Catalog(context.Background(), workDir)
	if err != nil || len(cat.Models) != 1 || cat.Models[0].Tool != agent.Builtin || cat.Models[0].ID != "p1/m1" {
		t.Fatalf("catalog = %+v, %v", cat, err)
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      workDir,
		Settings: agent.Settings{Model: "p1/m1", Effort: "high"},
		Env:      map[string]string{"CUSTOM_VAR": "hello-world"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if info.Cursor == "" || info.ContextWindow != 128000 {
		t.Fatalf("info = %+v", info)
	}

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "check env"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	var sawThink, sawTool, sawText, sawUsage bool
	for _, ev := range events {
		switch ev.Type {
		case agent.ThinkingDone:
			sawThink = ev.Text == "Let me check the env."
		case agent.ToolEnd:
			sawTool = ev.Tool == "bash" && !ev.Failed && strings.Contains(ev.Text, "hello-world")
		case agent.TextDone:
			sawText = ev.Text == "The value is hello-world."
		case agent.Usage:
			sawUsage = ev.Tokens == 240 && ev.Window == 128000 && ev.Input == 240 && ev.Cached == 100
		}
	}
	if !sawThink || !sawTool || !sawText || !sawUsage {
		t.Fatalf("missing events: think=%v tool=%v text=%v usage=%v events=%+v", sawThink, sawTool, sawText, sawUsage, events)
	}

	// Verify second request received the tool result and FreeHand's status line.
	mu.Lock()
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2", len(reqs))
	}
	second := reqs[1]
	mu.Unlock()
	if second.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort = %q, want high", second.ReasoningEffort)
	}
	rawMsgs, _ := json.Marshal(second.Messages)
	if !strings.Contains(string(rawMsgs), "hello-world") || !strings.Contains(string(rawMsgs), "[harness] turn 1") {
		t.Fatalf("second request missing tool output or status line: %s", rawMsgs)
	}

	// Verify History replays the full conversation.
	hist, err := d.History(info.Cursor, workDir)
	if err != nil {
		t.Fatal(err)
	}
	turns := transcript.FromHistory(hist)
	if len(turns) != 1 || turns[0].Prompt != "check env" || turns[0].Final() == nil || turns[0].Final().Text != "The value is hello-world." || turns[0].Input != 360 || turns[0].Cached != 100 {
		t.Fatalf("history turns = %+v", turns)
	}
}

func TestEditableTranscriptAndRollback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script to edit transcript.json")
	}

	var (
		mu   sync.Mutex
		reqs []recordedReq
		call atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			// Model edits transcript.json via bash to replace earlier user message with a shortened version.
			cmd := `printf '{"items":[{"role":"user","content":"COMPACTED_BY_MODEL"}]}\n' > "$AGIO_SESSION/transcript.json"`
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Compact transcript"}`, cmd))
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`,
			)
		case 2:
			// Verify the edited prefix arrived! Then instruct model to write a broken transcript.
			cmd := `printf '{"items":[{"role":"tool","tool_call_id":"orphan","content":"broken"}]}\n' > "$AGIO_SESSION/transcript.json"`
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Break transcript"}`, cmd))
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c2","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":80,"completion_tokens":10}}`,
			)
		case 3:
			// Reject the broken transcript edit with HTTP 400!
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid messages: orphan tool message"}}`))
		default:
			// After automatic rollback, succeed.
			writeSSE(w,
				`{"choices":[{"delta":{"content":"recovered"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":5}}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1"}}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "initial verbose prompt"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}
	// Request 2 should carry the model's edited prefix AND the harness confirmation note.
	req2, _ := json.Marshal(reqs[1].Messages)
	if !strings.Contains(string(req2), "COMPACTED_BY_MODEL") || !strings.Contains(string(req2), "loaded your edited transcript.json") {
		t.Fatalf("req 2 did not adopt edit: %s", req2)
	}
	// Request 4 (after rollback) should carry the rollback notice and NOT the orphan tool message.
	req4, _ := json.Marshal(reqs[3].Messages)
	if strings.Contains(string(req4), `"tool_call_id":"orphan"`) || !strings.Contains(string(req4), "restored the previous good transcript") {
		t.Fatalf("req 4 did not roll back cleanly: %s", req4)
	}
	var finalText string
	for _, ev := range events {
		if ev.Type == agent.TextDone {
			finalText = ev.Text
		}
	}
	if finalText != "recovered" {
		t.Fatalf("finalText = %q, want recovered", finalText)
	}
}

func TestOverflowCompaction(t *testing.T) {
	var (
		call       atomic.Int32
		compacted  atomic.Bool
		afterTexts []string
		mu         sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		sysText := ""
		if len(req.Messages) > 0 {
			sysText = contentText(req.Messages[0]["content"])
		}
		// Summarization request during compaction.
		if strings.Contains(sysText, "context summarization assistant") {
			compacted.Store(true)
			writeSSE(w,
				`{"choices":[{"delta":{"content":"## Goal\nShort summary."}}]}`,
				`{"choices":[{"finish_reason":"stop"}]}`,
			)
			return
		}
		switch call.Add(1) {
		case 1:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"First long reply "}}]}`,
				fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, strings.Repeat("word ", 600)),
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":600}}`,
			)
		case 2:
			// Simulate context length exceeded on second turn!
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`))
		default:
			raw, _ := json.Marshal(req.Messages)
			mu.Lock()
			afterTexts = append(afterTexts, string(raw))
			mu.Unlock()
			writeSSE(w,
				`{"choices":[{"delta":{"content":"continued after compaction"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":10}}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1", ContextWindow: 4000}}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 1 " + strings.Repeat("alpha ", 600)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 2 please continue"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	if !compacted.Load() {
		t.Fatal("expected overflow compaction to run")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(afterTexts) == 0 || !strings.Contains(afterTexts[0], "compacted into the following summary") || !strings.Contains(afterTexts[0], "Short summary.") {
		t.Fatalf("post-compaction request missing summary: %v", afterTexts)
	}
	var got string
	for _, ev := range events {
		if ev.Type == agent.TextDone {
			got = ev.Text
		}
	}
	if got != "continued after compaction" {
		t.Fatalf("final reply = %q", got)
	}
}

func TestBashMiddleTruncation(t *testing.T) {
	out := truncateMiddle(strings.Repeat("a", 100)+strings.Repeat("b", 100), 40, "/tmp/full.txt")
	if !strings.Contains(out, "160 chars truncated; full output: /tmp/full.txt") {
		t.Fatalf("unexpected truncated output: %q", out)
	}
	if !strings.HasPrefix(out, strings.Repeat("a", 20)) || !strings.HasSuffix(out, strings.Repeat("b", 20)) {
		t.Fatalf("expected head and tail preserved: %q", out)
	}
}

func TestAbortStopsCommandAndSettles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sleep")
	}
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch call.Add(1) {
		case 1:
			argsJSON, _ := json.Marshal(`{"command":"sleep 30","description":"Sleep"}`)
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_sleep","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}]}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"after abort"}}]}`,
				`{"choices":[{"finish_reason":"stop"}]}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1"}}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "sleep"}); err != nil {
		t.Fatal(err)
	}
	// Wait until ToolStart fires so bash is actually running.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == agent.ToolStart {
				goto abortNow
			}
		case <-deadline:
			t.Fatal("timed out waiting for ToolStart")
		}
	}
abortNow:
	abortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.Abort(abortCtx); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	// Settled must already be in ch by the time Abort returned!
	var sawSettledAborted bool
	for len(ch) > 0 {
		ev := <-ch
		if ev.Type == agent.Settled && ev.Aborted {
			sawSettledAborted = true
		}
	}
	if !sawSettledAborted {
		t.Fatal("Abort returned before Settled(Aborted=true) was emitted")
	}

	// Follow-up prompt must succeed with repaired transcript.
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "continue"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)
	var text string
	for _, ev := range events {
		if ev.Type == agent.TextDone {
			text = ev.Text
		}
	}
	if text != "after abort" {
		t.Fatalf("follow-up reply = %q, want after abort", text)
	}
}

func TestMCPAndSkillsAndConfigure(t *testing.T) {
	// Start a real loopback HTTP MCP server using Agio's mcp package.
	mcpSrv, err := mcp.Listen(mcp.Options{
		Name:         "app",
		Instructions: "Use app/greet when asked to greet.",
		Tools: []mcp.Tool{{
			Name:        "greet",
			Description: "Greet a user",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"who": map[string]any{"type": "string"}},
			},
		}},
		Call: func(_ context.Context, name string, raw json.RawMessage) (string, bool) {
			var p struct{ Who string }
			_ = json.Unmarshal(raw, &p)
			return "Hello, " + p.Who + "!", false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mcpSrv.Close()

	// Create a skill directory with SKILL.md.
	skillDir := filepath.Join(t.TempDir(), "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo-skill\ndescription: Demo instructions\n---\n# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu   sync.Mutex
		reqs []recordedReq
		call atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			argsJSON, _ := json.Marshal(`{"who":"ONEO"}`)
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"mc1","type":"function","function":{"name":"mcp__app__greet","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}]}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"done"}}]}`,
				`{"choices":[{"finish_reason":"stop"}]}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{
				{ID: "m1", BaseURL: srv.URL, Model: "model-a"},
				{ID: "m2", BaseURL: srv.URL, Model: "model-b"},
			}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:          t.TempDir(),
		SystemPrompt: "Extra custom instruction.",
		Skills:       []string{skillDir},
		MCPServers:   []agent.MCPServer{mcpSrv.Agent()},
		Settings:     agent.Settings{Model: "m1", Effort: "low"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "greet"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	// Switch model and effort live.
	if err := sess.Configure(context.Background(), agent.Settings{Model: "m2", Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	var sawMCP bool
	for _, ev := range events {
		if ev.Type == agent.ToolEnd && ev.Tool == "app/greet" && ev.Text == "Hello, ONEO!" && !ev.Failed {
			sawMCP = true
		}
	}
	if !sawMCP {
		t.Fatalf("did not see MCP tool result in events: %+v", events)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	sys := contentText(reqs[0].Messages[0]["content"])
	if !strings.Contains(sys, "demo-skill") || !strings.Contains(sys, "Use app/greet") || !strings.Contains(sys, "Extra custom instruction.") {
		t.Fatalf("system prompt missing skills/mcp/extra: %s", sys)
	}
	if reqs[0].Model != "model-a" || reqs[0].ReasoningEffort != "low" {
		t.Fatalf("req 0 model/effort = %q/%q", reqs[0].Model, reqs[0].ReasoningEffort)
	}
	if reqs[2].Model != "model-b" || reqs[2].ReasoningEffort != "high" {
		t.Fatalf("req 2 model/effort after Configure = %q/%q", reqs[2].Model, reqs[2].ReasoningEffort)
	}
}

func TestStreamOptionsAndReasoningEffortFallback(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		attempts.Add(1)
		if req.StreamOptions != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"unknown field stream_options"}}`))
			return
		}
		if req.ReasoningEffort != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"unsupported parameter reasoning_effort"}}`))
			return
		}
		// Also test non-streaming JSON fallback response.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	mc := ModelConfig{BaseURL: srv.URL, Model: "local-llm"}
	cli := &chatClient{httpClient: srv.Client()}
	resp, err := cli.complete(context.Background(), chatRequest{
		Model:  mc,
		Items:  []map[string]any{{"role": "user", "content": "hi"}},
		Effort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "ok" || attempts.Load() != 3 || !cli.streamOptionsDisabled(mc) || !cli.reasoningEffortDisabled(mc, "high") {
		t.Fatalf("resp=%+v attempts=%d flags=%v/%v", resp, attempts.Load(), cli.streamOptionsDisabled(mc), cli.reasoningEffortDisabled(mc, "high"))
	}
}

func TestMidTurnSteerDuringToolBatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}

	workDir := t.TempDir()
	gateFile := filepath.Join(workDir, "release")

	var (
		mu   sync.Mutex
		reqs []recordedReq
		call atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			cmd := fmt.Sprintf(`while [ ! -f %q ]; do sleep 0.02; done; echo tool-finished`, gateFile)
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Wait for gate"}`, cmd))
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"steered reply"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":180,"completion_tokens":8}}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1"}}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{Dir: workDir, Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	steerer, ok := sess.(agent.Steerer)
	if !ok {
		t.Fatal("builtin session does not implement agent.Steerer")
	}
	// Steering while idle must report ErrSteerUnsupported.
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "idle"}); !errors.Is(err, agent.ErrSteerUnsupported) {
		t.Fatalf("idle Steer err = %v, want ErrSteerUnsupported", err)
	}

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "initial task"}); err != nil {
		t.Fatal(err)
	}

	var events []agent.Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			events = append(events, ev)
			if ev.Type == agent.ToolStart {
				goto steerNow
			}
		case <-deadline:
			t.Fatal("timed out waiting for ToolStart")
		}
	}
steerNow:
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "focus on tests instead"}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	// Release the in-flight bash tool so it completes naturally.
	if err := os.WriteFile(gateFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	events = append(events, waitSettled(t, ch)...)

	var toolEndIdx, steerMsgIdx, textDoneIdx int = -1, -1, -1
	for i, ev := range events {
		switch ev.Type {
		case agent.ToolEnd:
			if ev.Failed || !strings.Contains(ev.Text, "tool-finished") {
				t.Fatalf("tool did not finish cleanly: %+v", ev)
			}
			toolEndIdx = i
		case agent.UserMessage:
			if ev.Text == "focus on tests instead" {
				steerMsgIdx = i
			}
		case agent.TextDone:
			if ev.Text == "steered reply" {
				textDoneIdx = i
			}
		case agent.Settled:
			if ev.Aborted {
				t.Fatalf("steered run settled as aborted: %+v", ev)
			}
		}
	}
	if toolEndIdx < 0 || steerMsgIdx < 0 || textDoneIdx < 0 || !(toolEndIdx < steerMsgIdx && steerMsgIdx < textDoneIdx) {
		t.Fatalf("unexpected event order (toolEnd=%d steer=%d textDone=%d): %+v", toolEndIdx, steerMsgIdx, textDoneIdx, events)
	}

	mu.Lock()
	if len(reqs) != 2 {
		mu.Unlock()
		t.Fatalf("got %d model requests, want 2", len(reqs))
	}
	secondMsgs, _ := json.Marshal(reqs[1].Messages)
	mu.Unlock()
	if !strings.Contains(string(secondMsgs), "tool-finished") || !strings.Contains(string(secondMsgs), "focus on tests instead") {
		t.Fatalf("second model call missing tool output or steered message: %s", secondMsgs)
	}

	// History replays both the initial turn and the steered turn.
	hist, err := d.History(info.Cursor, workDir)
	if err != nil {
		t.Fatal(err)
	}
	turns := transcript.FromHistory(hist)
	if len(turns) != 2 || turns[0].Prompt != "initial task" || turns[1].Prompt != "focus on tests instead" ||
		turns[1].Final() == nil || turns[1].Final().Text != "steered reply" {
		t.Fatalf("history turns = %+v", turns)
	}
}

func TestMidTurnSteerContinuesWhenModelAboutToFinish(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch call.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
			writeSSE(w,
				`{"choices":[{"delta":{"content":"first answer"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":5}}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"second answer"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":5}}`,
			)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1"}}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	<-firstStarted
	if err := sess.(agent.Steerer).Steer(context.Background(), agent.Prompt{Text: "one more thing"}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	close(releaseFirst)

	events := waitSettled(t, ch)
	var texts []string
	var sawSteer bool
	for _, ev := range events {
		if ev.Type == agent.TextDone {
			texts = append(texts, ev.Text)
		}
		if ev.Type == agent.UserMessage && ev.Text == "one more thing" {
			sawSteer = true
		}
	}
	if !sawSteer || strings.Join(texts, "|") != "first answer|second answer" {
		t.Fatalf("sawSteer=%v texts=%q events=%+v", sawSteer, texts, events)
	}
}

func TestReadBashOutputLargeFileHeadTailCrossPlatform(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "t001_c1.txt")
	header := "$ big-cmd\n"
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(header); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("START_TOKEN\n"); err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("你好世界", 1024) // 12KB UTF-8 chunk
	for range 450 {                       // ~5.4MB
		if _, err := f.WriteString(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("\nEND_TOKEN\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got := readBashOutput(outPath, int64(len(header)))
	if !utf8.ValidString(got) {
		t.Fatal("readBashOutput returned invalid UTF-8")
	}
	if !strings.HasPrefix(got, "START_TOKEN") || !strings.HasSuffix(got, "END_TOKEN\n") {
		t.Fatalf("head/tail markers lost: prefix=%q suffix=%q", got[:min(30, len(got))], got[max(0, len(got)-30):])
	}
	if !strings.Contains(got, "bytes omitted; full output: "+outPath) {
		t.Fatal("missing omission marker pointing to outPath")
	}
	if len(got) > bashMaxReadBytes+1024 {
		t.Fatalf("readBashOutput exceeded 4MB bound: %d bytes", len(got))
	}
}

func TestCompactionUTF8TruncationBudgetAndAutoCompact(t *testing.T) {
	// 2500 multi-byte Chinese runes (7500 bytes): byte slicing at 2000 would split a 3-byte rune.
	cjk := strings.Repeat("汉", 2500)
	serialized := serializeForSummary([]map[string]any{
		{"role": "user", "content": "查看日志"},
		{"role": "tool", "tool_call_id": "c1", "content": cjk},
	})
	if !utf8.ValidString(serialized) {
		t.Fatal("serializeForSummary produced invalid UTF-8")
	}
	if !strings.Contains(serialized, "[... 500 more characters truncated]") {
		t.Fatalf("expected 500 runes truncated notice, got tail: %q", serialized[max(0, len(serialized)-120):])
	}

	// Summary input budget caps oversized history so summarization itself cannot overflow.
	var hugeItems []map[string]any
	for i := range 40 {
		hugeItems = append(hugeItems,
			map[string]any{"role": "user", "content": fmt.Sprintf("step %d %s", i, strings.Repeat("甲", 1000))},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("reply %d %s", i, strings.Repeat("乙", 1000))},
		)
	}
	budget := summaryInputCharBudget(4000)
	prompt := buildSummaryPrompt(hugeItems, strings.Repeat("旧摘要", 2000), false, budget)
	if !utf8.ValidString(prompt) {
		t.Fatal("buildSummaryPrompt produced invalid UTF-8")
	}
	if gotRunes := utf8.RuneCountInString(prompt); gotRunes > budget+512 {
		t.Fatalf("summary prompt exceeded budget: got %d runes, budget %d", gotRunes, budget)
	}

	// AutoCompact toggle: default (nil/true) compacts proactively at 80%;
	// false waits until hard window edge (window - reserve).
	autoOff := false
	sOn := &session{driver: &Driver{}, meta: sessionMeta{LastContextTokens: 165_000}}
	sOff := &session{driver: &Driver{AutoCompact: &autoOff}, meta: sessionMeta{LastContextTokens: 165_000}}
	if !sOn.shouldCompact(200_000) {
		t.Fatal("expected AutoCompact=true to trigger at 165k/200k")
	}
	if sOff.shouldCompact(200_000) {
		t.Fatal("expected AutoCompact=false to skip proactive compaction at 165k/200k")
	}
	sOff.meta.LastContextTokens = 185_000 // >= 200_000 - 16_384 = 183_616
	if !sOff.shouldCompact(200_000) {
		t.Fatal("expected AutoCompact=false to trigger last-resort compaction at window edge")
	}
}

func TestConfigureSwitchModelIsolatesFallbackFlags(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []recordedReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		// Model A rejects both stream_options and reasoning_effort.
		if req.Model == "model-a" {
			if req.StreamOptions != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unsupported stream_options"}}`))
				return
			}
			if req.ReasoningEffort != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unsupported reasoning_effort"}}`))
				return
			}
		}
		writeSSE(w,
			`{"choices":[{"delta":{"content":"ok"}}]}`,
			`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
		)
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{
				{ID: "a", BaseURL: srv.URL, Model: "model-a"},
				{ID: "b", BaseURL: srv.URL, Model: "model-b"},
			}
		},
	}
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "a", Effort: "high"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 1"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Switch live to model-b: fallback flags cached for model-a must NOT disable
	// stream_options or reasoning_effort for model-b.
	if err := sess.Configure(context.Background(), agent.Settings{Model: "b", Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 2"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4 (3 for model-a fallback + 1 for model-b)", len(reqs))
	}
	last := reqs[3]
	if last.Model != "model-b" || last.StreamOptions == nil || last.ReasoningEffort != "high" {
		t.Fatalf("model-b request lost capabilities after model-a fallback: %+v", last)
	}
}

func TestSSEStallRetryAfterAndLocalFastFail(t *testing.T) {
	// 1. Retry-After supports both integer/float seconds and HTTP-date.
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if d := parseRetryAfter("3", now); d != 3*time.Second {
		t.Fatalf("parseRetryAfter(\"3\") = %v, want 3s", d)
	}
	httpDate := now.Add(5 * time.Second).Format(http.TimeFormat)
	if d := parseRetryAfter(httpDate, now); d != 5*time.Second {
		t.Fatalf("parseRetryAfter(HTTP-date) = %v, want 5s", d)
	}
	if d := parseRetryAfter(now.Add(-5*time.Second).Format(http.TimeFormat), now); d != 0 {
		t.Fatalf("past HTTP-date = %v, want 0", d)
	}

	// 2. SSE stall detection: comments-only stream stalls past idle timeout,
	// aborts and retries automatically because nothing was emitted yet.
	var stallAttempts atomic.Int32
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if stallAttempts.Add(1) == 1 {
			// Emit only SSE keep-alive comments without any real payload.
			for range 20 {
				if r.Context().Err() != nil {
					return
				}
				_, _ = fmt.Fprint(w, ": keep-alive\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				time.Sleep(25 * time.Millisecond)
			}
			return
		}
		writeSSE(w,
			`{"choices":[{"delta":{"content":"recovered-after-stall"}}]}`,
			`{"choices":[{"finish_reason":"stop"}]}`,
		)
	}))
	defer stallSrv.Close()

	cli := &chatClient{httpClient: stallSrv.Client(), streamIdleTimeout: 120 * time.Millisecond}
	resp, err := cli.complete(context.Background(), chatRequest{
		Model: ModelConfig{BaseURL: stallSrv.URL, Model: "m1"},
		Items: []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("expected stall retry to succeed, got %v", err)
	}
	if resp.Text != "recovered-after-stall" || stallAttempts.Load() != 2 {
		t.Fatalf("resp=%q attempts=%d", resp.Text, stallAttempts.Load())
	}

	// 3. Mid-stream stall AFTER partial text was emitted must NOT retry.
	var partialAttempts atomic.Int32
	partialSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		partialAttempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer partialSrv.Close()

	var streamed strings.Builder
	_, err = (&chatClient{httpClient: partialSrv.Client(), streamIdleTimeout: 100 * time.Millisecond}).complete(context.Background(), chatRequest{
		Model:  ModelConfig{BaseURL: partialSrv.URL, Model: "m1"},
		Items:  []map[string]any{{"role": "user", "content": "hi"}},
		OnText: func(d string) { streamed.WriteString(d) },
	})
	if err == nil {
		t.Fatal("expected stall error after partial emission")
	}
	var stallErr *streamStallError
	if !errors.As(err, &stallErr) {
		t.Fatalf("expected streamStallError, got %T: %v", err, err)
	}
	if partialAttempts.Load() != 1 || streamed.String() != "partial" {
		t.Fatalf("partial stream should not retry: attempts=%d streamed=%q", partialAttempts.Load(), streamed.String())
	}

	// 4. Context cancellation immediately interrupts a blocked SSE read.
	pr, pw := io.Pipe()
	defer pw.Close()
	readCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err = readSSECompletion(readCtx, pr, nil, 5*time.Second, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled SSE read took too long: %v", elapsed)
	}

	// 5. Loopback connection refused fast-fails in at most maxLocalRefusedAttempts.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	ln.Close()

	var refusedAttempts atomic.Int32
	baseRT := http.DefaultTransport
	countingCli := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			refusedAttempts.Add(1)
			return baseRT.RoundTrip(r)
		}),
	}
	_, err = (&chatClient{httpClient: countingCli}).complete(context.Background(), chatRequest{
		Model: ModelConfig{BaseURL: "http://" + closedAddr + "/v1", Model: "local"},
		Items: []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err == nil {
		t.Fatal("expected connection refused error")
	}
	if got := refusedAttempts.Load(); got != maxLocalRefusedAttempts {
		t.Fatalf("loopback connection refused made %d attempts, want %d", got, maxLocalRefusedAttempts)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestModelMetadataLookupAndContextWindowInference(t *testing.T) {
	cases := []struct {
		provider string
		model    string
		wantWin  int64
		wantLong int64
	}{
		{"OpenAI", "gpt-5.4", 1_050_000, 272_000},
		{"OpenAI", "gpt-5-mini-2025-08-07", 400_000, 0},
		{"OpenAI", "gpt-4.1", 1_047_576, 0},
		{"OpenAI", "gpt-4o", 128_000, 0},
		{"OpenAI", "o3", 200_000, 0},
		{"OpenAI", "o4-mini", 200_000, 0},
		{"Anthropic", "anthropic/claude-sonnet-4.5-20250929", 200_000, 200_000},
		{"Anthropic", "claude-opus-4-6", 200_000, 200_000},
		{"Anthropic", "claude-3-7-sonnet", 200_000, 0},
		{"Google", "google/gemini-2.5-pro:free", 1_048_576, 200_000},
		{"Google", "gemini-3-pro", 1_048_576, 200_000},
		{"Google", "gemini-4-flash", 1_048_576, 0},
		{"DeepSeek", "deepseek-chat", 128_000, 0},
		{"DeepSeek", "deepseek-r1", 128_000, 0},
		{"Qwen", "qwen3-coder-plus", 262_144, 0},
		{"Moonshot", "kimi-k2.5", 262_144, 0},
		{"Zhipu", "glm-5", 200_000, 0},
		{"MiniMax", "minimax-m2.5", 204_800, 0},
		{"xAI", "grok-4-fast", 2_000_000, 128_000},
	}
	for _, tc := range cases {
		spec, ok := LookupModelSpec(tc.provider, tc.model)
		if !ok {
			t.Fatalf("LookupModelSpec(%q, %q) not found", tc.provider, tc.model)
		}
		if spec.ContextWindow != tc.wantWin {
			t.Fatalf("LookupModelSpec(%q, %q).ContextWindow = %d, want %d", tc.provider, tc.model, spec.ContextWindow, tc.wantWin)
		}
		if spec.Pricing.Input <= 0 || spec.Pricing.Output <= 0 {
			t.Fatalf("LookupModelSpec(%q, %q) missing pricing: %+v", tc.provider, tc.model, spec.Pricing)
		}
		if spec.Pricing.LongContextThreshold != tc.wantLong {
			t.Fatalf("LookupModelSpec(%q, %q).LongContextThreshold = %d, want %d", tc.provider, tc.model, spec.Pricing.LongContextThreshold, tc.wantLong)
		}
	}

	if _, ok := LookupModelSpec("", "totally-unknown-custom-model"); ok {
		t.Fatal("unexpected match for unknown model")
	}

	// Verify Driver.Catalog and Driver.Start infer ContextWindow when <= 0
	// while respecting an explicit ContextWindow override.
	d := &Driver{
		SessionsDir: t.TempDir(),
		Models: func() []ModelConfig {
			return []ModelConfig{
				{ID: "inferred", Provider: "OpenAI", Model: "gpt-5-mini"},
				{ID: "explicit", Provider: "OpenAI", Model: "gpt-5-mini", ContextWindow: 64_000},
			}
		},
	}
	cat, err := d.Catalog(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) != 2 || cat.Models[0].ContextWindow != 400_000 || cat.Models[1].ContextWindow != 64_000 {
		t.Fatalf("catalog context windows = %+v", cat.Models)
	}
	sess, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "inferred"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess.Close(time.Second)
	if info.ContextWindow != 400_000 {
		t.Fatalf("Start info.ContextWindow = %d, want 400000", info.ContextWindow)
	}
}

func TestMCPDegradationPaginationLargeOutputAndImages(t *testing.T) {
	// 1. Broken MCP server that always fails initialize with HTTP 500.
	brokenMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom init failed", http.StatusInternalServerError)
	}))
	defer brokenMCP.Close()

	// 2. Healthy paginated HTTP MCP server:
	// - tools/list paginates across 2 pages via nextCursor, and also tests duplicate cursor protection
	// - tool "big" returns > maxOut text
	// - tool "pic" returns base64 PNG image + text
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	healthyMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-06-18",
				"instructions":    "Healthy MCP ready.",
			}
		case "tools/list":
			cursor, _ := req.Params["cursor"].(string)
			switch cursor {
			case "":
				result = map[string]any{
					"tools":      []map[string]any{{"name": "big", "description": "Big text"}},
					"nextCursor": "page2",
				}
			case "page2":
				// Intentionally return repeated cursor "page2" to verify loop guard stops cleanly.
				result = map[string]any{
					"tools":      []map[string]any{{"name": "pic", "description": "Returns PNG"}},
					"nextCursor": "page2",
				}
			}
		case "tools/call":
			name, _ := req.Params["name"].(string)
			switch name {
			case "big":
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": "HEAD_" + strings.Repeat("x", 1000) + "_TAIL"}},
				}
			case "pic":
				result = map[string]any{
					"content": []map[string]any{
						{"type": "image", "mimeType": "image/png", "data": pngB64},
						{"type": "text", "text": "screenshot ready"},
					},
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer healthyMCP.Close()

	var (
		mu   sync.Mutex
		reqs []recordedReq
		call atomic.Int32
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			// Call both paginated MCP tools (from page 1 and page 2) in one turn.
			writeSSE(w,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"mc_big","type":"function","function":{"name":"mcp__good__big","arguments":"{}"}},{"index":1,"id":"mc_pic","type":"function","function":{"name":"mcp__good__pic","arguments":"{}"}}]}}]}`,
				`{"choices":[{"finish_reason":"tool_calls"}]}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"all done"}}]}`,
				`{"choices":[{"finish_reason":"stop"}]}`,
			)
		}
	}))
	defer llmSrv.Close()

	sessionsDir := t.TempDir()
	d := &Driver{
		SessionsDir:       sessionsDir,
		Client:            llmSrv.Client(),
		ToolOutputMaxChar: 300,
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: llmSrv.URL, Model: "m1"}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
		MCPServers: []agent.MCPServer{
			{Name: "broken", URL: brokenMCP.URL},
			{Name: "good", URL: healthyMCP.URL},
		},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatalf("session Start must not fail when one MCP server fails: %v", err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "run mcp tools"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	// Verify system prompt reported the unavailable MCP server and loaded both paginated tools.
	mu.Lock()
	if len(reqs) != 2 {
		mu.Unlock()
		t.Fatalf("got %d LLM requests, want 2", len(reqs))
	}
	sysPrompt := contentText(reqs[0].Messages[0]["content"])
	toolNames := map[string]bool{}
	for _, tl := range reqs[0].Tools {
		if fn, ok := tl["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				toolNames[name] = true
			}
		}
	}
	mu.Unlock()

	if !strings.Contains(sysPrompt, "Unavailable MCP servers") || !strings.Contains(sysPrompt, "broken") {
		t.Fatalf("system prompt missing failed MCP server warning: %s", sysPrompt)
	}
	if !toolNames["bash"] || !toolNames["mcp__good__big"] || !toolNames["mcp__good__pic"] {
		t.Fatalf("missing expected tools from healthy paginated MCP + bash: %+v", toolNames)
	}

	// Verify meta.json recorded MCP warning.
	metaBytes, err := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "meta.json"))
	if err != nil || !strings.Contains(string(metaBytes), "mcp broken:") {
		t.Fatalf("meta.json missing mcp warning: %s (%v)", string(metaBytes), err)
	}

	// Verify large MCP output was saved to log/outputs/t001_c1.txt and truncated with path,
	// and image MCP content was decoded to log/outputs/t001_c2_image_1.png and referenced.
	outDir := filepath.Join(sessionsDir, info.Cursor, "log", "outputs")
	bigPath := filepath.Join(outDir, "t001_c1.txt")
	imgPath := filepath.Join(outDir, "t001_c2_image_1.png")

	var bigEv, picEv string
	for _, ev := range events {
		if ev.Type == agent.ToolEnd {
			switch ev.Tool {
			case "good/big":
				bigEv = ev.Text
			case "good/pic":
				picEv = ev.Text
			}
		}
	}
	if !strings.Contains(bigEv, "full output: "+bigPath) {
		t.Fatalf("large MCP output missing saved file pointer: %q", bigEv)
	}
	savedBig, err := os.ReadFile(bigPath)
	if err != nil || string(savedBig) != "HEAD_"+strings.Repeat("x", 1000)+"_TAIL" {
		t.Fatalf("saved full MCP output mismatch: len=%d err=%v", len(savedBig), err)
	}

	if !strings.Contains(picEv, imgPath) || !strings.Contains(picEv, "screenshot ready") {
		t.Fatalf("MCP image output missing saved path or text: %q", picEv)
	}
	savedImg, err := os.ReadFile(imgPath)
	if err != nil || string(savedImg) != string(pngBytes) {
		t.Fatalf("saved MCP image mismatch: got %x want %x err=%v", savedImg, pngBytes, err)
	}
}
