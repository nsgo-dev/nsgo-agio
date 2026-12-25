package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// TestMain runs the test binary as a fake ACP agent when asked to.
func TestMain(m *testing.M) {
	if os.Getenv("AGIO_FAKE_ACP") != "" {
		fakeAgent()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// fakeAgent speaks enough ACP for the tests, logging the methods it
// receives to AGIO_FAKE_ACP. Model "a" offers reasoning levels, "b" one;
// with AGIO_FAKE_FAST, "a-fast" runs "a" in fast mode.
func fakeAgent() {
	logFile, _ := os.OpenFile(os.Getenv("AGIO_FAKE_ACP"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if os.Getenv("AGIO_FAKE_LOG_PROC") != "" {
		cwd, _ := os.Getwd()
		fmt.Fprintf(logFile, "proc %d %s\n", os.Getpid(), cwd)
		defer fmt.Fprintf(logFile, "exit %d\n", os.Getpid())
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(logFile, "args", strings.Join(os.Args[1:], " "))
	}
	if os.Getenv("AGIO_TEST_TASK") != "" {
		out, _ := exec.Command("sh", "-c", `echo "$AGIO_TEST_TASK $PATH"`).Output()
		fmt.Fprint(logFile, "env ", string(out))
	}
	out := json.NewEncoder(os.Stdout)
	send := func(v any) { out.Encode(v) }
	reply := func(id json.RawMessage, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	replyErr := func(id json.RawMessage, code int, message string) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
	}
	notify := func(u map[string]any) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s1", "update": u}})
	}
	values := map[string]string{"mode": "default", "model": "a", "thought": "enabled", "autopilot": "off"}
	options := func() []map[string]any {
		levels := []map[string]any{{"value": "disabled"}, {"value": "low"}, {"value": "high"}, {"value": "enabled"}}
		if values["model"] == "b" {
			levels = []map[string]any{{"value": "medium"}}
		}
		models := []map[string]any{{"value": "a", "name": "Model A"}, {"value": "b", "name": "Model B", "description": "Fast"}}
		if os.Getenv("AGIO_FAKE_FAST") != "" {
			models = append(models, map[string]any{"value": "a-fast", "name": "Model A Fast"})
		}
		return []map[string]any{
			{"id": "mode", "category": "mode", "type": "select", "currentValue": values["mode"],
				"options": []map[string]any{{"value": "default"}, {"value": "bypassPermissions"}}},
			{"id": "model", "category": "model", "type": "select", "currentValue": values["model"],
				"options": []map[string]any{{"group": "g", "name": "Group", "options": models}}},
			{"id": "thought", "category": "thought_level", "type": "select", "currentValue": values["thought"], "options": levels},
			{"id": "autopilot", "type": "select", "currentValue": values["autopilot"], "options": []map[string]any{{"value": "off"}, {"value": "on"}}},
		}
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var slow json.RawMessage
	authed := false
	for in.Scan() {
		var m fakeMessage
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		fmt.Fprintln(logFile, m.Method, string(m.Params))
		var p struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     string `json:"value"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "initialize":
			reply(m.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]any{"image": true}},
				"authMethods": []map[string]any{{"id": "login", "name": "Log in"}}})
		case "authenticate":
			if os.Getenv("AGIO_FAKE_FAIL_AUTH") != "" {
				replyErr(m.ID, codeAuthRequired, "expired token")
				continue
			}
			authed = true
			reply(m.ID, map[string]any{})
		case "session/new":
			reply(m.ID, map[string]any{"sessionId": "s1", "configOptions": options()})
		case "session/set_config_option":
			key := p.ConfigID
			if key == "thought" || values["model"] != p.Value && key == "model" {
				values["thought"] = "enabled"
			}
			values[key] = p.Value
			reply(m.ID, map[string]any{"configOptions": options()})
		case "session/load":
			if marker := os.Getenv("AGIO_FAKE_CRASH_ONCE"); marker != "" {
				if os.Remove(marker) == nil {
					os.Exit(1)
				}
			}
			if reqAuth := os.Getenv("AGIO_FAKE_REQUIRE_AUTH"); reqAuth != "" && !authed {
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "partial"}})
				if reqAuth == "rpc" {
					replyErr(m.ID, -32603, "session requires sign-in")
				} else {
					replyErr(m.ID, codeAuthRequired, "authentication required")
				}
				continue
			}
			switch p.SessionID {
			case "s2":
				notify(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "second"}})
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "reply two"}})
				reply(m.ID, map[string]any{"configOptions": options()})
			case "missing":
				replyErr(m.ID, -32602, "session not found")
			case "exit-after":
				notify(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "bye"}})
				reply(m.ID, map[string]any{"configOptions": options()})
				return
			default:
				notify(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "hi"}})
				notify(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": " there"}})
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "do"}})
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ne"}})
				notify(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t0", "title": "List", "kind": "execute",
					"rawInput": map[string]any{"command": "ls"}, "status": "completed", "content": []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": "a.go"}}}})
				reply(m.ID, map[string]any{"configOptions": options()})
			}
		case "session/prompt":
			if len(p.Prompt) > 0 && p.Prompt[0].Text == "Slow" {
				slow = m.ID
				continue
			}
			if len(p.Prompt) > 0 && p.Prompt[0].Text == "Elicit" {
				send(map[string]any{"jsonrpc": "2.0", "id": 101, "method": "elicitation/create", "params": map[string]any{"message": "Choose one"}})
				action := ""
				for in.Scan() {
					var r fakeMessage
					json.Unmarshal(in.Bytes(), &r)
					if string(r.ID) == "101" && r.Method == "" {
						var res struct {
							Action string `json:"action"`
						}
						json.Unmarshal(r.Result, &res)
						action = res.Action
						break
					}
				}
				notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "elicit:" + action}})
				reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			send(map[string]any{"jsonrpc": "2.0", "id": 100, "method": "session/request_permission", "params": map[string]any{"sessionId": "s1",
				"toolCall": map[string]any{"toolCallId": "t1"},
				"options":  []map[string]any{{"optionId": "no", "kind": "reject_once"}, {"optionId": "once", "kind": "allow_once"}, {"optionId": "always", "kind": "allow_always"}}}})
			chosen := ""
			for in.Scan() {
				var r fakeMessage
				json.Unmarshal(in.Bytes(), &r)
				if string(r.ID) == "100" && r.Method == "" {
					var res struct {
						Outcome struct {
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					json.Unmarshal(r.Result, &res)
					chosen = res.Outcome.OptionID
					break
				}
			}
			notify(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "Plan"}})
			notify(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Read a.go", "kind": "read",
				"locations": []map[string]any{{"path": "/w/a.go"}}, "status": "pending"})
			notify(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed",
				"content": []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": chosen}}}})
			notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Do"}})
			notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ne"}})
			notify(map[string]any{"sessionUpdate": "usage_update", "used": 120, "size": 200000})
			notify(map[string]any{"sessionUpdate": "session_info_update", "title": "Fix it"})
			reply(m.ID, map[string]any{"stopReason": "end_turn"})
		case "session/cancel":
			if slow != nil {
				reply(slow, map[string]any{"stopReason": "cancelled"})
				slow = nil
			}
		default:
			if m.ID != nil && m.Method != "" {
				send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "Method not found"}})
			}
		}
	}
}

func fakeDriver(t *testing.T) (*Driver, func() []string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "methods.log")
	d := &Driver{Spec: Spec{Tool: agent.CodeBuddy, Provider: "Fake", Modes: []string{"fullAccess", "bypassPermissions"}},
		Path: exe, Env: append(os.Environ(), "AGIO_FAKE_ACP="+log)}
	methods := func() []string {
		data, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return d, methods
}

func TestCatalogReadsEachModelsLevelsAndRestoresTheSelection(t *testing.T) {
	d, methods := fakeDriver(t)
	c, err := d.Catalog(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "a" || c.Effort != "high" || len(c.Models) != 2 {
		t.Fatalf("catalog: %+v", c)
	}
	a, b := c.Models[0], c.Models[1]
	if a.Key() != "codebuddy:a" || a.Name != "Model A" || !a.Default || !a.Images || !slices.Equal(a.Efforts, []string{"low", "high"}) {
		t.Fatalf("model a: %+v", a)
	}
	if b.Detail != "Fast" || b.Default || !slices.Equal(b.Efforts, []string{"medium"}) || b.DefaultEffort != "medium" {
		t.Fatalf("model b: %+v", b)
	}
	log := methods()
	if last := log[len(log)-1]; !strings.Contains(last, `"configId":"model","sessionId":"s1","value":"a"`) {
		t.Fatalf("selection not restored: %v", log)
	}
}

func TestFastSuffixFoldsFastModelsIntoATier(t *testing.T) {
	d, methods := fakeDriver(t)
	d.Env = append(d.Env, "AGIO_FAKE_FAST=1")
	d.FastSuffix = "-fast"
	c, err := d.Catalog(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Models) != 2 || !c.Models[0].HasTier("fast") || len(c.Models[0].Tiers) != 1 || len(c.Models[1].Tiers) != 0 {
		t.Fatalf("catalog: %+v", c)
	}
	if log := strings.Join(methods(), "\n"); strings.Contains(log, `"value":"a-fast"`) {
		t.Fatalf("probed the fast model: %s", log)
	}

	d, methods = fakeDriver(t)
	d.Env = append(d.Env, "AGIO_FAKE_FAST=1")
	d.FastSuffix = "-fast"
	s, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "a", Tier: "fast"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if info.Settings.Model != "a" || info.Settings.Tier != "fast" {
		t.Fatalf("settings: %+v", info.Settings)
	}
	if err := s.Configure(context.Background(), agent.Settings{Model: "a"}); err != nil {
		t.Fatal(err)
	}
	log := methods()
	if !strings.Contains(strings.Join(log, "\n"), `"configId":"model","sessionId":"s1","value":"a-fast"`) ||
		!strings.Contains(log[len(log)-1], `"configId":"model","sessionId":"s1","value":"a"`) {
		t.Fatalf("model switches: %v", log)
	}

	// Without the suffix, the fast model is a model of its own.
	d, _ = fakeDriver(t)
	d.Env = append(d.Env, "AGIO_FAKE_FAST=1")
	if c, err = d.Catalog(context.Background(), t.TempDir()); err != nil || len(c.Models) != 3 || len(c.Models[0].Tiers) != 0 {
		t.Fatalf("catalog: %+v, %v", c, err)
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
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := 0
		for _, e := range r.events {
			if e.Type == agent.Settled {
				n++
			}
		}
		events := slices.Clone(r.events)
		r.mu.Unlock()
		if n >= settled {
			return events
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the run to settle")
	return nil
}

func TestNoMemoryAddsTheSpecsEnvironment(t *testing.T) {
	d := &Driver{Spec: Spec{NoMemoryEnv: []string{"FAKE_DISABLE_MEMORY=1"}}, Path: "fake", Env: []string{"A=1"}}
	if env := d.command("").Env; !slices.Equal(env, []string{"A=1"}) {
		t.Fatalf("env: %q", env)
	}
	d.NoMemory = true
	if env := d.command("").Env; !slices.Contains(env, "A=1") || !slices.Contains(env, "FAKE_DISABLE_MEMORY=1") {
		t.Fatalf("env without memory: %q", env)
	}
}

func TestEnvReachesTheAgentsCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	d, methods := fakeDriver(t)
	env := map[string]string{"AGIO_TEST_TASK": "t1", "PATH": "/opt/test/bin:$PATH"}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Env: env}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := methods(); log[0] != "env t1 /opt/test/bin:"+os.Getenv("PATH") {
		t.Fatalf("env: %q", log)
	}
}

func TestSystemPromptGoesInMetaOrTheCLIsOption(t *testing.T) {
	d, methods := fakeDriver(t)
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief"}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, `"_meta":{"systemPrompt":{"append":"Be brief"}}`) {
		t.Fatalf("session/new without _meta: %s", log)
	}

	d, methods = fakeDriver(t)
	d.AppendSystemPrompt = "--append-system-prompt"
	s, _, err = d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief"}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := methods(); log[0] != "args --append-system-prompt Be brief" || strings.Contains(strings.Join(log, "\n"), "_meta") {
		t.Fatalf("launch: %q", log)
	}
}

func TestSpecMetaAuthenticationAndOptions(t *testing.T) {
	d, methods := fakeDriver(t)
	d.AuthMethod, d.SystemPromptMeta = "login", "own"
	d.SessionMeta = map[string]any{"own": map[string]any{"keep": true}}
	d.Options = map[string]string{"autopilot": "on", "missing": "x"}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief"}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	log := strings.Join(methods(), "\n")
	for _, want := range []string{
		`authenticate {"methodId":"login"}`,
		`"_meta":{"own":{"keep":true,"systemPrompt":{"append":"Be brief"}}}`,
		`"configId":"autopilot","sessionId":"s1","value":"on"`,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing %s in %s", want, log)
		}
	}
	if strings.Contains(log, "missing") {
		t.Fatalf("set an option the agent lacks: %s", log)
	}

	// A method the agent does not offer is not asked for.
	d, methods = fakeDriver(t)
	d.AuthMethod = "other"
	if _, err := d.Catalog(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if log := strings.Join(methods(), "\n"); strings.Contains(log, "authenticate") {
		t.Fatalf("authenticated: %s", log)
	}
}

func TestMCPServersGoInTheSession(t *testing.T) {
	d, methods := fakeDriver(t)
	servers := []agent.MCPServer{{Name: "docs", Command: "docs-mcp", Env: map[string]string{"B": "2", "A": "1"}}}
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), MCPServers: servers}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	want := `"mcpServers":[{"args":[],"command":"docs-mcp","env":[{"name":"A","value":"1"},{"name":"B","value":"2"}],"name":"docs"}]`
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, want) {
		t.Fatalf("session/new without servers: %s", log)
	}

	// The fake agent offers no HTTP transport.
	d, _ = fakeDriver(t)
	servers = []agent.MCPServer{{Name: "web", URL: "https://example.com/mcp"}}
	if _, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), MCPServers: servers}, func(agent.Event) {}, nil); !errors.Is(err, agent.ErrMCPHTTP) {
		t.Fatalf("err = %v", err)
	}

	// A Spec can pass them to an agent that reaches them undeclared.
	d, methods = fakeDriver(t)
	d.HTTPMCP = true
	servers = []agent.MCPServer{{Name: "web", URL: "https://example.com/mcp", Headers: map[string]string{"Authorization": "Bearer t"}}}
	s, _, err = d.Start(agent.StartOptions{Dir: t.TempDir(), MCPServers: servers}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	want = `"mcpServers":[{"headers":[{"name":"Authorization","value":"Bearer t"}],"name":"web","type":"http","url":"https://example.com/mcp"}]`
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, want) {
		t.Fatalf("session/new without HTTP servers: %s", log)
	}
}

func TestSkillsGoInATemporaryPlugin(t *testing.T) {
	d, methods := fakeDriver(t)
	d.PluginDir = "--plugin-dir"
	skill := t.TempDir()
	os.WriteFile(filepath.Join(skill, agent.SkillFile), nil, 0o644)
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Skills: []string{skill}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plugin, ok := strings.CutPrefix(methods()[0], "args --plugin-dir=")
	if _, err := os.Stat(filepath.Join(plugin, "skills", filepath.Base(skill), agent.SkillFile)); !ok || err != nil {
		t.Fatalf("launch %q: %v", methods()[0], err)
	}
	s.Close(time.Second)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(plugin); os.IsNotExist(err) {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("plugin left behind: %v", err)
		}
	}

	// Without the CLI's option the system prompt tells where the skill is.
	os.WriteFile(filepath.Join(skill, agent.SkillFile), []byte("---\nname: drawing\ndescription: Draw things.\n---\n"), 0o644)
	d, methods = fakeDriver(t)
	s, _, err = d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief", Skills: []string{skill}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	log := methods()
	if strings.HasPrefix(log[0], "args") {
		t.Fatalf("launch: %q", log)
	}
	entry, _ := json.Marshal("- drawing (" + filepath.Join(skill, agent.SkillFile) + "): Draw things.")
	if all := strings.Join(log, "\n"); !strings.Contains(all, `"append":"Be brief\n\nSkills you have:`) || !strings.Contains(all, strings.Trim(string(entry), `"`)) {
		t.Fatalf("session/new without the skill index: %s", all)
	}
}

func TestSessionStreamsApprovesAndCancels(t *testing.T) {
	d, methods := fakeDriver(t)
	var r recorder
	s, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "b", Effort: "medium"}}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if info.Cursor != "s1" || info.Settings != (agent.Settings{Model: "b", Effort: "medium"}) {
		t.Fatalf("info: %+v", info)
	}
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, `"value":"bypassPermissions"`) {
		t.Fatalf("full access not selected: %s", log)
	}
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go", Images: []agent.Image{{MimeType: "image/png", Data: "AA=="}}}); err != nil {
		t.Fatal(err)
	}
	events := r.wait(t, 1)
	var got []string
	for _, e := range events {
		got = append(got, fmt.Sprintf("%s %s %s %s %s %d/%d/%d", e.Type, e.Segment, e.Tool, e.Preview, e.Text, e.Tokens, e.Window, e.Output))
	}
	want := []string{
		"started     0/0/0",
		"thinking_delta thinking-1   Plan 0/0/0",
		"usage     0/0/1",
		"tool_start t1 read /w/a.go  0/0/0",
		"tool_end t1   once 0/0/0",
		"text_delta text-2   Do 0/0/0",
		"text_delta text-2   ne 0/0/0",
		"usage     120/200000/0",
		"title    Fix it 0/0/0",
		"usage     0/0/1",
		"settled     0/0/0",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events:\n%s", strings.Join(got, "\n"))
	}
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, `{"data":"AA==","mimeType":"image/png","type":"image"}`) {
		t.Fatalf("image not sent: %s", log)
	}

	if err := s.Configure(context.Background(), agent.Settings{Model: "a", Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	if log := methods(); !strings.Contains(log[len(log)-1], `"configId":"thought","sessionId":"s1","value":"low"`) {
		t.Fatalf("level not applied: %v", log)
	}

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Slow"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	events = r.wait(t, 2)
	if last := events[len(events)-1]; last.Type != agent.Settled || !last.Aborted {
		t.Fatalf("abort: %+v", last)
	}
}

func TestResumeDiscardsReplayAndHistoryJoinsIt(t *testing.T) {
	d, methods := fakeDriver(t)
	var r recorder
	s, info, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Cursor: "s1"}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if info.Cursor != "s1" || !strings.HasPrefix(methods()[1], "session/load") {
		t.Fatalf("resume: %+v %v", info, methods())
	}
	r.mu.Lock()
	replayed := len(r.events)
	r.mu.Unlock()
	if replayed != 0 {
		t.Fatalf("replay reported: %+v", r.events)
	}

	events, err := d.History("s1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := []agent.Event{
		{Type: agent.UserMessage, Text: "hi there"},
		{Type: agent.TextDone, Segment: "text-2", Text: "done"},
		{Type: agent.ToolStart, Segment: "t0", Tool: "bash", Preview: "ls"},
		{Type: agent.ToolEnd, Segment: "t0", Text: "a.go"},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("history: %+v", events)
	}
}

func TestPermissionWithoutAllowOptionIsCancelled(t *testing.T) {
	res, rpcErr := (&session{}).request("session/request_permission", json.RawMessage(`{"options":[{"optionId":"no","kind":"reject_once"}]}`))
	data, _ := json.Marshal(res)
	if rpcErr != nil || string(data) != `{"outcome":{"outcome":"cancelled"}}` {
		t.Fatalf("answer: %s %v", data, rpcErr)
	}
	if _, rpcErr := (&session{}).request("fs/read_text_file", nil); rpcErr != errMethodNotFound {
		t.Fatalf("fs request: %v", rpcErr)
	}
}

func TestInitializeAdvertisesFormElicitationAndDeclinesIt(t *testing.T) {
	d, methods := fakeDriver(t)
	var r recorder
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, r.add, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)

	log := strings.Join(methods(), "\n")
	if !strings.Contains(log, `"elicitation":{"form":{}}`) {
		t.Fatalf("initialize did not advertise form elicitation: %s", log)
	}

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "Elicit"}); err != nil {
		t.Fatal(err)
	}
	events := r.wait(t, 1)
	var text string
	for _, e := range events {
		if e.Type == agent.TextDelta {
			text += e.Text
		}
	}
	if text != "elicit:decline" {
		t.Fatalf("elicitation reply text = %q, want %q", text, "elicit:decline")
	}

	res, rpcErr := (&session{}).request("elicitation/create", json.RawMessage(`{"message":"Pick"}`))
	data, _ := json.Marshal(res)
	if rpcErr != nil || string(data) != `{"action":"decline"}` {
		t.Fatalf("elicitation/create: %s %v", data, rpcErr)
	}
}

func TestPermissionDeclinesInteractiveQuestionTools(t *testing.T) {
	allOpts := `[{"optionId":"allow1","kind":"allow_once"},{"optionId":"rejAlways","kind":"reject_always"},{"optionId":"rej","kind":"reject"},{"optionId":"rejOnce","kind":"reject_once"}]`
	questionCases := []struct {
		name     string
		toolCall string
	}{
		{"name ask_question", `{"name":"ask_question"}`},
		{"name AskUserQuestion", `{"name":"AskUserQuestion"}`},
		{"name ask_user_question", `{"name":"ask_user_question"}`},
		{"name question", `{"name":"question"}`},
		{"name request_user_input", `{"name":"request_user_input"}`},
		{"name ask_user", `{"name":"ask_user"}`},
		{"kind question", `{"kind":"question","title":"Prompt"}`},
		{"title Run ask_question", `{"title":"Run ask_question","kind":"other"}`},
		{"title Run AskUserQuestion", `{"title":"Run AskUserQuestion"}`},
		{"title Run question", `{"title":"Run question"}`},
		{"title ask_question with detail", `{"title":"Run ask_question: Pick a framework"}`},
		{"title question with colon", `{"title":"question: Which database?"}`},
		{"title Ask user question", `{"title":"Ask user question"}`},
	}
	for _, tc := range questionCases {
		t.Run(tc.name, func(t *testing.T) {
			params := json.RawMessage(`{"toolCall":` + tc.toolCall + `,"options":` + allOpts + `}`)
			res, rpcErr := (&session{}).request("session/request_permission", params)
			data, _ := json.Marshal(res)
			if rpcErr != nil || string(data) != `{"outcome":{"optionId":"rejOnce","outcome":"selected"}}` {
				t.Fatalf("got %s %v, want rejOnce", data, rpcErr)
			}
		})
	}

	// Preference order: reject_once -> reject -> reject_always -> cancelled.
	fallbacks := []struct {
		name    string
		options string
		want    string
	}{
		{"reject fallback", `[{"optionId":"a","kind":"allow_once"},{"optionId":"r2","kind":"reject_always"},{"optionId":"r1","kind":"reject"}]`, `{"outcome":{"optionId":"r1","outcome":"selected"}}`},
		{"reject_always fallback", `[{"optionId":"a","kind":"allow_once"},{"optionId":"r2","kind":"reject_always"}]`, `{"outcome":{"optionId":"r2","outcome":"selected"}}`},
		{"cancelled without reject", `[{"optionId":"a","kind":"allow_once"}]`, `{"outcome":{"outcome":"cancelled"}}`},
	}
	for _, tc := range fallbacks {
		t.Run(tc.name, func(t *testing.T) {
			params := json.RawMessage(`{"toolCall":{"title":"Run ask_question"},"options":` + tc.options + `}`)
			res, rpcErr := (&session{}).request("session/request_permission", params)
			data, _ := json.Marshal(res)
			if rpcErr != nil || string(data) != tc.want {
				t.Fatalf("got %s %v, want %s", data, rpcErr, tc.want)
			}
		})
	}

	// Normal tools remain auto-approved even if they mention "question" in arguments or filenames.
	normalCases := []string{
		`{"title":"Read a.go","kind":"read"}`,
		`{"title":"Read question.go","kind":"read"}`,
		`{"title":"Edit ask_question.go","kind":"edit"}`,
		`{"title":"Run echo question","kind":"execute"}`,
		`{"title":"Run go test ./question","kind":"execute"}`,
		`{"title":"Question about main.go","kind":"other"}`,
	}
	for _, toolCall := range normalCases {
		params := json.RawMessage(`{"toolCall":` + toolCall + `,"options":` + allOpts + `}`)
		res, rpcErr := (&session{}).request("session/request_permission", params)
		data, _ := json.Marshal(res)
		if rpcErr != nil || string(data) != `{"outcome":{"optionId":"allow1","outcome":"selected"}}` {
			t.Fatalf("normal tool %s got %s %v, want allow1", toolCall, data, rpcErr)
		}
	}
}

func TestSpecSystemPromptMergesOnStartWithoutAffectingCatalog(t *testing.T) {
	d, methods := fakeDriver(t)
	d.SystemPromptMeta = "antigravity"
	d.SystemPrompt = "Never call ask_question."

	if _, err := d.Catalog(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if log := strings.Join(methods(), "\n"); strings.Contains(log, "Never call ask_question.") || strings.Contains(log, "systemPrompt") {
		t.Fatalf("Catalog sent Spec.SystemPrompt: %s", log)
	}

	// Start without StartOptions.SystemPrompt still sends Spec.SystemPrompt.
	d, methods = fakeDriver(t)
	d.SystemPromptMeta = "antigravity"
	d.SystemPrompt = "Never call ask_question."
	s, _, err := d.Start(agent.StartOptions{Dir: t.TempDir()}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, `"_meta":{"antigravity":{"systemPrompt":{"append":"Never call ask_question."}}}`) {
		t.Fatalf("Start without caller prompt: %s", log)
	}

	// Start with StartOptions.SystemPrompt merges both.
	d, methods = fakeDriver(t)
	d.SystemPromptMeta = "antigravity"
	d.SystemPrompt = "Never call ask_question."
	s, _, err = d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief"}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := strings.Join(methods(), "\n"); !strings.Contains(log, `"_meta":{"antigravity":{"systemPrompt":{"append":"Be brief\n\nNever call ask_question."}}}`) {
		t.Fatalf("Start with merged prompts: %s", log)
	}

	// With AppendSystemPrompt CLI option, merged prompt goes on command line.
	d, methods = fakeDriver(t)
	d.AppendSystemPrompt = "--append-system-prompt"
	d.SystemPrompt = "Never call ask_question."
	s, _, err = d.Start(agent.StartOptions{Dir: t.TempDir(), SystemPrompt: "Be brief"}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close(time.Second)
	if log := methods(); !strings.Contains(log[0], "--append-system-prompt Be brief") || !strings.Contains(strings.Join(log, "\n"), "Never call ask_question.") {
		t.Fatalf("CLI prompt launch: %q", log)
	}
}

func TestToolCallUpdatesKeepTheCallsKind(t *testing.T) {
	var st stream
	title := "Edit main.go"
	st.events(update{SessionUpdate: "tool_call", ToolCallID: "t", Kind: "edit", Title: &title, RawInput: json.RawMessage(`{"file_path":"main.go"}`)}, false)
	renamed := "Edited main.go"
	got := st.events(update{SessionUpdate: "tool_call_update", ToolCallID: "t", Title: &renamed, Status: "failed"}, false)
	want := []agent.Event{{Type: agent.ToolEnd, Segment: "t", Failed: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("update: %+v", got)
	}
}

func TestToolOutputSkipsStreamedArgumentsAndReadsRawOutput(t *testing.T) {
	var st stream
	title := "Bash"
	got := st.events(update{SessionUpdate: "tool_call", ToolCallID: "t", Kind: "other", Title: &title, RawInput: json.RawMessage(`{}`)}, false)
	got = append(got, st.events(update{SessionUpdate: "tool_call", ToolCallID: "t", Kind: "execute", RawInput: json.RawMessage(`{"command":"ls","description":"List files"}`),
		Content: json.RawMessage(`[{"type":"content","content":{"type":"text","text":"List files"}}]`)}, false)...)
	got = append(got, st.events(update{SessionUpdate: "tool_call_update", ToolCallID: "t", Status: "completed", RawOutput: json.RawMessage(`{"type":"text","text":"a.txt"}`)}, false)...)
	want := []agent.Event{
		{Type: agent.ToolStart, Segment: "t", Tool: "Bash"},
		{Type: agent.Usage, Output: 10},
		{Type: agent.ToolStart, Segment: "t", Tool: "bash", Preview: "ls"},
		{Type: agent.ToolEnd, Segment: "t", Text: "a.txt"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events: %+v", got)
	}
}

func countPrefix(lines []string, prefix string) int {
	n := 0
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func TestHistorySkipsAuthenticateWhenLoadAllowsIt(t *testing.T) {
	d, methods := fakeDriver(t)
	d.AuthMethod = "login"
	dir := t.TempDir()
	events, err := d.History("s1", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[0].Text != "hi there" || events[1].Text != "done" {
		t.Fatalf("history: %+v", events)
	}
	log := methods()
	if countPrefix(log, "authenticate ") != 0 {
		t.Fatalf("History sent authenticate unnecessarily: %v", log)
	}
	if countPrefix(log, "initialize ") != 1 || countPrefix(log, "session/load ") != 1 {
		t.Fatalf("unexpected RPC sequence: %v", log)
	}
}

func TestHistoryFallsBackToAuthenticateWhenLoadRequiresIt(t *testing.T) {
	for _, mode := range []string{"code", "rpc"} {
		t.Run(mode, func(t *testing.T) {
			d, methods := fakeDriver(t)
			d.AuthMethod = "login"
			d.Env = append(d.Env, "AGIO_FAKE_REQUIRE_AUTH="+mode)
			events, err := d.History("s1", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			want := []agent.Event{
				{Type: agent.UserMessage, Text: "hi there"},
				{Type: agent.TextDone, Segment: "text-2", Text: "done"},
				{Type: agent.ToolStart, Segment: "t0", Tool: "bash", Preview: "ls"},
				{Type: agent.ToolEnd, Segment: "t0", Text: "a.go"},
			}
			if !slices.Equal(events, want) {
				t.Fatalf("history: %+v, want %+v", events, want)
			}
			log := methods()
			if countPrefix(log, "initialize ") != 1 ||
				countPrefix(log, "authenticate ") != 1 ||
				countPrefix(log, "session/load ") != 2 {
				t.Fatalf("unexpected fallback RPC sequence: %v", log)
			}
		})
	}

	// Failed fallback authenticate reports sign-in failure as dial does.
	d, _ := fakeDriver(t)
	d.AuthMethod = "login"
	d.Env = append(d.Env, "AGIO_FAKE_REQUIRE_AUTH=code", "AGIO_FAKE_FAIL_AUTH=1")
	_, err := d.History("s1", t.TempDir())
	if !errors.Is(err, errSignIn) || !strings.Contains(err.Error(), "sign in to CodeBuddy Code in a terminal first") {
		t.Fatalf("auth failure err = %v", err)
	}
}

func TestPoolHistoryReusesProcessRecoversAndClosesCleanly(t *testing.T) {
	d, methods := fakeDriver(t)
	d.AuthMethod = "login"
	d.PoolHistory = true
	crashMarker := filepath.Join(t.TempDir(), "crash-once")
	d.Env = append(d.Env, "AGIO_FAKE_LOG_PROC=1", "AGIO_FAKE_REQUIRE_AUTH=code", "AGIO_FAKE_CRASH_ONCE="+crashMarker)
	t.Cleanup(func() { d.Close() })

	dir1, dir2 := t.TempDir(), t.TempDir()
	ev1, err := d.History("s1", dir1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev1) != 4 || ev1[0].Text != "hi there" {
		t.Fatalf("ev1: %+v", ev1)
	}

	ev2, err := d.History("s2", dir2)
	if err != nil {
		t.Fatal(err)
	}
	want2 := []agent.Event{
		{Type: agent.UserMessage, Text: "second"},
		{Type: agent.TextDone, Segment: "text-2", Text: "reply two"},
	}
	if !slices.Equal(ev2, want2) {
		t.Fatalf("ev2: %+v", ev2)
	}

	// A session/load error after authenticate already succeeded does not
	// re-authenticate or tear down the warm process.
	if _, err := d.History("missing", dir2); err == nil {
		t.Fatal("expected error for missing session")
	}
	ev2Again, err := d.History("s2", dir2)
	if err != nil || !slices.Equal(ev2Again, want2) {
		t.Fatalf("after missing session: %+v, err=%v", ev2Again, err)
	}

	log := methods()
	if countPrefix(log, "proc ") != 1 || countPrefix(log, "initialize ") != 1 || countPrefix(log, "authenticate ") != 1 {
		t.Fatalf("expected 1 pooled process and 1 authenticate across calls: %v", log)
	}
	// Pooled background process must run in os.TempDir(), not dir1 or dir2,
	// while session/load receives the caller's cwd.
	var procLine string
	for _, line := range log {
		if strings.HasPrefix(line, "proc ") {
			procLine = line
			break
		}
	}
	fields := strings.SplitN(procLine, " ", 3)
	wantWorkDir, _ := filepath.EvalSymlinks(os.TempDir())
	gotWorkDir, _ := filepath.EvalSymlinks(fields[2])
	if wantWorkDir != "" && gotWorkDir != "" && gotWorkDir != wantWorkDir {
		t.Fatalf("pooled process cwd = %q, want %q", gotWorkDir, wantWorkDir)
	}
	joined := strings.Join(log, "\n")
	dir1JSON, _ := json.Marshal(dir1)
	dir2JSON, _ := json.Marshal(dir2)
	if !strings.Contains(joined, `"cwd":`+string(dir1JSON)) || !strings.Contains(joined, `"cwd":`+string(dir2JSON)) {
		t.Fatalf("session/load missing caller cwd: %s", joined)
	}

	// Recovery 1: pooled process exits cleanly between calls.
	if _, err := d.History("exit-after", dir1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for countPrefix(methods(), "exit ") < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ev, err := d.History("s2", dir2); err != nil || !slices.Equal(ev, want2) {
		t.Fatalf("recovery after process exit: %+v, err=%v", ev, err)
	}
	if countPrefix(methods(), "proc ") != 2 {
		t.Fatalf("expected second process after exit: %v", methods())
	}

	// Recovery 2: warm process crashes mid-request during session/load.
	if err := os.WriteFile(crashMarker, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ev, err := d.History("s2", dir2); err != nil || !slices.Equal(ev, want2) {
		t.Fatalf("recovery after mid-load crash: %+v, err=%v", ev, err)
	}
	if countPrefix(methods(), "proc ") != 3 {
		t.Fatalf("expected third process after mid-load crash: %v", methods())
	}

	// Close terminates the active warm process cleanly.
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for countPrefix(methods(), "exit ") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// Note: the crashed process called os.Exit(1) bypassing defer, so clean exits = 2 ("exit-after" + Close).
	if got := countPrefix(methods(), "exit "); got < 2 {
		t.Fatalf("warm process did not exit on Close: exits=%d log=%v", got, methods())
	}
}

func TestPoolHistoryExpiresAfterIdleTimeout(t *testing.T) {
	d, methods := fakeDriver(t)
	d.PoolHistory = true
	d.historyIdle = 40 * time.Millisecond
	d.Env = append(d.Env, "AGIO_FAKE_LOG_PROC=1")
	t.Cleanup(func() { d.Close() })

	if _, err := d.History("s1", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for countPrefix(methods(), "exit ") < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if countPrefix(methods(), "exit ") != 1 {
		t.Fatalf("idle warm process did not expire: %v", methods())
	}
}

func TestPoolHistorySerializesConcurrentLoads(t *testing.T) {
	d, methods := fakeDriver(t)
	d.AuthMethod = "login"
	d.PoolHistory = true
	d.Env = append(d.Env, "AGIO_FAKE_LOG_PROC=1")
	t.Cleanup(func() { d.Close() })

	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		cursor := "s1"
		wantPrompt := "hi there"
		if i%2 == 1 {
			cursor = "s2"
			wantPrompt = "second"
		}
		wg.Go(func() {
			ev, err := d.History(cursor, dir)
			if err != nil {
				errs <- err
				return
			}
			if len(ev) == 0 || ev[0].Text != wantPrompt {
				errs <- fmt.Errorf("cursor %s got %+v", cursor, ev)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if countPrefix(methods(), "proc ") != 1 {
		t.Fatalf("expected 1 pooled process for concurrent loads: %v", methods())
	}
}

func TestLiveStreamSettlesStepUsageAcrossToolCallsPermissionsAndFinalReply(t *testing.T) {
	clock := time.Unix(100, 0)
	st := stream{now: func() time.Time { return clock }}
	turn := transcript.New("t1", "refactor", nil, clock)
	applyAll := func(evs []agent.Event) {
		for _, e := range evs {
			if e.Time.IsZero() {
				e.Time = clock
			}
			turn.Apply(e)
		}
	}

	// Step 1: 5s TTFT wait, then 2s streaming 400 ASCII bytes (100 tokens).
	clock = time.Unix(105, 0)
	applyAll(st.events(update{SessionUpdate: "agent_thought_chunk", Content: json.RawMessage(`{"type":"text","text":"` + strings.Repeat("a", 200) + `"}`)}, false))
	clock = time.Unix(107, 0)
	applyAll(st.events(update{SessionUpdate: "agent_message_chunk", Content: json.RawMessage(`{"type":"text","text":"` + strings.Repeat("b", 200) + `"}`)}, false))

	// Permission fires at t=107s right when model generation finishes; user/RPC takes 3s until tool_call arrives at t=110s.
	st.notePermission(clock)
	clock = time.Unix(110, 0)
	raw1 := json.RawMessage(`{"command":"` + strings.Repeat("x", 68) + `"}`) // 82 ASCII bytes -> 20 tokens
	title := "Bash"
	step1Events := st.events(update{SessionUpdate: "tool_call", ToolCallID: "tc1", Kind: "execute", Title: &title, RawInput: raw1}, false)
	if len(step1Events) == 0 || step1Events[0].Type != agent.Usage || step1Events[0].Output != 120 || step1Events[0].Generating != 2*time.Second {
		t.Fatalf("step 1 events = %+v, want Usage{Output:120, Generating:2s}", step1Events)
	}
	applyAll(step1Events)
	if turn.Stream != (transcript.Stream{}) {
		t.Fatalf("turn.Stream not cleared at tool_call: %+v", turn.Stream)
	}

	// Parallel tool call in the same response + progressive and repeated RawInput updates never double-count or add Generating.
	raw2Short := json.RawMessage(`{"file_path":"` + strings.Repeat("p", 24) + `"}`) // 40 ASCII bytes -> 10 tokens
	raw2Full := json.RawMessage(`{"file_path":"` + strings.Repeat("p", 64) + `"}`)  // 80 ASCII bytes -> 20 tokens (+10 delta)
	ev2a := st.events(update{SessionUpdate: "tool_call", ToolCallID: "tc2", Kind: "read", RawInput: raw2Short}, false)
	ev2b := st.events(update{SessionUpdate: "tool_call_update", ToolCallID: "tc2", RawInput: raw2Full}, false)
	ev2c := st.events(update{SessionUpdate: "tool_call_update", ToolCallID: "tc2", RawInput: raw2Full, Status: "completed"}, false)
	if len(ev2a) == 0 || ev2a[0].Type != agent.Usage || ev2a[0].Output != 10 || ev2a[0].Generating != 0 {
		t.Fatalf("parallel tool initial usage = %+v", ev2a)
	}
	if len(ev2b) == 0 || ev2b[0].Type != agent.Usage || ev2b[0].Output != 10 || ev2b[0].Generating != 0 {
		t.Fatalf("parallel tool progressive usage = %+v", ev2b)
	}
	for _, e := range ev2c {
		if e.Type == agent.Usage {
			t.Fatalf("repeated RawInput double-counted usage: %+v", ev2c)
		}
	}
	applyAll(ev2a)
	applyAll(ev2b)
	applyAll(ev2c)

	// Tool tc1 finishes 30s later, then 6s TTFT wait, then final reply streams 240 ASCII bytes (60 tokens) in 1s.
	clock = time.Unix(140, 0)
	applyAll(st.events(update{SessionUpdate: "tool_call_update", ToolCallID: "tc1", Status: "completed"}, false))
	clock = time.Unix(146, 0)
	applyAll(st.events(update{SessionUpdate: "agent_message_chunk", Content: json.RawMessage(`{"type":"text","text":"` + strings.Repeat("z", 240) + `"}`)}, false))
	clock = time.Unix(147, 0)
	finalUsage := st.finishStep(clock)
	if finalUsage == nil || finalUsage.Output != 60 || finalUsage.Generating != time.Second {
		t.Fatalf("finalUsage = %+v, want Output=60 Generating=1s", finalUsage)
	}
	applyAll([]agent.Event{*finalUsage})
	turn.Finish(transcript.Completed, clock)

	// Total Output = 120 + 10 + 10 + 60 = 200; Paced = 120 + 60 = 180 over 3s (60 tok/s, excluding 30s tool run and 11s TTFT).
	if turn.Output != 200 || turn.Paced != 180 || turn.Generating != 3*time.Second {
		t.Fatalf("turn stats: Output=%d Paced=%d Generating=%v", turn.Output, turn.Paced, turn.Generating)
	}
}
