package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// recallSummary summarizes as a model would that keeps every fact it is shown:
// it names the call and repeats the facts found in the prompt, and only those.
func recallSummary(n int, prompt string, facts []string) string {
	out := fmt.Sprintf("SUMMARY-%d", n)
	for _, fact := range facts {
		if strings.Contains(prompt, fact) {
			out += "\n" + fact
		}
	}
	return out
}

// recallProvider keeps a protocol's transcript handling and answers summary
// requests with recallSummary.
type recallProvider struct {
	apiProvider
	facts   []string
	prompts []string
}

func (p *recallProvider) Complete(_ context.Context, req chatRequest) (*chatResponse, error) {
	prompt := contentText(req.Items[0]["content"])
	p.prompts = append(p.prompts, prompt)
	return &chatResponse{Text: recallSummary(len(p.prompts), prompt, p.facts)}, nil
}

func userItem(text string) map[string]any {
	return map[string]any{"role": "user", "content": text}
}

// toolSteps returns count Chat Completions tool calls with about 1000 tokens of output each.
func toolSteps(name string, count int) []map[string]any {
	var items []map[string]any
	for i := range count {
		id := fmt.Sprintf("%s_%d", name, i)
		items = append(items,
			map[string]any{"role": "assistant", "content": "reading " + id, "tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": "bash", "arguments": `{"command":"cat ` + id + `"}`},
			}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": strings.Repeat("line ", 800)},
		)
	}
	return items
}

func joinItems(groups ...[]map[string]any) []map[string]any {
	var items []map[string]any
	for _, group := range groups {
		items = append(items, group...)
	}
	return items
}

func TestCompactionCarriesPreviousSummary(t *testing.T) {
	const (
		oldFact = "FACT-OLD the port is 7001"
		request = "FACT-REQUEST answer questions A and B"
		window  = 8000 // keeps the latest 2000 tokens, about two tool steps
	)
	summary := userItem(compactionPrefix + "SUMMARY-0\n" + oldFact + compactionSuffix)

	tests := []struct {
		name string
		// rounds are the items added before each compaction.
		rounds [][]map[string]any
		facts  []string
		// calls is how many summaries each round asks for.
		calls []int
	}{
		{
			name:   "one user message compacted three times",
			rounds: [][]map[string]any{joinItems([]map[string]any{userItem(request)}, toolSteps("a", 6)), toolSteps("b", 6), toolSteps("c", 6)},
			facts:  []string{request},
			calls:  []int{1, 1, 1},
		},
		{
			name:   "summary followed by the user message being worked on",
			rounds: [][]map[string]any{joinItems([]map[string]any{summary, userItem(request)}, toolSteps("a", 6)), toolSteps("b", 6)},
			facts:  []string{oldFact, request},
			calls:  []int{1, 1},
		},
		{
			name:   "summary followed by an earlier turn and a split one",
			rounds: [][]map[string]any{joinItems([]map[string]any{summary}, toolSteps("a", 4), []map[string]any{userItem(request)}, toolSteps("b", 6)), toolSteps("c", 6)},
			facts:  []string{oldFact, request},
			calls:  []int{2, 1},
		},
		{
			name:   "summary followed by whole turns",
			rounds: [][]map[string]any{joinItems([]map[string]any{summary}, toolSteps("a", 6), []map[string]any{userItem(request + strings.Repeat(" detail", 800))}, toolSteps("b", 1))},
			facts:  []string{oldFact},
			calls:  []int{1},
		},
	}
	for _, api := range []API{APIChat, APIResponses, APIAnthropic} {
		for _, overflow := range []bool{false, true} {
			for _, tt := range tests {
				t.Run(fmt.Sprintf("%s/overflow=%v/%s", api, overflow, tt.name), func(t *testing.T) {
					root := t.TempDir()
					s := &session{root: root, driver: &Driver{}, meta: sessionMeta{API: api}}
					if err := os.MkdirAll(filepath.Join(root, ".state"), 0o755); err != nil {
						t.Fatal(err)
					}
					prov := &recallProvider{apiProvider: providerForAPI(api), facts: tt.facts}

					for round, added := range tt.rounds {
						// One at a time, since a conversion merges neighbors a native transcript keeps apart.
						for _, item := range added {
							native, err := convertItems([]map[string]any{item}, APIChat, api)
							if err != nil {
								t.Fatal(err)
							}
							s.items = append(s.items, native...)
						}
						if err := s.saveTranscript(false); err != nil {
							t.Fatal(err)
						}
						previous := ""
						if first := contentText(s.items[0]["content"]); strings.HasPrefix(first, compactionPrefix) {
							previous = strings.TrimSuffix(strings.TrimPrefix(first, compactionPrefix), compactionSuffix)
						}

						asked := len(prov.prompts)
						if !s.compact(context.Background(), prov, ModelConfig{ContextWindow: window}, "", "", overflow) {
							t.Fatalf("round %d: not compacted", round)
						}
						prompts := prov.prompts[asked:]
						if len(prompts) != tt.calls[round] {
							t.Fatalf("round %d: %d summary requests, want %d", round, len(prompts), tt.calls[round])
						}
						if previous != "" {
							if n := strings.Count(strings.Join(prompts, "\n"), previous); n != 1 {
								t.Fatalf("round %d: the previous summary reached the summary requests %d times, want once:\n%s", round, n, previous)
							}
						}
						for _, prompt := range prompts {
							if n := utf8.RuneCountInString(prompt); n > summaryInputCharBudget(window) {
								t.Fatalf("round %d: summary prompt has %d characters, budget %d", round, n, summaryInputCharBudget(window))
							}
						}
						first := contentText(s.items[0]["content"])
						for _, fact := range tt.facts {
							if !strings.Contains(first, fact) {
								t.Fatalf("round %d: the transcript's summary lost %q:\n%s", round, fact, first)
							}
						}
					}
				})
			}
		}
	}
}

// Converting a transcript to Anthropic joins the summary with the user message
// after it, which must not hide either from the next compaction.
func TestCompactionAfterProtocolSwitchKeepsSummary(t *testing.T) {
	const (
		oldFact = "FACT-OLD the port is 7001"
		request = "FACT-REQUEST answer questions A and B"
	)
	facts := []string{oldFact, request}
	chat := joinItems([]map[string]any{userItem(compactionPrefix + oldFact + compactionSuffix), userItem(request)}, toolSteps("a", 6))
	items, err := convertItems(chat, APIChat, APIAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	s := &session{root: t.TempDir(), driver: &Driver{}, meta: sessionMeta{API: APIAnthropic}, items: items}
	if err := s.saveTranscript(false); err != nil {
		t.Fatal(err)
	}
	prov := &recallProvider{apiProvider: providerForAPI(APIAnthropic), facts: facts}
	if !s.compact(context.Background(), prov, ModelConfig{ContextWindow: 8000}, "", "", false) {
		t.Fatal("not compacted")
	}
	first := contentText(s.items[0]["content"])
	for _, fact := range facts {
		if !strings.Contains(first, fact) {
			t.Errorf("the transcript's summary lost %q:\n%s", fact, first)
		}
	}
}

// One long user message that compacts proactively and on an overflow error, then
// a resumed session, must all keep what the user first asked for.
func TestRepeatedCompactionKeepsRequestInSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell command")
	}
	const (
		request  = "FACT-REQUEST answer questions A and B"
		followUp = "FACT-FOLLOW-UP now answer question C"
	)
	facts := []string{request, followUp}

	var (
		mu        sync.Mutex
		summaries []string
		requests  []string
		steps     int
		overflows int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()

		if strings.Contains(contentText(req.Messages[0]["content"]), "context summarization assistant") {
			prompt := contentText(req.Messages[1]["content"])
			summaries = append(summaries, prompt)
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, recallSummary(len(summaries), prompt, facts)),
				`{"choices":[{"finish_reason":"stop"}]}`,
			)
			return
		}
		var sent strings.Builder
		for _, msg := range req.Messages[1:] {
			sent.WriteString(contentText(msg["content"]) + "\n")
		}
		requests = append(requests, sent.String())

		steps++
		if steps == 18 {
			overflows++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`))
			return
		}
		tokens := sent.Len() / 4
		if steps == 20 || steps == 36 {
			writeSSE(w,
				`{"choices":[{"delta":{"content":"done"}}]}`,
				fmt.Sprintf(`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":5}}`, tokens),
			)
			return
		}
		args, _ := json.Marshal(`{"command":"printf 'line %.0s' $(seq 800)","description":"Read a file"}`)
		writeSSE(w,
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c%d","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, steps, args),
			fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":%d,"completion_tokens":10}}`, tokens),
		)
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", BaseURL: srv.URL, Model: "m1", ContextWindow: 8000}}
		},
	}
	dir := t.TempDir()
	run := func(cursor, text string) string {
		t.Helper()
		ch := make(chan agent.Event, 1024)
		sess, info, err := d.Start(agent.StartOptions{Dir: dir, Cursor: cursor, Settings: agent.Settings{Model: "m1"}}, func(ev agent.Event) { ch <- ev }, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close(time.Second)
		if err := sess.Prompt(context.Background(), agent.Prompt{Text: text}); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, ch)
		return info.Cursor
	}

	cursor := run("", request)
	mu.Lock()
	if len(summaries) < 3 || overflows != 1 {
		t.Fatalf("got %d compactions and %d overflows, want at least 3 and 1", len(summaries), overflows)
	}
	first := len(summaries)
	mu.Unlock()

	run(cursor, followUp)
	mu.Lock()
	defer mu.Unlock()
	if len(summaries) < first+2 {
		t.Fatalf("got %d compactions after resuming, want at least 2", len(summaries)-first)
	}
	for i, sent := range requests {
		if !strings.Contains(sent, request) {
			t.Errorf("model request %d of %d lost the user's request", i+1, len(requests))
		}
	}
	if last := requests[len(requests)-1]; !strings.Contains(last, followUp) {
		t.Error("the last model request lost the follow-up")
	}
}
