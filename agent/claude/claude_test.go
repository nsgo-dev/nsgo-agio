package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// fakeClaude answers initialization and streams one run per user message. A
// "Slow" message starts a run that only an interrupt settles. "Background"
// leaves a background task that resumes the conversation when it ends,
// "Linger" one that only stop_task ends, and "Resumed" is preceded by the
// turn Claude Code runs on resuming with unfinished background tasks. Arguments are appended to args.txt
// and stopped tasks to stopped.txt beside the script, whether auto memory
// is turned off to memory.txt, and what a command it runs sees of the
// session's environment to env.txt.
const fakeClaude = `#!/bin/sh
echo "$*" >> "$(dirname "$0")/args.txt"
echo "${CLAUDE_CODE_DISABLE_AUTO_MEMORY:-on}" >> "$(dirname "$0")/memory.txt"
sh -c 'echo "$AGIO_TEST_TASK $PATH"' >> "$(dirname "$0")/env.txt"
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"agio-catalog","response":{"models":[{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)","description":"Opus 5.5 · Best for everyday tasks","supportedEffortLevels":["low","medium","high"]},{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5","supportedEffortLevels":["none","low","medium","high"],"supportsFastMode":true},{"value":"haiku","resolvedModel":"claude-haiku-4-5","displayName":"Haiku 4.5"}]}}}' ;;
    *'"subtype":"interrupt"'*)
      printf '%s\n' '{"type":"result","subtype":"error_during_execution","is_error":true}' ;;
    *'"subtype":"stop_task"'*)
      echo "$line" >> "$(dirname "$0")/stopped.txt"
      printf '%s\n' '{"type":"system","subtype":"background_tasks_changed","tasks":[]}' ;;
    *'"text":"Background'*|*'"text":"Linger'*)
      printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"b1"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"bt1","task_type":"local_bash"}]}'
      printf '%s\n' '{"type":"assistant","message":{"id":"b1","content":[{"type":"text","text":"started"}]},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"started"}'
      case "$line" in *Background*)
        sleep 0.2
        printf '%s\n' '{"type":"system","subtype":"background_tasks_changed","tasks":[]}'
        printf '%s\n' '{"type":"system","subtype":"task_notification","task_id":"bt1","status":"completed"}'
        printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"b2"}},"parent_tool_use_id":null}'
        printf '%s\n' '{"type":"assistant","message":{"id":"b2","content":[{"type":"text","text":"checked"}]},"parent_tool_use_id":null}'
        printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"checked","origin":{"kind":"task-notification"}}' ;;
      esac ;;
    *'"text":"Resumed'*)
      uuid=$(printf '%s' "$line" | sed 's/.*"uuid":"\([^"]*\)".*/\1/')
      printf '%s\n' '{"type":"system","subtype":"task_notification","task_id":"bt0","status":"stopped","reason":"unfinished_at_resume"}'
      printf '%s\n' '{"type":"command_lifecycle","command_uuid":"'"$uuid"'","state":"queued"}'
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":0,"result":"","origin":{"kind":"task-notification"}}'
      sleep 0.2
      printf '%s\n' '{"type":"command_lifecycle","command_uuid":"'"$uuid"'","state":"started"}'
      printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"r1"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"assistant","message":{"id":"r1","content":[{"type":"text","text":"answered"}]},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"answered"}'
      printf '%s\n' '{"type":"command_lifecycle","command_uuid":"'"$uuid"'","state":"completed"}' ;;
    *'"text":"Slow'*)
      printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"m9"}},"parent_tool_use_id":null}' ;;
    *'"text":"Ask'*)
      printf '%s\n' '{"type":"control_request","request_id":"req-ask","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[]}}}'
      printf '%s\n' '{"type":"control_request","request_id":"req-bash","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}'
      while IFS= read -r resp; do
        case "$resp" in
          *'"control_response"'*)
            echo "$resp" >> "$(dirname "$0")/responses.txt"
            if grep -q '"req-ask"' "$(dirname "$0")/responses.txt" && grep -q '"req-bash"' "$(dirname "$0")/responses.txt"; then
              break
            fi ;;
        esac
      done
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done"}' ;;
    *'"type":"user"'*)
      printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Plan"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"Plan"}]},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"echo hi"}}],"usage":{"input_tokens":10,"cache_read_input_tokens":90,"output_tokens":20}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"assistant","message":{"id":"s1","content":[{"type":"text","text":"subagent"}]},"parent_tool_use_id":"tu1"}'
      printf '%s\n' '{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"hi","is_error":false}]},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"stream_event","event":{"type":"message_start","message":{"id":"m2"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"do"}},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"assistant","message":{"id":"m2","model":"claude-opus-5-5","content":[{"type":"text","text":"done"}]},"parent_tool_use_id":null}'
      printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","modelUsage":{"claude-opus-5-5":{"contextWindow":200000}}}' ;;
  esac
done
`

func fakeDriver(t *testing.T) (*Driver, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(fakeClaude), 0755); err != nil {
		t.Fatal(err)
	}
	return &Driver{Path: path, Env: append(os.Environ(), "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "config"))}, dir
}

func TestCatalogFoldsTheDefaultAlias(t *testing.T) {
	d, _ := fakeDriver(t)
	catalog, err := d.Catalog(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 2 || catalog.Model != "opus" || catalog.Effort != "high" {
		t.Fatalf("catalog: %+v", catalog)
	}
	opus, haiku := catalog.Models[0], catalog.Models[1]
	if opus.Name != "Claude Opus 5.5" || opus.Detail != "claude-opus-5-5" || !opus.Default || opus.Key() != "claude:opus" || opus.HasEffort("none") ||
		!opus.HasTier("fast") || len(opus.Tiers) != 1 {
		t.Fatalf("opus: %+v", opus)
	}
	if haiku.Name != "Claude Haiku 4.5" || len(haiku.Efforts) != 0 || haiku.DefaultEffort != "" || len(haiku.Tiers) != 0 {
		t.Fatalf("haiku: %+v", haiku)
	}
	// A default alias resolving to an unlisted model keeps its own entry,
	// named after the model its description names.
	c := parseCatalog(t, `[{"value":"default","resolvedModel":"x-1","displayName":"Default (recommended)","description":"X One · Fast"}]`)
	if len(c.Models) != 1 || c.Models[0].Name != "X One" || c.Model != "default" {
		t.Fatalf("unlisted default: %+v", c)
	}
	// Through a gateway, its other models keep their names.
	c = parseCatalog(t, `[{"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet 5.5"},{"value":"claude-everyapi-gpt-6.2-astra-f1281652","resolvedModel":"claude-everyapi-gpt-6.2-astra-f1281652","displayName":"gpt-6.2-astra"},{"value":"claude-everyapi-qwen2.5-7b-643816e6","displayName":"qwen2.5:7b"}]`)
	var names []string
	for _, m := range c.Models {
		names = append(names, m.Name)
	}
	if !slices.Equal(names, []string{"Claude Sonnet 5.5", "everyapi/gpt-6.2-astra", "everyapi/qwen2.5:7b"}) || c.Models[1].Provider != "everyapi" {
		t.Fatalf("gateway models: %q", names)
	}
}

func parseCatalog(t *testing.T, models string) agent.Catalog {
	t.Helper()
	var list []modelInfo
	if err := json.Unmarshal([]byte(models), &list); err != nil {
		t.Fatal(err)
	}
	return catalog(list)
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

func (r *recorder) settled(t *testing.T, n int) []agent.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		events := append([]agent.Event(nil), r.events...)
		r.mu.Unlock()
		count := 0
		for _, e := range events {
			if e.Type == agent.Settled {
				count++
			}
		}
		if count >= n {
			return events
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the run to settle")
	return nil
}

func TestSessionStreamsInterruptsAndRelaunchesForEffort(t *testing.T) {
	d, dir := fakeDriver(t)
	var r recorder
	skill := t.TempDir()
	s, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief", Skills: []string{skill},
		MCPServers: []agent.MCPServer{{Name: "web", URL: "https://example.com/mcp"}},
		Settings:   agent.Settings{Model: "opus", Effort: "high"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if len(info.Cursor) != 36 {
		t.Fatalf("session id: %q", info.Cursor)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	events := r.settled(t, 1)
	var text, thinking string
	var tool, result, usage agent.Event
	for _, e := range events {
		switch e.Type {
		case agent.TextDelta:
			text += e.Text
		case agent.ThinkingDelta:
			thinking += e.Text
		case agent.ToolStart:
			tool = e
		case agent.ToolEnd:
			result = e
		case agent.TextDone:
			if e.Text == "subagent" {
				t.Fatal("subagent text reached the conversation")
			}
		case agent.Usage:
			if e.Tokens > 0 {
				usage.Tokens = e.Tokens
			}
			if e.Window > 0 {
				usage.Window = e.Window
			}
		}
	}
	if events[0].Type != agent.Started || text != "do" || thinking != "Plan" {
		t.Fatalf("stream: %+v", events)
	}
	if tool.Segment != "tu1" || tool.Tool != "bash" || tool.Preview != "echo hi" || result.Text != "hi" || result.Failed {
		t.Fatalf("tool: %+v %+v", tool, result)
	}
	if usage.Tokens != 120 || usage.Window != 200000 {
		t.Fatalf("usage: %+v", usage)
	}

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Slow"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	last := r.events[len(r.events)-1]
	for _, e := range r.events {
		if e.Type == agent.Error {
			t.Fatalf("an interrupt reported an error: %+v", e)
		}
	}
	r.mu.Unlock()
	if last.Type != agent.Settled || !last.Aborted {
		t.Fatalf("abort did not wait for the result: %+v", last)
	}

	// A new reasoning level resumes the same session in a new process.
	s.Configure(context.Background(), agent.Settings{Model: "opus", Effort: "low"})
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 3)
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--session-id "+info.Cursor) ||
		!strings.Contains(lines[1], "--resume "+info.Cursor) || !strings.Contains(lines[1], "--effort low") ||
		!strings.Contains(lines[1], "--dangerously-skip-permissions") ||
		!strings.Contains(lines[0], "--disallowedTools AskUserQuestion") || !strings.Contains(lines[1], "--disallowedTools AskUserQuestion") ||
		!strings.Contains(lines[0], "--append-system-prompt Be brief") || !strings.Contains(lines[1], "--append-system-prompt Be brief") {
		t.Fatalf("launches: %q", lines)
	}
	mcp := `--mcp-config={"mcpServers":{"web":{"type":"http","url":"https://example.com/mcp"}}}`
	if !strings.Contains(lines[0], mcp) || !strings.Contains(lines[1], mcp) {
		t.Fatalf("launches without MCP servers: %q", lines)
	}
	// Both launches load the same plugin, which Close removes.
	plugin := s.(*session).plugin
	if target, _ := os.Readlink(filepath.Join(plugin, "skills", filepath.Base(skill))); target != skill ||
		!strings.Contains(lines[0], "--plugin-dir "+plugin) || !strings.Contains(lines[1], "--plugin-dir "+plugin) {
		t.Fatalf("plugin %s links %q, launches %q", plugin, target, lines)
	}
	s.Close(time.Second)
	if _, err := os.Stat(plugin); !os.IsNotExist(err) {
		t.Fatalf("plugin left behind: %v", err)
	}
}

func TestFastModeRelaunchesWithItsFlagSettings(t *testing.T) {
	d, dir := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "opus", Tier: "fast"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 1)
	s.Configure(context.Background(), agent.Settings{Model: "opus"})
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 2)
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	fast := `--settings {"fastMode":true}`
	if len(lines) != 2 || !strings.Contains(lines[0], fast) || strings.Contains(lines[1], "--settings") {
		t.Fatalf("launches: %q", lines)
	}
}

func TestNoBuiltinSkillsTurnsOffBuiltinAndSyncedSkills(t *testing.T) {
	parseSettings := func(args []string) (map[string]any, bool) {
		t.Helper()
		var raw string
		count := 0
		for i := 0; i < len(args); i++ {
			if args[i] == "--settings" && i+1 < len(args) {
				raw = args[i+1]
				count++
			}
		}
		if count == 0 {
			return nil, false
		}
		if count != 1 {
			t.Fatalf("expected at most 1 --settings flag, got %d in %q", count, args)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("invalid --settings JSON %q: %v", raw, err)
		}
		return cfg, true
	}

	// Default (NoBuiltinSkills: false) preserves existing args unchanged.
	s := &session{driver: &Driver{}, id: "sid", plugin: "/tmp/host-plugin"}
	if cfg, ok := parseSettings(s.args()); ok {
		t.Fatalf("default launch unexpectedly passed --settings: %#v", cfg)
	}
	s.settings.Tier = fastTier.ID
	if cfg, ok := parseSettings(s.args()); !ok || len(cfg) != 1 || cfg["fastMode"] != true {
		t.Fatalf("default fastMode settings: %#v (ok=%v)", cfg, ok)
	}

	// Opt-in (NoBuiltinSkills: true) disables bundled/synced/builtin-plugin skills
	// and merges cleanly with fastMode while keeping --plugin-dir.
	s.driver.NoBuiltinSkills = true
	s.settings.Tier = ""
	baseArgs := s.args()
	base, ok := parseSettings(baseArgs)
	if !ok || base["disableBundledSkills"] != true || base["syncClaudeAiSkills"] != false {
		t.Fatalf("base settings: %#v (ok=%v)", base, ok)
	}
	if _, hasFast := base["fastMode"]; hasFast {
		t.Fatalf("unexpected fastMode in base settings: %#v", base)
	}
	plugins, _ := base["enabledPlugins"].(map[string]any)
	if plugins["cc-plugin-plugin-authoring@builtin"] != false {
		t.Fatalf("enabledPlugins: %#v", plugins)
	}
	if idx := slices.Index(baseArgs, "--plugin-dir"); idx < 0 || baseArgs[idx+1] != "/tmp/host-plugin" {
		t.Fatalf("missing --plugin-dir in %q", baseArgs)
	}

	s.settings.Tier = fastTier.ID
	fast, ok := parseSettings(s.args())
	if !ok || fast["disableBundledSkills"] != true || fast["syncClaudeAiSkills"] != false || fast["fastMode"] != true {
		t.Fatalf("fast settings: %#v (ok=%v)", fast, ok)
	}
	fastPlugins, _ := fast["enabledPlugins"].(map[string]any)
	if fastPlugins["cc-plugin-plugin-authoring@builtin"] != false {
		t.Fatalf("fast enabledPlugins: %#v", fastPlugins)
	}

	// End-to-end launch + fastMode toggle relaunch with fake CLI.
	d, dir := fakeDriver(t)
	d.NoBuiltinSkills = true
	var r recorder
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "opus", Tier: "fast"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 1)
	sess.Configure(context.Background(), agent.Settings{Model: "opus"})
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 2)
	rawArgs, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	wantFast := `--settings {"disableBundledSkills":true,"enabledPlugins":{"cc-plugin-plugin-authoring@builtin":false},"fastMode":true,"syncClaudeAiSkills":false}`
	wantNormal := `--settings {"disableBundledSkills":true,"enabledPlugins":{"cc-plugin-plugin-authoring@builtin":false},"syncClaudeAiSkills":false}`
	if len(lines) != 2 || !strings.Contains(lines[0], wantFast) || !strings.Contains(lines[1], wantNormal) || strings.Contains(lines[1], `"fastMode"`) {
		t.Fatalf("launches with NoBuiltinSkills: %q", lines)
	}
}

func TestNoAttributionHidesAttribution(t *testing.T) {
	const (
		attribution = `"attribution":{"commit":"","pr":"","sessionUrl":false}`
		skills      = `"disableBundledSkills":true,"enabledPlugins":{"cc-plugin-plugin-authoring@builtin":false}`
	)
	for _, tt := range []struct {
		name   string
		driver Driver
		tier   string
		want   string
	}{
		{"default", Driver{}, "", ""},
		{"default fast", Driver{}, fastTier.ID, `{"fastMode":true}`},
		{"alone", Driver{NoAttribution: true}, "", `{` + attribution + `}`},
		{"fast", Driver{NoAttribution: true}, fastTier.ID, `{` + attribution + `,"fastMode":true}`},
		{"no built-in skills", Driver{NoAttribution: true, NoBuiltinSkills: true}, "", `{` + attribution + `,` + skills + `,"syncClaudeAiSkills":false}`},
		{"all", Driver{NoAttribution: true, NoBuiltinSkills: true}, fastTier.ID, `{` + attribution + `,` + skills + `,"fastMode":true,"syncClaudeAiSkills":false}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &session{driver: &tt.driver, id: "sid", settings: agent.Settings{Tier: tt.tier}}
			var got []string
			args := s.args()
			for i, arg := range args {
				if arg == "--settings" {
					got = append(got, args[i+1])
				}
			}
			var want []string
			if tt.want != "" {
				want = []string{tt.want}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("--settings = %q, want %q", got, want)
			}
		})
	}
}

func TestNoMemoryTurnsOffAutoMemory(t *testing.T) {
	d, dir := fakeDriver(t)
	d.NoMemory = true
	if _, err := d.Catalog(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if data, _ := os.ReadFile(filepath.Join(dir, "memory.txt")); string(data) != "1\n1\n" {
		t.Fatalf("CLAUDE_CODE_DISABLE_AUTO_MEMORY per launch: %q", data)
	}
}

func TestEnvReachesEveryLaunch(t *testing.T) {
	d, dir := fakeDriver(t)
	env := map[string]string{"AGIO_TEST_TASK": "t1", "PATH": "/opt/test/bin:$PATH"}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Env: env}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A new reasoning level relaunches the process for the next prompt.
	if err := s.Configure(context.Background(), agent.Settings{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	want := "t1 /opt/test/bin:" + os.Getenv("PATH") + "\n"
	if data, _ := os.ReadFile(filepath.Join(dir, "env.txt")); string(data) != want+want {
		t.Fatalf("env per launch: %q", data)
	}
}

func TestHistoryFollowsTheActiveBranch(t *testing.T) {
	d, dir := fakeDriver(t)
	project := filepath.Join(dir, "config", "projects", "-work-demo")
	os.MkdirAll(project, 0755)
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-10-09T10:00:00Z","message":{"role":"user","content":"Fix it"}}`,
		`{"type":"attachment","uuid":"a1","parentUuid":"u1"}`,
		`{"type":"assistant","uuid":"x1","parentUuid":"a1","timestamp":"2026-10-09T10:00:05Z","message":{"content":[{"type":"text","text":"abandoned"}]}}`,
		`{"type":"assistant","uuid":"b1","parentUuid":"a1","timestamp":"2026-10-09T10:00:06Z","message":{"content":[{"type":"tool_use","id":"tu","name":"Read","input":{"file_path":"a.go"}}],"usage":{"input_tokens":5,"output_tokens":5}}}`,
		`{"type":"user","uuid":"b2","parentUuid":"b1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu","content":[{"type":"text","text":"package a"}]}]}}`,
		`{"type":"assistant","uuid":"b3","parentUuid":"b2","isSidechain":true,"message":{"content":[{"type":"text","text":"side"}]}}`,
		`{"type":"assistant","uuid":"b4","parentUuid":"b2","timestamp":"2026-10-09T10:00:09Z","message":{"content":[{"type":"text","text":"Fixed"}]}}`,
		`{"type":"user","uuid":"n1","parentUuid":"b4","origin":{"kind":"task-notification"},"message":{"role":"user","content":"<task-notification></task-notification>"}}`,
		`{"type":"user","uuid":"b5","parentUuid":"n1","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`,
	}
	os.WriteFile(filepath.Join(project, "sid.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0644)
	events, err := d.History("sid", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, strings.TrimSpace(e.Tool+" "+e.Text))
	}
	want := []string{"Fix it", "read", "", "package a", "Fixed", ""}
	if strings.Join(got, "|") != strings.Join(want, "|") || events[5].Type != agent.Cancelled || events[2].Tokens != 10 {
		t.Fatalf("history: %q %+v", got, events)
	}
}

func TestRetriedRequestsShowUntilAResponseStarts(t *testing.T) {
	var events []agent.Event
	s := &session{emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }), stream: streamState{blocks: map[string]int{}}}
	s.emitter.Open()
	for _, line := range []string{
		`{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"error_status":null,"error":"unknown"}`,
		`{"type":"system","subtype":"api_retry","attempt":2,"max_retries":10,"error_status":529,"error":"server_error"}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}}}`,
	} {
		s.handle(nil, []byte(line))
	}
	var errs []string
	for _, e := range events {
		if e.Type == agent.Error {
			errs = append(errs, e.Text)
		}
	}
	want := []string{"API request failed (connection error), retrying 1/10", "API request failed (HTTP 529 server_error), retrying 2/10", ""}
	if strings.Join(errs, "|") != strings.Join(want, "|") {
		t.Fatalf("errors: %q", errs)
	}
}

func TestRunsLastUntilBackgroundTasksEnd(t *testing.T) {
	d, dir := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Background"}); err != nil {
		t.Fatal(err)
	}
	// The run that resumes after the task ends belongs to the same run, so
	// its reply is the final one.
	var texts []string
	for _, e := range r.settled(t, 1) {
		if e.Type == agent.TextDone {
			texts = append(texts, e.Text)
		}
	}
	if strings.Join(texts, "|") != "started|checked" {
		t.Fatalf("texts before settling: %q", texts)
	}

	// Aborting while only a background task runs stops it and settles
	// without waiting for a result that never comes.
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Linger"}); err != nil {
		t.Fatal(err)
	}
	session := s.(*session)
	for deadline := time.Now().Add(5 * time.Second); ; {
		session.mu.Lock()
		waiting := session.waiting
		session.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run did not wait for its background task")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	events := r.settled(t, 2)
	if last := events[len(events)-1]; last.Type != agent.Settled || !last.Aborted {
		t.Fatalf("abort: %+v", last)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		stopped, _ := os.ReadFile(filepath.Join(dir, "stopped.txt"))
		if strings.Contains(string(stopped), `"task_id":"bt1"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stopped: %q", stopped)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 3)
}

func TestResumeNotificationsDoNotSettleThePrompt(t *testing.T) {
	d, _ := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Cursor: "c1"}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	for i := range 2 {
		if err := s.Prompt(context.Background(), agent.Prompt{Text: "Resumed"}); err != nil {
			t.Fatal(err)
		}
		// Each prompt carries a new UUID, or Claude Code would skip it.
		var texts []string
		for _, e := range r.settled(t, i+1) {
			if e.Type == agent.TextDone {
				texts = append(texts, e.Text)
			}
		}
		if want := strings.Repeat("|answered", i+1)[1:]; strings.Join(texts, "|") != want {
			t.Fatalf("texts before settling %d: %q", i+1, texts)
		}
	}
}

func TestOnlyTheStartedPromptsTurnSettles(t *testing.T) {
	var events []agent.Event
	s := &session{emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }), stream: streamState{blocks: map[string]int{}},
		running: true, settled: make(chan struct{}), prompt: "p1"}
	s.emitter.Open()
	settled := func() int {
		n := 0
		for _, e := range events {
			if e.Type == agent.Settled {
				n++
			}
		}
		return n
	}
	// A notification turn may end before the prompt is even queued, and
	// another's lifecycle says nothing of the prompt.
	for _, line := range []string{
		`{"type":"result","subtype":"error_during_execution","is_error":true,"origin":{"kind":"task-notification"}}`,
		`{"type":"command_lifecycle","command_uuid":"other","state":"started"}`,
		`{"type":"command_lifecycle","command_uuid":"p1","state":"queued"}`,
		`{"type":"result","subtype":"success","is_error":false,"origin":{"kind":"task-notification"}}`,
	} {
		s.handle(nil, []byte(line))
	}
	if settled() != 0 || slices.ContainsFunc(events, func(e agent.Event) bool { return e.Type == agent.Error }) {
		t.Fatalf("a notification turn ended the run: %+v", events)
	}
	// Once the prompt's turn started, a notification resuming it ends the
	// run as before.
	s.handle(nil, []byte(`{"type":"command_lifecycle","command_uuid":"p1","state":"started"}`))
	s.handle(nil, []byte(`{"type":"result","subtype":"success","is_error":false,"origin":{"kind":"task-notification"}}`))
	if settled() != 1 {
		t.Fatalf("the prompt's turn did not settle: %+v", events)
	}
}

func TestRunTokensCountCachedInput(t *testing.T) {
	in, cached, out := runTokens([]byte(`{"input_tokens":12,"cache_read_input_tokens":1000,"cache_creation_input_tokens":200,"output_tokens":80}`))
	if in != 1212 || cached != 1000 || out != 80 {
		t.Fatalf("run read %d, %d of them cached, and wrote %d", in, cached, out)
	}
	if in, cached, out := runTokens(nil); in != 0 || cached != 0 || out != 0 {
		t.Fatal("a result without usage reported tokens")
	}
}

func TestCallsReportTheirTokensBeforeTheResultSettlesThem(t *testing.T) {
	var events []agent.Event
	s := &session{emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }), stream: streamState{blocks: map[string]int{}}, running: true, settled: make(chan struct{})}
	s.emitter.Open()
	for _, line := range []string{
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1","usage":{"input_tokens":10,"cache_read_input_tokens":990,"output_tokens":1}}}}`,
		`{"type":"stream_event","event":{"type":"message_delta","usage":{"output_tokens":40}}}`,
		`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m2","usage":{"input_tokens":1100}}}}`,
		`{"type":"stream_event","event":{"type":"message_delta","usage":{"output_tokens":20}}}`,
		`{"type":"result","subtype":"success","duration_api_ms":3000,"usage":{"input_tokens":1150,"cache_read_input_tokens":1000,"output_tokens":70}}`,
	} {
		s.handle(nil, []byte(line))
	}
	var in, cached, out []int64
	for _, e := range events {
		if e.Type == agent.Usage {
			in, cached, out = append(in, e.Input), append(cached, e.Cached), append(out, e.Output)
		}
	}
	// Each call shows as it goes; the result adds what the calls left out, such as a subagent's.
	if !slices.Equal(in, []int64{1000, 0, 1100, 0, 50}) || !slices.Equal(cached, []int64{990, 0, 0, 0, 10}) || !slices.Equal(out, []int64{0, 40, 0, 20, 10}) {
		t.Fatalf("usage in %v, cached %v, out %v", in, cached, out)
	}
}

func TestDisallowsAskUserQuestionInArgsAndControlResponses(t *testing.T) {
	s := &session{id: "sid"}
	args := s.args()
	idx := slices.Index(args, "--disallowedTools")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "AskUserQuestion" {
		t.Fatalf("args missing --disallowedTools AskUserQuestion: %q", args)
	}

	d, dir := fakeDriver(t)
	var r recorder
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "Ask"}); err != nil {
		t.Fatal(err)
	}
	r.settled(t, 1)
	raw, err := os.ReadFile(filepath.Join(dir, "responses.txt"))
	if err != nil {
		t.Fatal(err)
	}
	responses := string(raw)
	if !strings.Contains(responses, `"request_id":"req-ask"`) || !strings.Contains(responses, `"behavior":"deny"`) {
		t.Fatalf("AskUserQuestion was not denied: %s", responses)
	}
	if !strings.Contains(responses, `"request_id":"req-bash"`) || !strings.Contains(responses, `"behavior":"allow"`) {
		t.Fatalf("Bash was not allowed: %s", responses)
	}
}

func TestHistoryBoundsToolOutputsEarly(t *testing.T) {
	dir := t.TempDir()
	d := &Driver{Env: []string{"CLAUDE_CONFIG_DIR=" + dir}}
	project := filepath.Join(dir, "projects", "-work-demo")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("A", transcript.MaxToolOutput) + "TAIL_MARKER"
	hugeJSON, _ := json.Marshal(huge)
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-10-09T10:00:00Z","message":{"role":"user","content":"Check logs"}}`,
		`{"type":"user","uuid":"meta1","parentUuid":"u1","isMeta":true,"message":{"role":"user","content":"hidden meta"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"meta1","timestamp":"2026-10-09T10:00:02Z","message":{"content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"cat big.log"}}]}}`,
		`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-10-09T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":` + string(hugeJSON) + `}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"r1","timestamp":"2026-10-09T10:00:04Z","message":{"content":[{"type":"text","text":"Done"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(project, "big.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	events, err := d.History("big", "")
	if err != nil {
		t.Fatal(err)
	}
	wantOut := transcript.BoundOutput(huge)
	var toolEnd *agent.Event
	for i := range events {
		if events[i].Type == agent.ToolEnd {
			toolEnd = &events[i]
		}
	}
	if toolEnd == nil {
		t.Fatalf("missing ToolEnd in %+v", events)
	}
	if toolEnd.Text != wantOut || !strings.HasSuffix(toolEnd.Text, "TAIL_MARKER") {
		t.Fatalf("bounded tool output mismatch: len=%d want=%d", len(toolEnd.Text), len(wantOut))
	}
	turns := transcript.FromHistory(events)
	if len(turns) != 1 || turns[0].Prompt != "Check logs" || turns[0].Final().Text != "Done" {
		t.Fatalf("turns = %+v", turns)
	}
}

func TestMessageDeltaReportsGeneratingFromMessageStartAndStreamsInputJSON(t *testing.T) {
	var events []agent.Event
	s := &session{
		emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }),
		stream:  streamState{blocks: map[string]int{}},
		running: true,
		settled: make(chan struct{}),
	}
	s.emitter.Open()

	s.handle(nil, []byte(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1","usage":{"input_tokens":500}}}}`))
	if s.stream.callStarted.IsZero() {
		t.Fatal("message_start did not record callStarted")
	}
	// Backdate callStarted to simulate 5s of hidden thinking before summarized thinking/tool JSON.
	s.stream.callStarted = time.Now().Add(-5 * time.Second)
	s.handle(nil, []byte(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu1","name":"Edit"}}}`))
	s.handle(nil, []byte(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":\"main.go\"}"}}}`))
	s.handle(nil, []byte(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}}`))
	s.handle(nil, []byte(`{"type":"stream_event","event":{"type":"message_delta","usage":{"output_tokens":300}}}`))

	if !s.stream.callStarted.IsZero() {
		t.Fatal("message_delta did not consume callStarted")
	}
	var streamDeltas []string
	var outUsage agent.Event
	for _, e := range events {
		if e.Type == agent.StreamDelta {
			streamDeltas = append(streamDeltas, e.Text)
		}
		if e.Type == agent.Usage && e.Output > 0 {
			outUsage = e
		}
	}
	if !slices.Equal(streamDeltas, []string{`{"file_path":"main.go"}`}) {
		t.Fatalf("streamDeltas = %q", streamDeltas)
	}
	if outUsage.Output != 300 || outUsage.Generating < 5*time.Second {
		t.Fatalf("outUsage = %+v, want Output=300 Generating>=5s", outUsage)
	}
}

func TestCompactionSystemRecordsAndHistoryEmitCompactStepAndContextTokens(t *testing.T) {
	var events []agent.Event
	s := &session{
		emitter: agent.NewEmitter(func(e agent.Event) { events = append(events, e) }),
		stream:  streamState{blocks: map[string]int{}},
		running: true,
		settled: make(chan struct{}),
	}
	s.emitter.Open()

	for _, line := range []string{
		`{"type":"system","subtype":"status","status":"compacting"}`,
		`{"type":"system","subtype":"status","status":"compacting"}`,
		`{"type":"system","subtype":"compact_boundary","compactMetadata":{"preTokens":160000,"postTokens":22000}}`,
		`{"type":"system","subtype":"status","status":null}`,
		`{"type":"system","subtype":"compact_boundary","compact_metadata":{"pre_tokens":140000,"post_tokens":18000}}`,
	} {
		s.handle(nil, []byte(line))
	}

	want := []agent.Event{
		{Type: agent.ToolStart, Segment: "compact-1", Tool: "compact", Preview: "context"},
		{Type: agent.ToolEnd, Segment: "compact-1", Tool: "compact", Text: "160000 → 22000 tokens"},
		{Type: agent.Usage, Tokens: 22000},
		{Type: agent.ToolStart, Segment: "compact-2", Tool: "compact", Preview: "context"},
		{Type: agent.ToolEnd, Segment: "compact-2", Tool: "compact", Text: "140000 → 18000 tokens"},
		{Type: agent.Usage, Tokens: 18000},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("live compaction events:\ngot  %+v\nwant %+v", events, want)
	}

	// History also emits settled compact steps and postTokens usage across compact_boundary.
	dir := t.TempDir()
	d := &Driver{Env: []string{"CLAUDE_CONFIG_DIR=" + dir}}
	project := filepath.Join(dir, "projects", "-work-demo")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-10-09T10:00:00Z","message":{"role":"user","content":"Long task"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-09T10:00:02Z","message":{"content":[{"type":"text","text":"Working"}],"usage":{"input_tokens":150000,"output_tokens":500}}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"sc1","parentUuid":"a1","isSidechain":true,"compactMetadata":{"preTokens":50000,"postTokens":5000}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"cb1","parentUuid":null,"logicalParentUuid":"a1","timestamp":"2026-10-09T10:00:05Z","compactMetadata":{"preTokens":150500,"postTokens":21000}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"cb1","timestamp":"2026-10-09T10:00:08Z","message":{"content":[{"type":"text","text":"Finished"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(project, "compact.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	hist, err := d.History("compact", "")
	if err != nil {
		t.Fatal(err)
	}
	var compactStart, compactEnd, compactUsage *agent.Event
	for i := range hist {
		e := &hist[i]
		if e.Type == agent.ToolStart && e.Tool == "compact" {
			compactStart = e
		}
		if e.Type == agent.ToolEnd && e.Tool == "compact" {
			compactEnd = e
		}
		if e.Type == agent.Usage && e.Tokens == 21000 {
			compactUsage = e
		}
		if e.Segment == "compact-sc1" {
			t.Fatalf("sidechain compact_boundary leaked into history: %+v", e)
		}
	}
	if compactStart == nil || compactStart.Preview != "context" || compactEnd == nil || compactEnd.Text != "150500 → 21000 tokens" || compactUsage == nil {
		t.Fatalf("history compaction events missing: %+v", hist)
	}
	turns := transcript.FromHistory(hist)
	if len(turns) != 1 || turns[0].Prompt != "Long task" || turns[0].Final().Text != "Finished" {
		t.Fatalf("compacted history turns = %+v", turns)
	}
}

func TestHistoryEventsSinglePassParityAndNoStaleReuse(t *testing.T) {
	dir := t.TempDir()
	d := &Driver{Env: []string{"CLAUDE_CONFIG_DIR=" + dir}}
	project := filepath.Join(dir, "projects", "-work-parity")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-10-09T10:00:00.123456Z","message":{"role":"user","content":[{"type":"text","text":"Line 1"},{"type":"text","text":"Line 2"}]}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-09T19:00:02+09:00","message":{"content":[{"type":"thinking","thinking":"Reasoning"},{"type":"tool_use","id":"tu1","name":"Edit","input":{"file_path":"a.go","old_str":"old","new_str":"new"}}],"usage":{"input_tokens":10,"output_tokens":5,"iterations":[{"input_tokens":100,"cache_read_input_tokens":200,"output_tokens":30}]}}}`,
		`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-10-09T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","is_error":true,"content":[{"type":"text","text":"err1"},{"type":"text","text":"err2"}]}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"r1","timestamp":"2026-10-09T10:00:04Z","message":{"content":[{"type":"text","text":"Done"}]}}`,
		`{"type":"user","uuid":"r2","parentUuid":"a2","timestamp":"2026-10-09T10:00:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":"plain ok"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(project, "p.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	events, err := d.History("p", "")
	if err != nil {
		t.Fatal(err)
	}
	wantTS1 := time.Date(2026, 10, 9, 10, 0, 0, 123456000, time.UTC)
	if len(events) != 7 {
		t.Fatalf("len(events) = %d, want 7: %+v", len(events), events)
	}
	if events[0].Type != agent.UserMessage || events[0].Text != "Line 1\nLine 2" || !events[0].Time.Equal(wantTS1) {
		t.Fatalf("events[0] = %+v", events[0])
	}
	if events[1].Type != agent.ThinkingDone || events[1].Segment != "a1-0" || events[1].Text != "Reasoning" {
		t.Fatalf("events[1] = %+v", events[1])
	}
	if events[2].Type != agent.ToolStart || events[2].Segment != "tu1" || events[2].Tool != "edit" || events[2].Preview != "a.go" {
		t.Fatalf("events[2] = %+v", events[2])
	}
	if events[3].Type != agent.Usage || events[3].Tokens != 330 {
		t.Fatalf("events[3] = %+v, want Tokens=330 from last iteration", events[3])
	}
	if events[4].Type != agent.ToolEnd || events[4].Segment != "tu1" || !events[4].Failed || events[4].Text != "err1\nerr2" {
		t.Fatalf("events[4] = %+v", events[4])
	}
	if events[5].Type != agent.TextDone || events[5].Segment != "a2-0" || events[5].Text != "Done" {
		t.Fatalf("events[5] = %+v", events[5])
	}
	// Ensure is_error=true from r1 did not leak into r2 across reused block slice.
	if events[6].Type != agent.ToolEnd || events[6].Segment != "tu2" || events[6].Failed || events[6].Text != "plain ok" {
		t.Fatalf("events[6] = %+v (stale IsError leak?)", events[6])
	}
}
