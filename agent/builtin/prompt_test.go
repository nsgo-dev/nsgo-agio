package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// harnessRules is the runtime description for a session in /s working in /w,
// written out in full so that any change to the prompt is deliberate.
func harnessRules() string {
	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "bash (PowerShell)"
	}
	transcript := filepath.Join("/s", "transcript.json")
	return "You run inside a minimal framework: one loop that sends this conversation to you, executes the tools you call, and appends their results. Nothing else is decided for you. How you approach the task, how you use your context, and so on are all yours to manage. We do not restrict how you complete the task; your goal is to complete it as efficiently and accurately as possible, giving it your best effort.\n\n" +
		"Working directory: /w\nTool: " + shell + ".\n\n" +
		"Your editable context is stored in " + transcript + ". The framework writes it after every turn. You can edit it to remove, shorten or reorganize anything; if the file changes, your version is what gets sent next. Good context management should reduce overhead and remove irrelevant information from the context so you can stay more focused and do better work. To view an image, add it as an image_url part to " + transcript + "; you will see it on the next turn.\n\n" +
		"After each turn the framework appends one line with the turn number, the current context size, tokens so far, and elapsed time. When the task is done, reply without calling a tool: that reply ends the task, so say what was produced and where."
}

func TestSystemPromptIdentity(t *testing.T) {
	skill := filepath.Join(t.TempDir(), "notes")
	if err := os.MkdirAll(skill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: notes\ndescription: Keep notes\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skills := []string{skill}
	index := agent.SkillIndex(skills)
	if index == "" {
		t.Fatal("the skill has no index")
	}
	hub := &mcpHub{instructions: []string{"Use the calendar."}}
	added := "\n\n" + index + "\n\nUse the calendar.\n\nBe brief.\n\n" + progressPromptInstruction

	for _, tc := range []struct{ name, identity, opening string }{
		{"default", "", "You are a coding agent. "},
		{"blank", " \n", "You are a coding agent. "},
		{"replaced", "You are Ada, a personal assistant.", "You are Ada, a personal assistant.\n\n"},
		{"paragraphs", "\nYou are Ada, 100% yours.\n\n- Be kind\n", "You are Ada, 100% yours.\n\n- Be kind\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := buildSystemPrompt(tc.identity, "/s", "/w", "", nil, nil, nil, nil, false, false), tc.opening+harnessRules(); got != want {
				t.Errorf("prompt = %q\nwant %q", got, want)
			}
			if got, want := buildSystemPrompt(tc.identity, "/s", "/w", "Be brief.", skills, nil, hub, nil, false, true), tc.opening+harnessRules()+added; got != want {
				t.Errorf("prompt with additions = %q\nwant %q", got, want)
			}
		})
	}
}

func TestResumedSessionUsesCurrentIdentity(t *testing.T) {
	systems := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		system, _ := req.Messages[0]["content"].(string)
		systems <- system
		writeSSE(w, `{"choices":[{"delta":{"content":"Hello."},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	workDir, sessionsDir := t.TempDir(), t.TempDir()
	// Each call is a new process of the application: a new driver over the same
	// saved sessions.
	run := func(identity, cursor string) (system, resumed string) {
		t.Helper()
		d := &Driver{
			Identity:    identity,
			SessionsDir: sessionsDir,
			Client:      srv.Client(),
			Models: func() []ModelConfig {
				return []ModelConfig{{Model: "m1", BaseURL: srv.URL}}
			},
		}
		ch := make(chan agent.Event, 64)
		sess, info, err := d.Start(agent.StartOptions{Dir: workDir, Cursor: cursor}, func(ev agent.Event) { ch <- ev }, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close(time.Second)
		if err := sess.Prompt(context.Background(), agent.Prompt{Text: "hi"}); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, ch)
		select {
		case system = <-systems:
		default:
			t.Fatal("the model was not called")
		}
		return system, info.Cursor
	}

	cursor := ""
	for _, tc := range []struct{ identity, opening string }{
		{"You are Ada.", "You are Ada.\n\nYou run inside"},
		{"You are Grace.", "You are Grace.\n\nYou run inside"},
		{"", "You are a coding agent. You run inside"},
	} {
		system, next := run(tc.identity, cursor)
		if !strings.HasPrefix(system, tc.opening) {
			t.Errorf("identity %q: system prompt = %q", tc.identity, system)
		}
		if cursor != "" && next != cursor {
			t.Fatalf("cursor = %q, want the resumed %q", next, cursor)
		}
		cursor = next
	}
}
