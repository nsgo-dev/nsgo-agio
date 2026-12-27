package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// runHostToolTurn has the model call tool name with arguments and then answer. It returns the body of each request and the tool events.
func runHostToolTurn(t *testing.T, drv *Driver, name, arguments string, stop <-chan struct{}) (requests []string, events []agent.Event) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests = append(requests, string(body))
		msg, reason := map[string]any{"role": "assistant", "content": "done"}, "stop"
		if len(requests) == 1 {
			reason = "tool_calls"
			msg["tool_calls"] = []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": reason}}})
	}))
	defer srv.Close()
	drv.SessionsDir = t.TempDir()
	drv.Models = func() []ModelConfig { return []ModelConfig{{Model: "m", API: APIChat, BaseURL: srv.URL + "/v1"}} }
	settled := make(chan struct{}, 1)
	s, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir()}, func(ev agent.Event) {
		switch ev.Type {
		case agent.ToolStart, agent.ToolEnd:
			events = append(events, ev)
		case agent.Settled:
			settled <- struct{}{}
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	if stop != nil {
		<-stop
		if err := s.Abort(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	<-settled
	return requests, events
}

func TestHostToolRuns(t *testing.T) {
	long := strings.Repeat("x", 5000)
	for name, tt := range map[string]struct {
		arguments string
		answer    string
		err       error
		reads     string
		ran       bool
	}{
		"a result":           {`{"city":"Kyoto"}`, "sunny", nil, "sunny", true},
		"no arguments":       {``, "sunny", nil, "sunny", true},
		"an error":           {`{"city":"Kyoto"}`, "", errors.New("no such city"), "weather: no such city", true},
		"arguments cut off":  {`{"city":`, "", nil, "weather: arguments must be a valid JSON object; nothing was run", false},
		"a very long result": {`{}`, long, nil, "xxx", true},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []HostToolCall
			drv := &Driver{ToolOutputMaxChar: 1000, Tools: []HostTool{{
				Name: "weather", Description: "Tells the weather.", Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
				Run: func(_ context.Context, call HostToolCall) (string, error) {
					calls = append(calls, call)
					return tt.answer, tt.err
				},
			}}}
			requests, events := runHostToolTurn(t, drv, "weather", tt.arguments, nil)
			if (len(calls) == 1) != tt.ran || tt.ran && (calls[0].ID != "c1" || !json.Valid(calls[0].Input)) {
				t.Fatalf("calls = %+v", calls)
			}
			if len(requests) != 2 || !strings.Contains(requests[0], "Tells the weather.") || !strings.Contains(requests[0], "Tools: bash, weather.") && !strings.Contains(requests[0], ", weather.") {
				t.Fatalf("%d requests, the first %s", len(requests), requests[0])
			}
			failed := tt.err != nil || !tt.ran
			if len(events) != 2 || events[1].Tool != "weather" || events[1].Segment != "c1" || events[1].Failed != failed || !strings.HasPrefix(events[1].Text, tt.reads) {
				t.Fatalf("events = %+v", events)
			}
			var sent struct {
				Messages []struct{ Role, Content string }
			}
			_ = json.Unmarshal([]byte(requests[1]), &sent)
			i := slices.IndexFunc(sent.Messages, func(m struct{ Role, Content string }) bool { return m.Role == "tool" })
			if i < 0 || sent.Messages[i].Content != events[1].Text || len(sent.Messages[i].Content) > 2000 {
				t.Errorf("the model reads %+v", sent.Messages)
			}
		})
	}
}

// A turn that is stopped while a tool of the application waits, such as for an answer of the user, ends at once.
func TestHostToolStopsWithTheTurn(t *testing.T) {
	waiting := make(chan struct{})
	drv := &Driver{Tools: []HostTool{{Name: "ask", Run: func(ctx context.Context, _ HostToolCall) (string, error) {
		close(waiting)
		<-ctx.Done()
		return "", ctx.Err()
	}}}}
	requests, events := runHostToolTurn(t, drv, "ask", `{}`, waiting)
	if len(requests) != 1 || !strings.Contains(requests[0], `"parameters":{"properties":{},"type":"object"}`) || len(events) != 2 || events[1].Text != "[cancelled]" || !events[1].Failed {
		t.Fatalf("%d requests, events %+v", len(requests), events)
	}
}

func TestHostToolNames(t *testing.T) {
	run := func(context.Context, HostToolCall) (string, error) { return "", nil }
	for name, tools := range map[string][]HostTool{
		"taken":       {{Name: "bash", Run: run}},
		"twice":       {{Name: "a", Run: run}, {Name: "a", Run: run}},
		"no name":     {{Run: run}},
		"a space":     {{Name: "a b", Run: run}},
		"without Run": {{Name: "a"}},
	} {
		dir := t.TempDir()
		drv := &Driver{SessionsDir: dir, Tools: tools, Models: func() []ModelConfig { return []ModelConfig{{Model: "m"}} }}
		if _, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir()}, nil, nil); err == nil {
			t.Errorf("%s: started", name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: left %d files", name, len(left))
		}
	}
}
