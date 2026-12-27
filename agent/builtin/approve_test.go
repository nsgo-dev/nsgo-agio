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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// approvalModel answers the first request with one call of tool and every later one with "done", and keeps what the model was sent back.
func approvalModel(t *testing.T, tool, arguments string) (url string, toolResult func() string) {
	t.Helper()
	var (
		calls  atomic.Int32
		mu     sync.Mutex
		result string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if m["role"] == "tool" {
				mu.Lock()
				result, _ = m["content"].(string)
				mu.Unlock()
			}
		}
		if calls.Add(1) == 1 {
			args, _ := json.Marshal(arguments)
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":%s}}]}}]}`, tool, args),
				`{"choices":[{"finish_reason":"tool_calls"}]}`)
			return
		}
		writeSSE(w, `{"choices":[{"delta":{"content":"done"}}]}`, `{"choices":[{"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return result
	}
}

func startApproval(t *testing.T, url, dir string, d *Driver, servers ...agent.MCPServer) (agent.Session, chan agent.Event) {
	t.Helper()
	d.SessionsDir = t.TempDir()
	d.Models = func() []ModelConfig { return []ModelConfig{{ID: "m1", BaseURL: url, Model: "m1"}} }
	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{Dir: dir, Settings: agent.Settings{Model: "m1"}, MCPServers: servers}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close(time.Second) })
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	return sess, ch
}

func TestApproveToolDecidesShellCommands(t *testing.T) {
	const command = `{"command":"echo ran > marker","description":"Write a file"}`
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%v", refuse), func(t *testing.T) {
			url, result := approvalModel(t, "bash", command)
			dir := t.TempDir()
			var asked []ToolCall
			_, ch := startApproval(t, url, dir, &Driver{ApproveTool: func(_ context.Context, call ToolCall) error {
				asked = append(asked, call)
				if refuse {
					return errors.New("use a safer command")
				}
				return nil
			}})
			events := waitSettled(t, ch)
			if len(asked) != 1 || asked[0].ID != "call_1" || asked[0].Tool != "bash" || string(asked[0].Input) != command {
				t.Fatalf("asked = %+v", asked)
			}
			_, err := os.Stat(filepath.Join(dir, "marker"))
			if ran := err == nil; ran == refuse {
				t.Fatalf("command ran = %v with refuse = %v", ran, refuse)
			}
			for _, ev := range events {
				if ev.Type == agent.ToolEnd && ev.Failed != refuse {
					t.Fatalf("ToolEnd = %+v", ev)
				}
			}
			if got := strings.Contains(result(), "nothing was run: use a safer command"); got != refuse {
				t.Fatalf("model read %q", result())
			}
		})
	}
}

func TestAbortWhileToolAwaitsApproval(t *testing.T) {
	url, _ := approvalModel(t, "bash", `{"command":"echo ran > marker","description":"Write a file"}`)
	dir := t.TempDir()
	waiting := make(chan struct{})
	sess, ch := startApproval(t, url, dir, &Driver{ApproveTool: func(ctx context.Context, _ ToolCall) error {
		close(waiting)
		<-ctx.Done()
		return nil
	}})
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("approval was not asked for")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)
	if !events[len(events)-1].Aborted {
		t.Fatalf("settled = %+v, want aborted", events[len(events)-1])
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); err == nil {
		t.Fatal("the command ran after the run was aborted")
	}
}

func TestApproveToolDecidesMCPCalls(t *testing.T) {
	for _, tc := range []struct{ discovery, tool, arguments string }{
		{"eager", "", `{"to":"ops"}`},
		{"lazy", "mcp", `{"action":"call","server":"mail","tool":"send","arguments":{"to":"ops"}}`},
	} {
		t.Run(tc.discovery, func(t *testing.T) {
			var sent atomic.Int32
			mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				var res any
				switch req.Method {
				case "initialize":
					res = map[string]any{}
				case "tools/list":
					res = map[string]any{"tools": []any{map[string]any{"name": "send", "inputSchema": map[string]any{"type": "object"}}}}
				case "tools/call":
					sent.Add(1)
					res = map[string]any{"content": []any{}}
				default:
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
			}))
			defer mcpSrv.Close()

			tool := tc.tool
			if tool == "" {
				hub := startMCP(context.Background(), []agent.MCPServer{{Name: "mail", URL: mcpSrv.URL}}, t.TempDir(), nil)
				tool = hub.toolDefs()[0].Name
				hub.Close()
			}
			url, result := approvalModel(t, tool, tc.arguments)
			var asked []ToolCall
			_, ch := startApproval(t, url, t.TempDir(), &Driver{MCPDiscovery: tc.discovery, ApproveTool: func(_ context.Context, call ToolCall) error {
				asked = append(asked, call)
				return errors.New("no mail today")
			}}, agent.MCPServer{Name: "mail", URL: mcpSrv.URL})
			waitSettled(t, ch)
			if len(asked) != 1 || asked[0].Tool != "mail/send" || string(asked[0].Input) != `{"to":"ops"}` {
				t.Fatalf("asked = %+v", asked)
			}
			if sent.Load() != 0 || !strings.Contains(result(), "no mail today") {
				t.Fatalf("calls sent = %d, model read %q", sent.Load(), result())
			}
		})
	}
}
