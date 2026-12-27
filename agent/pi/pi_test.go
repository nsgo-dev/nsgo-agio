package pi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

func TestReadSessionFollowsActiveBranch(t *testing.T) {
	lines := []string{
		`{"type":"session","version":3,"id":"s","cwd":"/tmp"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"one","timestamp":1}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"answer"}],"stopReason":"stop","usage":{"input":10,"output":2,"cacheRead":0,"cacheWrite":0,"totalTokens":0}}}`,
		`{"type":"message","id":"old","parentId":"u1","message":{"role":"user","content":"abandoned"}}`,
		`not json`,
		`{"type":"session_info","id":"n1","parentId":"a1","name":"Named"}`,
		`{"type":"message","id":"u2","parentId":"n1","message":{"role":"user","content":[{"type":"text","text":"two"}]}}`,
	}
	h, err := parseSession(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "Named" || len(h.Messages) != 3 {
		t.Fatalf("history: %+v", h)
	}
	if h.Messages[0].Content.Text() != "one" || h.Messages[1].Content.Text() != "answer" || h.Messages[2].Content.Text() != "two" {
		t.Fatalf("wrong branch: %+v", h.Messages)
	}
	if h.Messages[1].Usage.ContextTokens() != 12 {
		t.Fatal("component token fallback")
	}
}

func TestParseSessionEventsBoundsToolOutput(t *testing.T) {
	huge := strings.Repeat("Z", transcript.MaxToolOutput+500) + "END"
	hugeJSON, _ := json.Marshal(huge)
	lines := []string{
		`{"type":"session","version":3,"id":"s","cwd":"/tmp"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"run","timestamp":1000}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc1","name":"bash","arguments":{"command":"echo huge"}}],"timestamp":2000}}`,
		`{"type":"message","id":"tr1","parentId":"a1","message":{"role":"toolResult","toolCallId":"tc1","toolName":"bash","content":[{"type":"text","text":` + string(hugeJSON) + `}]}}`,
		`{"type":"message","id":"old","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"abandoned"}]}}`,
		`{"type":"message","id":"a2","parentId":"tr1","message":{"role":"assistant","content":[{"type":"text","text":"finished"}],"timestamp":3000}}`,
	}
	events, err := parseSessionEvents(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	want := transcript.BoundOutput(huge)
	var toolEnd *agent.Event
	for i := range events {
		if events[i].Type == agent.ToolEnd {
			toolEnd = &events[i]
		}
		if events[i].Text == "abandoned" {
			t.Fatal("abandoned branch included in history events")
		}
	}
	if toolEnd == nil || toolEnd.Text != want {
		t.Fatalf("toolEnd = %+v, want len %d", toolEnd, len(want))
	}
	turns := transcript.FromHistory(events)
	if len(turns) != 1 || turns[0].Prompt != "run" || turns[0].Final().Text != "finished" {
		t.Fatalf("turns = %+v", turns)
	}
}

func TestModelLevels(t *testing.T) {
	var m Model
	if err := json.Unmarshal([]byte(`{"id":"x","provider":"p","reasoning":true,"thinkingLevelMap":{"off":null,"minimal":null,"low":"low","high":"high","max":"max"}}`), &m); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.Levels(), ","); got != "low,medium,high,max" {
		t.Fatal(got)
	}
	xhigh := "xhigh"
	m.ThinkingLevelMap = map[string]*string{"xhigh": &xhigh}
	if got := strings.Join(m.Levels(), ","); got != "minimal,low,medium,high,xhigh" {
		t.Fatal(got)
	}
	m.ThinkingLevelMap = nil
	if got := strings.Join(m.Levels(), ","); got != "minimal,low,medium,high" {
		t.Fatal(got)
	}
	m.Reasoning = false
	if got := strings.Join(m.Levels(), ","); got != "" {
		t.Fatal(got)
	}
	if !Supported("1.1.0") || !Supported("2.0") || Supported("0.73.1") || Supported("") {
		t.Fatal("version gate")
	}
}

func TestDriverAppendsTheSystemPromptAndSkills(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "pi")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/args.txt"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id"
done
`
	os.WriteFile(fake, []byte(script), 0755)
	d := &Driver{Command: Command{Path: fake, Env: os.Environ()}}
	s, _, err := d.Start(agent.StartOptions{Dir: dir, SystemPrompt: "Be brief", Skills: []string{"/skills/a", "/skills/b"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if args, _ := os.ReadFile(filepath.Join(dir, "args.txt")); !strings.Contains(string(args), "--append-system-prompt\nBe brief\n--skill\n/skills/a\n--skill\n/skills/b\n") {
		t.Fatalf("args: %q", args)
	}
}

func TestEnvReachesPiAndItsCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "pi")
	script := `#!/bin/sh
sh -c 'echo "$AGIO_TEST_TASK $PATH"' > "$(dirname "$0")/env.txt"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id"
done
`
	os.WriteFile(fake, []byte(script), 0755)
	d := &Driver{Command: Command{Path: fake, Env: os.Environ()}}
	env := map[string]string{"AGIO_TEST_TASK": "t1", "PATH": "$PATH:/opt/test/bin"}
	s, _, err := d.Start(agent.StartOptions{Dir: dir, Env: env}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if data, _ := os.ReadFile(filepath.Join(dir, "env.txt")); string(data) != "t1 "+os.Getenv("PATH")+":/opt/test/bin\n" {
		t.Fatalf("env: %q", data)
	}
}

func TestMCPServersGoInATemporaryExtension(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "pi")
	// The fake keeps a copy, as the extension is removed with the session.
	script := `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/args.txt"
while [ $# -gt 0 ]; do [ "$1" = -e ] && cp "$2" "$(dirname "$0")/extension.js"; shift; done
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id"
done
`
	os.WriteFile(fake, []byte(script), 0755)
	d := &Driver{Command: Command{Path: fake, Env: os.Environ()}}
	servers := []agent.MCPServer{{Name: "docs", Command: "docs-mcp", Args: []string{"--stdio"}}, {Name: "web", URL: "https://example.com/mcp"}}
	s, _, err := d.Start(agent.StartOptions{Dir: dir, MCPServers: servers}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	_, file, ok := strings.Cut(string(args), "-e\n")
	file, _, _ = strings.Cut(file, "\n")
	source, _ := os.ReadFile(filepath.Join(dir, "extension.js"))
	if !ok || !strings.Contains(string(source), `{"docs":{"args":["--stdio"],"command":"docs-mcp"},"web":{"url":"https://example.com/mcp"}}`) ||
		!strings.Contains(string(source), "pi.registerMcpServer(name, config)") {
		t.Fatalf("args %q, extension %s", args, source)
	}
	s.Close(time.Second)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Dir(file)); os.IsNotExist(err) {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("extension left behind: %v", err)
		}
	}
}

// writeBunShim writes Bun's Windows shim for a node script: name.exe and the
// name.bunx metadata its target path is read from, encoded as Bun 1.4 does.
// A fake RPC peer exercises framing, correlation, events and shutdown.
func TestClientAgainstFakeProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "pi")
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *get_state*) printf '{"type":"agent_start"}\n{"id":"%s","type":"response","command":"get_state","success":true,"data":{"sessionId":"abc","sessionFile":"/s.jsonl","thinkingLevel":"high"}}\n' "$id" ;;
    *bad*) printf '{"id":"%s","type":"response","command":"bad","success":false,"error":"nope"}\n' "$id" ;;
  esac
done
`
	os.WriteFile(fake, []byte(script), 0755)
	events := make(chan Event, 4)
	exited := make(chan error, 1)
	c, err := Start(Options{Command: Command{Path: fake, Env: os.Environ()}, Dir: dir}, func(e Event) { events <- e }, func(err error) { exited <- err })
	if err != nil {
		t.Fatal(err)
	}
	var state State
	if err := c.CallInto(context.Background(), map[string]any{"type": "get_state"}, &state); err != nil || state.SessionID != "abc" || state.ThinkingLevel != "high" {
		t.Fatalf("state %+v %v", state, err)
	}
	if e := <-events; e.Type != "agent_start" {
		t.Fatal("event order")
	}
	if _, err := c.Call(context.Background(), map[string]any{"type": "bad"}); err == nil || err.Error() != "nope" {
		t.Fatalf("error response: %v", err)
	}
	c.Close(5 * time.Second)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}
	if _, err := c.Call(context.Background(), map[string]any{"type": "get_state"}); err != ErrClosed {
		t.Fatalf("closed call: %v", err)
	}
}

func TestSteerSendsSteerCommandAndFallsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "pi")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$(dirname "$0")/requests.txt"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"type":"prompt"'*)
      printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id"
      printf '{"type":"agent_start"}\n' ;;
    *'"message":"reject"'*'"type":"steer"'*)
      printf '{"id":"%s","type":"response","success":false,"error":"steer unsupported"}\n' "$id" ;;
    *'"type":"steer"'*)
      printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id"
      printf '{"type":"message_start","message":{"role":"user","content":"steer msg"}}\n'
      printf '{"type":"agent_settled","aborted":false}\n' ;;
    *)
      printf '{"id":"%s","type":"response","success":true,"data":{}}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	d := &Driver{Command: Command{Path: fake, Env: os.Environ()}}
	events := make(chan agent.Event, 16)
	s, _, err := d.Start(agent.StartOptions{Dir: dir}, func(e agent.Event) { events <- e }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)

	steerer, ok := s.(agent.Steerer)
	if !ok {
		t.Fatal("pi session does not implement agent.Steerer")
	}
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "idle"}); !errors.Is(err, agent.ErrSteerUnsupported) {
		t.Fatalf("idle Steer err = %v, want ErrSteerUnsupported", err)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "reject"}); !errors.Is(err, agent.ErrSteerUnsupported) {
		t.Fatalf("rejected Steer err = %v, want ErrSteerUnsupported", err)
	}
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "steer msg"}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	deadline := time.After(5 * time.Second)
	var sawUser, sawSettled bool
	for !sawSettled {
		select {
		case e := <-events:
			if e.Type == agent.UserMessage && e.Text == "steer msg" {
				sawUser = true
			}
			if e.Type == agent.Settled && !e.Aborted {
				sawSettled = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for settled")
		}
	}
	if !sawUser {
		t.Fatal("did not observe steered UserMessage event")
	}
	reqs, _ := os.ReadFile(filepath.Join(dir, "requests.txt"))
	if !strings.Contains(string(reqs), `"type":"steer"`) || !strings.Contains(string(reqs), `"message":"steer msg"`) {
		t.Fatalf("requests missing steer command: %s", reqs)
	}
}

func TestTranslateStreamsToolCallDeltasAndPopulatesUsageTokensAndGenerating(t *testing.T) {
	var events []agent.Event
	s := &session{emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }), ready: make(chan struct{})}
	close(s.ready)
	s.emitter.Open()

	s.translate(Event{Type: "agent_start"})
	s.translate(Event{Type: "message_start", Message: &Message{Role: "assistant"}})
	if s.callStarted.IsZero() {
		t.Fatal("assistant message_start did not set callStarted")
	}
	s.callStarted = time.Now().Add(-2 * time.Second)
	s.translate(Event{Type: "message_update", AssistantMessageEvent: &StreamEvent{Type: "toolcall_start", ID: "tc1", ToolName: "edit"}})
	s.translate(Event{Type: "message_update", AssistantMessageEvent: &StreamEvent{Type: "toolcall_delta", Delta: `{"path":"a.go"}`}})
	s.translate(Event{Type: "message_update", AssistantMessageEvent: &StreamEvent{Type: "toolcall_delta", Delta: ""}})
	s.translate(Event{
		Type: "message_end",
		Message: &Message{
			Role:    "assistant",
			Content: Content{{Type: "text", Text: "done"}},
			Usage:   &Usage{Input: 100, CacheRead: 800, CacheWrite: 300, Output: 60, TotalTokens: 1260},
		},
	})
	if !s.callStarted.IsZero() {
		t.Fatal("message_end did not clear callStarted")
	}

	var deltas []string
	var usage agent.Event
	for _, e := range events {
		if e.Type == agent.StreamDelta {
			deltas = append(deltas, e.Text)
		}
		if e.Type == agent.Usage {
			usage = e
		}
	}
	if len(deltas) != 1 || deltas[0] != `{"path":"a.go"}` {
		t.Fatalf("StreamDelta events = %q", deltas)
	}
	if usage.Tokens != 1260 || usage.Input != 1200 || usage.Cached != 800 || usage.Output != 60 || usage.Generating < 2*time.Second {
		t.Fatalf("live usage = %+v, want Tokens=1260 Input=1200 Cached=800 Output=60 Generating>=2s", usage)
	}

	// Saved session history populates Input and Output without live Generating.
	hist := HistoryEvents([]Message{
		{Role: "user", Content: Content{{Type: "text", Text: "hi"}}, Timestamp: 1000},
		{
			Role:      "assistant",
			Content:   Content{{Type: "text", Text: "hello"}},
			Usage:     &Usage{Input: 50, CacheRead: 400, CacheWrite: 50, Output: 25},
			Timestamp: 2000,
		},
	})
	turns := transcript.FromHistory(hist)
	if len(turns) != 1 || turns[0].Input != 500 || turns[0].Cached != 400 || turns[0].Output != 25 || turns[0].Generating != 0 {
		t.Fatalf("history turn = %+v, want Input=500 Cached=400 Output=25 Generating=0", turns)
	}
}

func TestParseSessionEventsNoStaleReuseAndMultiBlockText(t *testing.T) {
	lines := []string{
		`{"type":"session","version":3,"id":"s","cwd":"/tmp"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"part1"},{"type":"text","text":"part2"}],"timestamp":1000}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc1","name":"edit","arguments":{"file_path":"/a/b.go","content":"big"}}],"usage":{"input":10,"output":5,"cacheRead":20,"cacheWrite":5},"timestamp":2000}}`,
		`{"type":"message","id":"tr1","parentId":"a1","message":{"role":"toolResult","toolCallId":"tc1","toolName":"edit","isError":true,"content":[{"type":"text","text":"fail1"},{"type":"text","text":"fail2"}]}}`,
		`{"type":"message","id":"a2","parentId":"tr1","message":{"role":"assistant","content":[{"type":"text","text":"ok"}],"stopReason":"error","errorMessage":"boom","timestamp":3000}}`,
		`{"type":"message","id":"tr2","parentId":"a2","message":{"role":"toolResult","toolCallId":"tc2","toolName":"bash","content":"clean"}}`,
	}
	events, err := parseSessionEvents(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 7 {
		t.Fatalf("len(events) = %d, want 7: %+v", len(events), events)
	}
	if events[0].Text != "part1\npart2" {
		t.Fatalf("events[0] = %+v", events[0])
	}
	if events[1].Type != agent.ToolStart || events[1].Preview != "/a/b.go" {
		t.Fatalf("events[1] = %+v", events[1])
	}
	if events[2].Type != agent.Usage || events[2].Tokens != 40 || events[2].Input != 35 || events[2].Cached != 20 || events[2].Output != 5 {
		t.Fatalf("events[2] = %+v", events[2])
	}
	if events[3].Type != agent.ToolEnd || !events[3].Failed || events[3].Text != "fail1\nfail2" {
		t.Fatalf("events[3] = %+v", events[3])
	}
	if events[4].Type != agent.TextDone || events[4].Text != "ok" || events[5].Type != agent.Error || events[5].Text != "boom" {
		t.Fatalf("events[4..5] = %+v %+v", events[4], events[5])
	}
	if events[6].Type != agent.ToolEnd || events[6].Failed || events[6].Text != "clean" {
		t.Fatalf("events[6] = %+v", events[6])
	}
}
