package builtin

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/usage"
)

// runForCost has the agent answer in two model calls, each with usage, and returns what the events tell of the cost, live and from the journal.
func runForCost(t *testing.T, mc ModelConfig, usage map[string]any) (live, saved []agent.Event) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		msg := map[string]any{"role": "assistant", "content": "done"}
		reason := "stop"
		if calls == 1 {
			reason = "tool_calls"
			msg["tool_calls"] = []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "bash", "arguments": `{"command":"echo hi","description":"say hi"}`}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": reason}}, "usage": usage})
	}))
	defer srv.Close()
	mc.API, mc.BaseURL = APIChat, srv.URL+"/v1"
	drv := &Driver{SessionsDir: t.TempDir(), Models: func() []ModelConfig { return []ModelConfig{mc} }}
	settled := make(chan struct{}, 1)
	s, info, err := drv.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: mc.Model}}, func(ev agent.Event) {
		switch ev.Type {
		case agent.Usage:
			live = append(live, ev)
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
	<-settled
	events, err := readJournal(drv.SessionsDir + "/" + info.Cursor + "/journal.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == agent.Usage {
			saved = append(saved, ev)
		}
	}
	return live, saved
}

func TestUsageEventsTellTheCost(t *testing.T) {
	tokens := map[string]any{"prompt_tokens": 1_000_000, "completion_tokens": 100_000, "prompt_tokens_details": map[string]any{"cached_tokens": 500_000}}
	for _, tt := range []struct {
		name     string
		model    ModelConfig
		usage    map[string]any
		cost     float64 // of both calls
		unpriced bool
	}{
		{"a model of the catalog", ModelConfig{Model: "gpt-4.1"}, tokens, 2 * (0.5*2 + 0.5*0.5 + 0.1*8), false},
		{"a given price", ModelConfig{Model: "house-model", Pricing: &ModelPricing{Input: 1, CachedRead: 0.2, Output: 10}}, tokens, 2 * (0.5 + 0.1 + 1), false},
		{"a given price before the catalog's", ModelConfig{Model: "gpt-4.1", Pricing: &ModelPricing{Input: 1, CachedRead: 1, Output: 1}}, tokens, 2 * 1.1, false},
		{"a free model", ModelConfig{Model: "gpt-4.1", Pricing: &ModelPricing{}}, tokens, 0, false},
		{"a free model without usage", ModelConfig{Model: "house-model", Pricing: &ModelPricing{}}, nil, 0, false},
		{"an unknown model", ModelConfig{Model: "house-model"}, tokens, 0, true},
		{"the endpoint's own cost", ModelConfig{Model: "house-model"}, map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "cost": 0.25}, 0.5, false},
		{"an endpoint that tells nothing", ModelConfig{Model: "gpt-4.1"}, nil, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live, saved := runForCost(t, tt.model, tt.usage)
			for from, events := range map[string][]agent.Event{"live": live, "journal": saved} {
				cost, unpriced := 0.0, false
				for _, ev := range events {
					cost += ev.Cost
					unpriced = unpriced || ev.Unpriced
				}
				if math.Abs(cost-tt.cost) > 1e-9 || unpriced != tt.unpriced {
					t.Errorf("%s: cost %v, unpriced %v, want %v, %v", from, cost, unpriced, tt.cost, tt.unpriced)
				}
			}
		})
	}
}

// The cost of a call that no Usage event is about, such as a summary, goes with the next one, and only once.
func TestCostOfASummaryIsTold(t *testing.T) {
	var events []agent.Event
	s := &session{root: t.TempDir(), emit: agent.NewEmitter(func(ev agent.Event) { events = append(events, ev) })}
	s.emit.Open()
	s.accountAuxiliaryUsage(ModelConfig{Model: "gpt-4.1"}, chatUsage{PromptTokens: 1_000_000})
	s.emitUsage(10, 100)
	s.emitUsage(10, 100)
	if len(events) != 2 || events[0].Cost != 2 || events[1].Cost != 0 || events[0].Unpriced {
		t.Fatalf("events %+v", events)
	}
}

func TestBuiltinRecordsModelProviderAndDirForUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 400}},
		})
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	workDir := t.TempDir()
	mc := ModelConfig{ID: "everyapi/deepseek-chat", Provider: "EveryAPI", Model: "deepseek-chat", API: APIChat, BaseURL: srv.URL + "/v1"}
	drv := &Driver{SessionsDir: sessionsDir, Models: func() []ModelConfig { return []ModelConfig{mc} }}

	settled := make(chan struct{}, 1)
	s, _, err := drv.Start(agent.StartOptions{Dir: workDir, Settings: agent.Settings{Model: mc.ID}}, func(ev agent.Event) {
		if ev.Type == agent.Settled {
			settled <- struct{}{}
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(time.Second)

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "check usage metadata"}); err != nil {
		t.Fatal(err)
	}
	<-settled

	files, err := usage.Discover(usage.DiscoverOptions{BuiltinSessionsDir: sessionsDir, Tools: []agent.Tool{agent.Builtin}})
	if err != nil || len(files) != 1 {
		t.Fatalf("usage.Discover = (%+v, %v)", files, err)
	}
	parsed, err := usage.ParseSession(files[0])
	if err != nil {
		t.Fatalf("usage.ParseSession error: %v", err)
	}
	if parsed.Workspace != workDir || parsed.PrimaryModel != "deepseek-chat" || parsed.Gateway != "EveryAPI" {
		t.Fatalf("parsed metadata = (ws=%q model=%q gw=%q), want (%q, deepseek-chat, EveryAPI)", parsed.Workspace, parsed.PrimaryModel, parsed.Gateway, workDir)
	}
	if len(parsed.Calls) != 1 || parsed.Calls[0].Model != "deepseek-chat" || parsed.Calls[0].Gateway != "EveryAPI" {
		t.Fatalf("parsed calls = %+v", parsed.Calls)
	}
	if parsed.UncachedInput != 600 || parsed.CacheRead != 400 || parsed.Output != 100 || parsed.CostSource != usage.CostSourceReported || parsed.CostUSD <= 0 {
		t.Fatalf("parsed usage = %+v", parsed)
	}
}
