package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/mcp"
	"github.com/oneo-me/nsgo-agio/transcript"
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
			sawUsage = ev.Tokens == 240 && ev.Window == 128000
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
	if len(turns) != 1 || turns[0].Prompt != "check env" || turns[0].Final() == nil || turns[0].Final().Text != "The value is hello-world." {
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

	cli := &chatClient{httpClient: srv.Client()}
	resp, err := cli.complete(context.Background(), chatRequest{
		Model:  ModelConfig{BaseURL: srv.URL, Model: "local-llm"},
		Items:  []map[string]any{{"role": "user", "content": "hi"}},
		Effort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "ok" || attempts.Load() != 3 || !cli.noStreamOptions || !cli.noReasoningEffort {
		t.Fatalf("resp=%+v attempts=%d flags=%v/%v", resp, attempts.Load(), cli.noStreamOptions, cli.noReasoningEffort)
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
