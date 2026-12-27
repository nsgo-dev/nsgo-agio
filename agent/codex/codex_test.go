package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// fakeCodex answers the app-server requests Agio sends, appending them to
// requests.txt beside the script. A "Slow" prompt starts a turn that only an
// interrupt completes. What a command it runs sees of the session's
// environment goes to env.txt.
const fakeCodex = `#!/bin/sh
echo "$*" >> "$(dirname "$0")/args.txt"
while [ "$1" = "-c" ]; do shift 2; done
[ "$1" = "app-server" ] || exit 2
sh -c 'echo "$AGIO_TEST_TASK $PATH"' >> "$(dirname "$0")/env.txt"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$(dirname "$0")/requests.txt"
  id=$(printf '%s' "$line" | sed -n 's/^{"id":\([0-9]*\),.*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"id":%s,"result":{"userAgent":"fake"}}\n' "$id" ;;
    *'"method":"initialized"'*) ;;
    *'"method":"model/list"'*)
      printf '{"id":%s,"result":{"data":[{"model":"gpt-6-luna","displayName":"gpt-6-luna","hidden":false,"isDefault":true,"defaultReasoningEffort":"medium","supportedReasoningEfforts":[{"reasoningEffort":"none"},{"reasoningEffort":"low"},{"reasoningEffort":"medium"}],"inputModalities":["text","image"],"serviceTiers":[{"id":"priority","name":"Fast","description":"2x speed"}]},{"model":"hidden-one","hidden":true}],"nextCursor":null}}\n' "$id" ;;
    *'"method":"thread/start"'*|*'"method":"thread/resume"'*)
      printf '{"method":"thread/started","params":{"thread":{"id":"t1"}}}\n'
      printf '{"id":%s,"result":{"thread":{"id":"t1"},"model":"gpt-6-luna","reasoningEffort":"low"}}\n' "$id" ;;
    *'"method":"thread/name/set"'*|*'"method":"skills/extraRoots/set"'*) printf '{"id":%s,"result":{}}\n' "$id" ;;
    *'"method":"turn/start"'*'"text":"Slow'*)
      printf '{"id":%s,"result":{"turn":{"id":"u2","status":"inProgress"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"t1","turn":{"id":"u2"}}}\n' ;;
    *'"method":"turn/start"'*'"text":"Ask'*)
      printf '{"id":%s,"result":{"turn":{"id":"u3","status":"inProgress"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"t1","turn":{"id":"u3"}}}\n'
      printf '{"id":500,"method":"item/tool/requestUserInput","params":{"questions":[]}}\n'
      while IFS= read -r resp; do
        printf '%s\n' "$resp" >> "$(dirname "$0")/requests.txt"
        case "$resp" in
          *'"id":500'*) break ;;
        esac
      done
      printf '{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u3","status":"completed"}}}\n' ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"u1","status":"inProgress"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"t1","turn":{"id":"u1"}}}\n'
      printf '{"method":"item/started","params":{"item":{"type":"userMessage","id":"i0","content":[{"type":"text","text":"go"}]}}}\n'
      printf '{"method":"item/started","params":{"item":{"type":"commandExecution","id":"c1","command":"/bin/zsh -lc '"'"'echo hi'"'"'","commandActions":[{"type":"unknown","command":"echo hi"}],"status":"inProgress"}}}\n'
      printf '{"method":"item/commandExecution/outputDelta","params":{"itemId":"c1","delta":"hi\\n"}}\n'
      printf '{"method":"item/completed","params":{"item":{"type":"commandExecution","id":"c1","command":"echo hi","commandActions":[{"type":"unknown","command":"echo hi"}],"status":"completed","aggregatedOutput":"hi\\n","exitCode":0}}}\n'
      printf '{"method":"item/reasoning/summaryTextDelta","params":{"itemId":"r1","delta":"Plan","summaryIndex":0}}\n'
      printf '{"method":"item/reasoning/summaryTextDelta","params":{"itemId":"r1","delta":"Check","summaryIndex":1}}\n'
      printf '{"method":"item/agentMessage/delta","params":{"itemId":"m1","delta":"do"}}\n'
      printf '{"method":"item/completed","params":{"item":{"type":"agentMessage","id":"m1","text":"done"}}}\n'
      printf '{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"totalTokens":140},"total":{"inputTokens":120,"cachedInputTokens":90,"outputTokens":20},"modelContextWindow":258400}}}\n'
      printf '{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u1","status":"completed"}}}\n' ;;
    *'"method":"turn/interrupt"'*)
      printf '{"id":%s,"result":{}}\n' "$id"
      printf '{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u2","status":"interrupted"}}}\n' ;;
    *'"method":"turn/steer"'*'"text":"reject'*)
      printf '{"id":%s,"error":{"message":"unsupported"}}\n' "$id" ;;
    *'"method":"turn/steer"'*)
      printf '{"id":%s,"result":{"turnId":"u2"}}\n' "$id"
      printf '{"method":"item/started","params":{"item":{"type":"userMessage","id":"i2","content":[{"type":"text","text":"steer now"}]}}}\n'
      printf '{"method":"item/completed","params":{"item":{"type":"agentMessage","id":"m2","text":"steered"}}}\n'
      printf '{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"u2","status":"completed"}}}\n' ;;
    *'"method":"thread/turns/list"'*)
      printf '{"id":%s,"result":{"data":[{"id":"u1","status":"completed","startedAt":100,"completedAt":160,"items":[{"type":"userMessage","id":"i0","content":[{"type":"text","text":"go"}]},{"type":"fileChange","id":"f1","status":"completed","changes":[{"path":"a.go","diff":"+x"}]},{"type":"agentMessage","id":"m1","text":"done"}]},{"id":"u2","status":"interrupted","startedAt":200,"items":[{"type":"userMessage","id":"i1","content":[{"type":"text","text":"Slow"}]}]}],"nextCursor":null}}\n' "$id" ;;
    *) [ -n "$id" ] && printf '{"id":%s,"error":{"message":"unsupported"}}\n' "$id" ;;
  esac
done
`

func fakeDriver(t *testing.T) *Driver {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte(fakeCodex), 0755); err != nil {
		t.Fatal(err)
	}
	return &Driver{Path: path, Env: os.Environ()}
}

func TestNoMemoryTurnsOffMemoriesForTheAppServer(t *testing.T) {
	d := &Driver{Path: "codex"}
	if args := d.command("").Args[1:]; !slices.Equal(args, []string{"app-server", "--stdio"}) {
		t.Fatalf("args: %q", args)
	}
	d.NoMemory = true
	if args := d.command("").Args[1:]; !slices.Equal(args, []string{"-c", "features.memories=false", "app-server", "--stdio"}) {
		t.Fatalf("args without memories: %q", args)
	}
}

func TestNoBuiltinSkillsTurnsOffBundledSkillsForTheAppServer(t *testing.T) {
	d := &Driver{Path: "codex"}
	if args := d.command("").Args[1:]; !slices.Equal(args, []string{"app-server", "--stdio"}) {
		t.Fatalf("default args: %q", args)
	}
	d.NoBuiltinSkills = true
	if args := d.command("").Args[1:]; !slices.Equal(args, []string{"-c", "skills.bundled.enabled=false", "app-server", "--stdio"}) {
		t.Fatalf("args without builtin skills: %q", args)
	}
	d.NoMemory = true
	if args := d.command("").Args[1:]; !slices.Equal(args, []string{"-c", "features.memories=false", "-c", "skills.bundled.enabled=false", "app-server", "--stdio"}) {
		t.Fatalf("args without memories and builtin skills: %q", args)
	}

	// End-to-end launch preserves host extraRoots while disabling bundled skills.
	fd := fakeDriver(t)
	fd.NoBuiltinSkills = true
	s, _, err := fd.Start(agent.StartOptions{Dir: t.TempDir(), Skills: []string{"/skills/review"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	rawArgs, _ := os.ReadFile(filepath.Join(filepath.Dir(fd.Path), "args.txt"))
	if strings.TrimSpace(string(rawArgs)) != "-c skills.bundled.enabled=false app-server --stdio" {
		t.Fatalf("launched args: %q", rawArgs)
	}
	requests, _ := os.ReadFile(filepath.Join(filepath.Dir(fd.Path), "requests.txt"))
	if !strings.Contains(string(requests), `"extraRoots":["/skills/review"]`) {
		t.Fatalf("requests missing extraRoots: %s", requests)
	}
}

func TestEnvReachesTheAppServerAndItsCommands(t *testing.T) {
	d := fakeDriver(t)
	env := map[string]string{"AGIO_TEST_TASK": "t1", "PATH": "/opt/test/bin:$PATH"}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Env: env}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	dir := filepath.Dir(d.Path)
	if data, _ := os.ReadFile(filepath.Join(dir, "env.txt")); string(data) != "t1 /opt/test/bin:"+os.Getenv("PATH")+"\n" {
		t.Fatalf("env: %q", data)
	}
	requests, _ := os.ReadFile(filepath.Join(dir, "requests.txt"))
	if !strings.Contains(string(requests), `"config":{"features.default_mode_request_user_input":false,"shell_environment_policy.set.AGIO_TEST_TASK":"t1"}`) {
		t.Fatalf("thread/start without the shell environment: %s", requests)
	}
}

func TestCatalogReadsModelsAndTiers(t *testing.T) {
	catalog, err := fakeDriver(t).Catalog(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || catalog.Model != "gpt-6-luna" || catalog.Effort != "medium" {
		t.Fatalf("catalog: %+v", catalog)
	}
	m := catalog.Models[0]
	if m.Name != "GPT-6-Luna" || m.Key() != "codex:gpt-6-luna" || !m.Images || len(m.Efforts) != 2 || m.HasEffort("none") {
		t.Fatalf("model: %+v", m)
	}
	if len(m.Tiers) != 1 || m.Tiers[0].ID != "priority" || !m.HasTier("") || m.HasTier("flex") {
		t.Fatalf("tiers: %+v", m.Tiers)
	}
}

type recorder struct {
	mu     sync.Mutex
	events []agent.Event
}

func (r *recorder) add(e agent.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) wait(t *testing.T, settled int) []agent.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := 0
		for _, e := range r.events {
			if e.Type == agent.Settled {
				n++
			}
		}
		events := append([]agent.Event(nil), r.events...)
		r.mu.Unlock()
		if n >= settled {
			return events
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the run to settle")
	return nil
}

func TestSessionStreamsInterruptsAndReadsHistory(t *testing.T) {
	d := fakeDriver(t)
	var r recorder
	s, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Title: "Task", SystemPrompt: "Be brief", Skills: []string{"/skills/review"},
		MCPServers: []agent.MCPServer{{Name: "docs", Command: "docs-mcp", Args: []string{"--stdio"}}},
		Settings:   agent.Settings{Model: "gpt-6-luna", Tier: "priority"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	rawArgs, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Path), "args.txt"))
	if strings.TrimSpace(string(rawArgs)) != "app-server --stdio" {
		t.Fatalf("default args: %q", rawArgs)
	}
	requests, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Path), "requests.txt"))
	roots, start := strings.Index(string(requests), `"extraRoots":["/skills/review"]`), strings.Index(string(requests), `"method":"thread/start"`)
	if !strings.Contains(string(requests), `"developerInstructions":"Be brief"`) || roots < 0 || roots > start ||
		!strings.Contains(string(requests), `"config":{"features.default_mode_request_user_input":false,"mcp_servers.docs":{"args":["--stdio"],"command":"docs-mcp"}}`) {
		t.Fatalf("requests: %s", requests)
	}
	if info.Cursor != "t1" || info.Settings.Model != "gpt-6-luna" || info.Settings.Effort != "low" {
		t.Fatalf("info: %+v", info)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	events := r.wait(t, 1)
	find := func(typ agent.EventType, segment string) agent.Event {
		for _, e := range events {
			if e.Type == typ && e.Segment == segment {
				return e
			}
		}
		t.Fatalf("missing event %d %q in %+v", typ, segment, events)
		return agent.Event{}
	}
	if e := find(agent.ToolStart, "c1"); e.Tool != "bash" || e.Preview != "echo hi" {
		t.Fatalf("command: %+v", e)
	}
	if e := find(agent.ToolEnd, "c1"); e.Text != "hi\n" || e.Failed {
		t.Fatalf("command result: %+v", e)
	}
	if e := find(agent.TextDone, "m1"); e.Text != "done" {
		t.Fatalf("answer: %+v", e)
	}
	var thinking string
	for _, e := range events {
		if e.Type == agent.ThinkingDelta {
			thinking += e.Text
		}
	}
	if thinking != "Plan\n\nCheck" {
		t.Fatalf("reasoning parts: %q", thinking)
	}
	// A new thread counts its first call's tokens.
	if e := find(agent.Usage, ""); e.Tokens != 140 || e.Window != 258400 || e.Input != 120 || e.Cached != 90 || e.Output != 20 {
		t.Fatalf("usage: %+v", e)
	}
	if events[0].Type != agent.Started || events[len(events)-1].Type != agent.Settled {
		t.Fatalf("run bounds: %+v", events)
	}

	// Abort returns only after the interrupted turn has settled.
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Slow"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	last := r.events[len(r.events)-1]
	r.mu.Unlock()
	if last.Type != agent.Settled || !last.Aborted {
		t.Fatalf("abort did not wait for the settled run: %+v", last)
	}

	history, err := d.History("t1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []agent.EventType
	for _, e := range history {
		kinds = append(kinds, e.Type)
	}
	want := []agent.EventType{agent.UserMessage, agent.ToolStart, agent.ToolEnd, agent.TextDone, agent.UserMessage, agent.Cancelled}
	if len(kinds) != len(want) {
		t.Fatalf("history: %+v", history)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("history: %+v", history)
		}
	}
	if history[0].Text != "go" || history[0].Time != time.Unix(100, 0) || history[1].Tool != "edit" || history[1].Preview != "a.go" {
		t.Fatalf("history details: %+v", history)
	}
}

func TestRetriedErrorsShowUntilOutputResumes(t *testing.T) {
	var events []agent.Event
	s := &session{emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }), outputs: map[string]string{}}
	s.emitter.Open()
	for _, line := range []string{
		`{"method":"turn/started","params":{"turn":{"id":"u1"}}}`,
		`{"method":"item/started","params":{"item":{"type":"userMessage","id":"i0"}}}`,
		`{"method":"error","params":{"error":{"message":"Reconnecting... 2/5","additionalDetails":"Connection refused (os error 61)"},"willRetry":true}}`,
		`{"method":"item/agentMessage/delta","params":{"itemId":"m1","delta":"hi"}}`,
		`{"method":"item/agentMessage/delta","params":{"itemId":"m1","delta":"!"}}`,
	} {
		var m message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		s.handle(m)
	}
	var errs []string
	for _, e := range events {
		if e.Type == agent.Error {
			errs = append(errs, e.Text)
		}
	}
	if len(errs) != 2 || errs[0] != "Reconnecting... 2/5: Connection refused (os error 61)" || errs[1] != "" {
		t.Fatalf("errors: %q", errs)
	}
}

func TestSteerUsesTurnSteerAndFallsBack(t *testing.T) {
	d := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "gpt-6-luna"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)

	steerer, ok := s.(agent.Steerer)
	if !ok {
		t.Fatal("codex session does not implement agent.Steerer")
	}
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "idle"}); !errors.Is(err, agent.ErrSteerUnsupported) {
		t.Fatalf("idle Steer err = %v, want ErrSteerUnsupported", err)
	}

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Slow"}); err != nil {
		t.Fatal(err)
	}
	// Wait until turn/started sets the active turn ID.
	deadline := time.Now().Add(5 * time.Second)
	for {
		sess := s.(*session)
		sess.mu.Lock()
		turn := sess.turn
		sess.mu.Unlock()
		if turn == "u2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for active turn ID")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "reject"}); !errors.Is(err, agent.ErrSteerUnsupported) {
		t.Fatalf("rejected Steer err = %v, want ErrSteerUnsupported", err)
	}
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "steer now"}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	events := r.wait(t, 1)
	var sawUser, sawReply bool
	for _, e := range events {
		if e.Type == agent.UserMessage && e.Text == "steer now" {
			sawUser = true
		}
		if e.Type == agent.TextDone && e.Text == "steered" {
			sawReply = true
		}
	}
	if !sawUser || !sawReply {
		t.Fatalf("steered events missing: %+v", events)
	}
	requests, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Path), "requests.txt"))
	if !strings.Contains(string(requests), `"method":"turn/steer"`) || !strings.Contains(string(requests), `"expectedTurnId":"u2"`) {
		t.Fatalf("turn/steer request missing expected fields: %s", requests)
	}
}

func TestDisablesRequestUserInputInConfigAndRejectsServerRequests(t *testing.T) {
	cfg := threadConfig(agent.StartOptions{})
	if got, ok := cfg["features.default_mode_request_user_input"]; !ok || got != false {
		t.Fatalf("threadConfig = %#v, want features.default_mode_request_user_input=false", cfg)
	}

	d := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Ask"}); err != nil {
		t.Fatal(err)
	}
	r.wait(t, 1)
	requests, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Path), "requests.txt"))
	if !strings.Contains(string(requests), `"features.default_mode_request_user_input":false`) {
		t.Fatalf("thread/start missing default_mode_request_user_input=false: %s", requests)
	}
	if !strings.Contains(string(requests), `"id":500`) || !strings.Contains(string(requests), `"code":-32601`) {
		t.Fatalf("requestUserInput was not rejected with -32601: %s", requests)
	}
}

func TestTokenUsageReportsGeneratingFromResponseStart(t *testing.T) {
	var events []agent.Event
	s := &session{
		emitter:       agent.NewEmitter(func(e agent.Event) { events = append(events, e) }),
		outputs:       map[string]string{},
		countedTokens: false, // resumed thread: first usage report is baseline only
	}
	s.emitter.Open()
	send := func(raw string) {
		t.Helper()
		var m message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		s.handle(m)
	}

	send(`{"method":"turn/started","params":{"turn":{"id":"u1"}}}`)
	send(`{"method":"item/started","params":{"item":{"type":"userMessage","id":"i0"}}}`)
	if !s.callStarted.IsZero() {
		t.Fatal("userMessage started callStarted")
	}

	// Resumed baseline token report (out == 0) leaves callStarted untouched.
	send(`{"method":"item/started","params":{"item":{"type":"reasoning","id":"r1"}}}`)
	if s.callStarted.IsZero() {
		t.Fatal("reasoning item/started did not set callStarted")
	}
	s.callStarted = time.Now().Add(-4 * time.Second)
	started := s.callStarted
	send(`{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"totalTokens":500},"total":{"inputTokens":450,"outputTokens":50},"modelContextWindow":200000}}}`)
	if !s.callStarted.Equal(started) {
		t.Fatal("baseline token report consumed callStarted")
	}

	// Later summary delta keeps the earlier item/started timestamp; tokenUsage consumes it.
	send(`{"method":"item/reasoning/summaryTextDelta","params":{"itemId":"r1","delta":"Think","summaryIndex":0}}`)
	if !s.callStarted.Equal(started) {
		t.Fatal("summaryTextDelta overwrote earlier callStarted")
	}
	send(`{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"totalTokens":620},"total":{"inputTokens":450,"outputTokens":170},"modelContextWindow":200000}}}`)
	if !s.callStarted.IsZero() {
		t.Fatal("tokenUsage did not clear callStarted")
	}

	// A delta before item/started also starts callStarted, and turn/completed clears any unconsumed timestamp.
	send(`{"method":"item/agentMessage/delta","params":{"itemId":"m2","delta":"hi"}}`)
	if s.callStarted.IsZero() {
		t.Fatal("agentMessage delta did not set callStarted")
	}
	send(`{"method":"turn/completed","params":{"turn":{"id":"u1","status":"completed"}}}`)
	if !s.callStarted.IsZero() {
		t.Fatal("turn/completed did not clear callStarted")
	}

	var usages []agent.Event
	for _, e := range events {
		if e.Type == agent.Usage {
			usages = append(usages, e)
		}
	}
	if len(usages) != 2 || usages[0].Output != 0 || usages[0].Generating != 0 {
		t.Fatalf("baseline usage = %+v", usages)
	}
	if usages[1].Output != 120 || usages[1].Generating < 4*time.Second {
		t.Fatalf("timed usage = %+v, want Output=120 Generating>=4s", usages[1])
	}
}

func TestStripShellWrapperAndTurnEventsParity(t *testing.T) {
	cases := []struct {
		cmd     string
		want    string
		matched bool
	}{
		{`/bin/zsh -lc 'go test ./...'`, `go test ./...`, true},
		{`/usr/bin/bash -c 'echo hi'`, `echo hi`, true},
		{`/bin/sh -c 'a'\''b'`, `a'\''b`, true},
		{`/bin/zsh -lc 'line1` + "\n" + `line2'`, ``, false},
		{`/bin/fish -c 'ls'`, ``, false},
		{`plain command`, ``, false},
	}
	for _, tc := range cases {
		got, ok := stripShellWrapper(tc.cmd)
		if ok != tc.matched || got != tc.want {
			t.Errorf("stripShellWrapper(%q) = (%q, %v), want (%q, %v)", tc.cmd, got, ok, tc.want, tc.matched)
		}
	}

	mustRaw := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	tr := turn{
		ID:          "t1",
		Status:      "completed",
		StartedAt:   100,
		CompletedAt: 120,
		Items: []json.RawMessage{
			mustRaw(map[string]any{"type": "userMessage", "id": "u1", "content": []map[string]any{{"type": "text", "text": "hello"}, {"type": "text", "text": "world"}}}),
			mustRaw(map[string]any{"type": "fileChange", "id": "fc1", "changes": []map[string]any{{"path": "a.go", "diff": "+a"}, {"path": "b.go", "diff": "+b"}}}),
			mustRaw(map[string]any{"type": "fileChange", "id": "fc2", "changes": []map[string]any{{"path": "c.go", "diff": "+c"}}}),
			mustRaw(map[string]any{"type": "mcpToolCall", "id": "m1", "tool": "search", "arguments": map[string]any{"query": "needle", "limit": 10}, "contentItems": []map[string]any{{"type": "text", "text": "found"}}}),
			mustRaw(map[string]any{"type": "commandExecution", "id": "c1", "command": `/bin/zsh -lc 'echo '\''ok'\'''`, "aggregatedOutput": "ok\n", "exitCode": 0}),
		},
	}
	evs := turnEvents(tr)
	if len(evs) != 9 {
		t.Fatalf("len(evs) = %d, want 9: %+v", len(evs), evs)
	}
	if evs[0].Text != "hello\nworld" {
		t.Fatalf("userMessage = %+v", evs[0])
	}
	if evs[1].Preview != "a.go …" || evs[2].Text != "+a\n+b" {
		t.Fatalf("multi fileChange = %+v %+v", evs[1], evs[2])
	}
	if evs[3].Preview != "c.go" || evs[4].Text != "+c" {
		t.Fatalf("single fileChange = %+v %+v", evs[3], evs[4])
	}
	if evs[5].Tool != "search" || evs[5].Preview != "needle" || evs[6].Text != "found" {
		t.Fatalf("mcpToolCall = %+v %+v", evs[5], evs[6])
	}
	if evs[7].Tool != "bash" || evs[7].Preview != "echo 'ok'" || evs[8].Failed {
		t.Fatalf("commandExecution = %+v %+v", evs[7], evs[8])
	}
}
