package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

var reUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func countAnthropicCacheBreakpoints(body map[string]any) (sysCount int, msgIndices []int) {
	if sysBlocks, ok := body["system"].([]any); ok {
		for _, bAny := range sysBlocks {
			if b, ok := bAny.(map[string]any); ok && b["cache_control"] != nil {
				sysCount++
			}
		}
	}
	if msgs, ok := body["messages"].([]any); ok {
		for i, mAny := range msgs {
			m, ok := mAny.(map[string]any)
			if !ok {
				continue
			}
			blocks, ok := m["content"].([]any)
			if !ok {
				continue
			}
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok && b["cache_control"] != nil {
					msgIndices = append(msgIndices, i)
				}
			}
		}
	}
	return sysCount, msgIndices
}

func TestResponsesPromptCacheKeySessionIDAnd400Degrade(t *testing.T) {
	var (
		mu          sync.Mutex
		reqBodies   []map[string]any
		reqSessionH []string
		calls       int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		calls++
		callNo := calls
		reqBodies = append(reqBodies, body)
		reqSessionH = append(reqSessionH, r.Header.Get("session_id"))
		mu.Unlock()

		// Reject prompt_cache_key on the first call to verify 400 degradation.
		if callNo == 1 && body["prompt_cache_key"] != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Unknown parameter: 'prompt_cache_key'","type":"invalid_request_error"}}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []map[string]any{
			{"type": "response.output_text.delta", "delta": fmt.Sprintf("reply-%d", callNo)},
			{"type": "response.completed", "response": map[string]any{
				"output": []any{map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("reply-%d", callNo)}},
				}},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 10},
			}},
		} {
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], b)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	sessionsDir := t.TempDir()
	cursor := "cursor-resp-cache-01"
	drv := &Driver{
		SessionsDir: sessionsDir,
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:      "resp-1",
				API:     APIResponses,
				BaseURL: srv.URL + "/v1",
				Model:   "gpt-5.4",
			}}
		},
	}

	s, _, err := drv.Start(agent.StartOptions{
		Dir:      workDir,
		Cursor:   cursor,
		Settings: agent.Settings{Model: "resp-1"},
	}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close(time.Second)

	// Turn 1: sends prompt_cache_key -> 400 -> degrades -> retries without prompt_cache_key.
	done := make(chan struct{}, 2)
	sess := s.(*session)
	origEmit := sess.emit
	sess.emit = agent.NewEmitter(func(ev agent.Event) {
		origEmit.Emit(ev)
		if ev.Type == agent.Settled {
			done <- struct{}{}
		}
	})
	sess.emit.Open()

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "first"}); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}
	<-done
	if err := s.Prompt(context.Background(), agent.Prompt{Text: "second"}); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(reqBodies) != 3 {
		t.Fatalf("expected 3 HTTP calls (initial + degraded retry + turn 2), got %d", len(reqBodies))
	}
	if reqBodies[0]["prompt_cache_key"] != cursor {
		t.Fatalf("call 1 prompt_cache_key = %v, want %q", reqBodies[0]["prompt_cache_key"], cursor)
	}
	if _, ok := reqBodies[1]["prompt_cache_key"]; ok {
		t.Fatalf("call 2 should omit prompt_cache_key after 400 degradation: %v", reqBodies[1])
	}
	if _, ok := reqBodies[2]["prompt_cache_key"]; ok {
		t.Fatalf("call 3 should keep prompt_cache_key disabled: %v", reqBodies[2])
	}

	wantUUID := sessionUUID(cursor)
	if !reUUID.MatchString(wantUUID) {
		t.Fatalf("sessionUUID(%q) = %q, not a valid v5 UUID", cursor, wantUUID)
	}
	for i, sid := range reqSessionH {
		if sid != wantUUID {
			t.Fatalf("call %d session_id header = %q, want %q", i+1, sid, wantUUID)
		}
	}

	// Verify custom session_id header is NOT overwritten.
	var customGot string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customGot = r.Header.Get("session_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`))
	}))
	defer srv2.Close()

	rc := &responsesClient{httpClient: srv2.Client()}
	_, err = rc.Complete(context.Background(), chatRequest{
		Model: ModelConfig{
			API:     APIResponses,
			BaseURL: srv2.URL + "/v1",
			Model:   "gpt-5.4",
			Headers: map[string]string{"session_id": "custom-user-session-id"},
		},
		SessionID: cursor,
		Items:     []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete with custom header: %v", err)
	}
	if customGot != "custom-user-session-id" {
		t.Fatalf("custom session_id was overwritten: got %q", customGot)
	}
}

func TestAnthropicRollingBreakpointsTailEditAnd400Degrade(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []map[string]any
		turn   int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		turn++
		cur := turn
		bodies = append(bodies, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id":          fmt.Sprintf("msg_%d", cur),
			"type":        "message",
			"role":        "assistant",
			"stop_reason": "end_turn",
			"content":     []any{map[string]any{"type": "text", "text": fmt.Sprintf("answer-%d", cur)}},
			"usage": map[string]any{
				"input_tokens":                100,
				"cache_read_input_tokens":     80,
				"cache_creation_input_tokens": 20,
				"output_tokens":               10,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	workDir := t.TempDir()
	sessionsDir := t.TempDir()
	drv := &Driver{
		SessionsDir:    sessionsDir,
		CacheKeepalive: -1,
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:      "claude-1",
				API:     APIAnthropic,
				BaseURL: srv.URL,
				Model:   "claude-sonnet-4-6",
			}}
		},
	}

	settled := make(chan struct{}, 8)
	s, info, err := drv.Start(agent.StartOptions{
		Dir:      workDir,
		Settings: agent.Settings{Model: "claude-1"},
	}, func(ev agent.Event) {
		if ev.Type == agent.Settled {
			settled <- struct{}{}
		}
	}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close(time.Second)

	// Run 4 turns so rolling window fills and shifts forward.
	for i := 1; i <= 4; i++ {
		if err := s.Prompt(context.Background(), agent.Prompt{Text: fmt.Sprintf("user-turn-%d", i)}); err != nil {
			t.Fatalf("Prompt %d: %v", i, err)
		}
		<-settled
	}

	// Edit ONLY the tail of transcript.json (replace last item's text) and run turn 5.
	tPath := filepath.Join(sessionsDir, info.Cursor, "transcript.json")
	rawT, err := os.ReadFile(tPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var doc struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rawT, &doc); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	if len(doc.Items) < 5 {
		t.Fatalf("expected >=5 items, got %d", len(doc.Items))
	}
	doc.Items[len(doc.Items)-1]["content"] = "[harness] edited tail note"
	editedRaw, _ := json.MarshalIndent(doc, "", " ")
	if err := os.WriteFile(tPath, editedRaw, 0o644); err != nil {
		t.Fatalf("write edited transcript: %v", err)
	}

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "user-turn-5-after-tail-edit"}); err != nil {
		t.Fatalf("Prompt 5: %v", err)
	}
	<-settled

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 5 {
		t.Fatalf("expected 5 anthropic requests, got %d", len(bodies))
	}
	for i, b := range bodies {
		sysCnt, msgIdxs := countAnthropicCacheBreakpoints(b)
		if sysCnt != 1 {
			t.Fatalf("req %d: system cache breakpoints = %d, want 1", i+1, sysCnt)
		}
		total := sysCnt + len(msgIdxs)
		if total > 4 {
			t.Fatalf("req %d: total cache breakpoints = %d > 4 (msgIdxs=%v)", i+1, total, msgIdxs)
		}
		if len(msgIdxs) == 0 {
			t.Fatalf("req %d: expected at least 1 message cache breakpoint", i+1)
		}
	}
	// On turn 4 (4th request), we should have 1 system + 3 rolling message breakpoints = 4.
	_, msgIdxs4 := countAnthropicCacheBreakpoints(bodies[3])
	if len(msgIdxs4) != 3 {
		t.Fatalf("req 4: expected 3 rolling message breakpoints, got %v", msgIdxs4)
	}
	// On turn 5 after tail edit, historical breakpoints before the edited tail must still be preserved!
	_, msgIdxs5 := countAnthropicCacheBreakpoints(bodies[4])
	if len(msgIdxs5) != 3 {
		t.Fatalf("req 5 (after tail edit): expected 3 message breakpoints (2 historical + latest), got %v", msgIdxs5)
	}
	// At least 2 historical indices must be strictly earlier than the last message.
	msgs5, _ := bodies[4]["messages"].([]any)
	lastIdx5 := len(msgs5) - 1
	earlier := 0
	for _, idx := range msgIdxs5 {
		if idx < lastIdx5 {
			earlier++
		}
	}
	if earlier < 2 {
		t.Fatalf("req 5 (after tail edit): historical breakpoints lost; msgIdxs=%v lastIdx=%d", msgIdxs5, lastIdx5)
	}

	// Verify out-of-bounds RequestEnds + thinking-only block handling smoothly falls back.
	ac := &anthropicClient{}
	items := []map[string]any{
		{"role": "user", "content": "hello"},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "hmm", "signature": "sig1"},
		}},
	}
	msgs, itemMap := normalizeAnthropicMessagesWithMap(items)
	applyAnthropicCacheBreakpoints(msgs, itemMap, []int{99, 100, -5}, 3)
	// Assistant message has only thinking (not cacheable), so fallback must land on user message 0.
	sysCnt, mIdxs := countAnthropicCacheBreakpoints(map[string]any{"messages": func() []any {
		out := make([]any, len(msgs))
		for i, m := range msgs {
			out[i] = m
		}
		return out
	}()})
	if sysCnt != 0 || len(mIdxs) != 1 || mIdxs[0] != 0 {
		t.Fatalf("out-of-bounds + thinking-only fallback failed: mIdxs=%v msgs=%v", mIdxs, msgs)
	}

	// Verify HTTP 400 rejecting cache_control degrades per (endpoint, model) and retries.
	var degradeCalls int
	var lastBody map[string]any
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		degradeCalls++
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		lastBody = b
		if degradeCalls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"cache_control is not supported on this proxy"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"degraded-ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer srv400.Close()

	ac.httpClient = srv400.Client()
	resp, err := ac.Complete(context.Background(), chatRequest{
		Model:  ModelConfig{API: APIAnthropic, BaseURL: srv400.URL, Model: "claude-sonnet-4-6"},
		System: "sys prompt",
		Items:  []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Anthropic cache_control 400 degrade failed: %v", err)
	}
	if resp.Text != "degraded-ok" || degradeCalls != 2 {
		t.Fatalf("got text=%q calls=%d, want degraded-ok / 2", resp.Text, degradeCalls)
	}
	if _, ok := lastBody["system"].(string); !ok {
		t.Fatalf("expected plain string system after cache_control degradation, got %T", lastBody["system"])
	}
	sc, mi := countAnthropicCacheBreakpoints(lastBody)
	if sc != 0 || len(mi) != 0 {
		t.Fatalf("expected 0 cache_control after degradation, got sys=%d msgs=%v", sc, mi)
	}
}

func TestAnthropicBashCacheKeepaliveAndStopLoss(t *testing.T) {
	t.Run("triggers_and_stops_on_command_end_and_records_cost", func(t *testing.T) {
		var (
			mu             sync.Mutex
			mainCalls      int
			keepaliveCalls int
			keepBodies     []map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)

			isStream, _ := body["stream"].(bool)
			w.Header().Set("Content-Type", "application/json")

			if !isStream {
				mu.Lock()
				keepaliveCalls++
				keepBodies = append(keepBodies, body)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type": "message", "role": "assistant", "stop_reason": "max_tokens",
					"content": []any{map[string]any{"type": "text", "text": "."}},
					"usage": map[string]any{
						"input_tokens":                1,
						"cache_read_input_tokens":     100000,
						"cache_creation_input_tokens": 0,
						"output_tokens":               1,
					},
				})
				return
			}

			mu.Lock()
			mainCalls++
			mc := mainCalls
			mu.Unlock()

			if mc == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type": "message", "role": "assistant", "stop_reason": "tool_use",
					"content": []any{
						map[string]any{
							"type": "tool_use", "id": "toolu_bash_1", "name": "bash",
							"input": map[string]any{"command": "sleep 0.22 && echo done", "description": "sleep briefly"},
						},
					},
					"usage": map[string]any{
						"input_tokens":                100,
						"cache_read_input_tokens":     0,
						"cache_creation_input_tokens": 100000,
						"output_tokens":               20,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "message", "role": "assistant", "stop_reason": "end_turn",
				"content": []any{map[string]any{"type": "text", "text": "all done"}},
				"usage": map[string]any{
					"input_tokens":                50,
					"cache_read_input_tokens":     100000,
					"cache_creation_input_tokens": 0,
					"output_tokens":               10,
				},
			})
		}))
		defer srv.Close()

		sessionsDir := t.TempDir()
		drv := &Driver{
			SessionsDir:    sessionsDir,
			CacheKeepalive: 50 * time.Millisecond,
			Models: func() []ModelConfig {
				return []ModelConfig{{
					ID:      "claude-ka",
					API:     APIAnthropic,
					BaseURL: srv.URL,
					Model:   "claude-sonnet-4-6",
				}}
			},
		}

		settled := make(chan struct{}, 2)
		s, info, err := drv.Start(agent.StartOptions{
			Dir:      t.TempDir(),
			Settings: agent.Settings{Model: "claude-ka"},
		}, func(ev agent.Event) {
			if ev.Type == agent.Settled {
				settled <- struct{}{}
			}
		}, nil)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer s.Close(time.Second)

		if err := s.Prompt(context.Background(), agent.Prompt{Text: "run slow command"}); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		<-settled

		mu.Lock()
		pingsAtEnd := keepaliveCalls
		kBodies := append([]map[string]any(nil), keepBodies...)
		mu.Unlock()

		if pingsAtEnd < 2 {
			t.Fatalf("expected >= 2 keepalive pings during 220ms command at 50ms interval, got %d", pingsAtEnd)
		}
		// Wait another 120ms to prove keepalive stopped immediately when bash ended.
		time.Sleep(120 * time.Millisecond)
		mu.Lock()
		pingsAfter := keepaliveCalls
		mu.Unlock()
		if pingsAfter != pingsAtEnd {
			t.Fatalf("keepalive continued after command ended: before=%d after=%d", pingsAtEnd, pingsAfter)
		}

		// Verify keepalive body overrode only stream=false and max_tokens=1.
		kb := kBodies[0]
		if kb["stream"] != false {
			t.Fatalf("keepalive stream = %v, want false", kb["stream"])
		}
		if n, ok := jsonInt(kb["max_tokens"]); !ok || n != 1 {
			t.Fatalf("keepalive max_tokens = %v, want 1", kb["max_tokens"])
		}
		if kb["system"] == nil || kb["messages"] == nil {
			t.Fatalf("keepalive missing system/messages snapshot: %v", kb)
		}

		// Verify meta.json includes keepalive cost.
		metaRaw, err := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "meta.json"))
		if err != nil {
			t.Fatalf("read meta.json: %v", err)
		}
		var meta sessionMeta
		if err := json.Unmarshal(metaRaw, &meta); err != nil {
			t.Fatalf("unmarshal meta: %v", err)
		}
		if !meta.HasCost || meta.CostUSD <= 0 {
			t.Fatalf("expected positive cost in meta.json, got HasCost=%v CostUSD=%v", meta.HasCost, meta.CostUSD)
		}
		// Main turn 1 (~0.375) + main turn 2 (~0.030) + >=2 keepalives (>=0.060) > 0.45.
		if meta.CostUSD < 0.45 {
			t.Fatalf("expected meta.CostUSD to include keepalive spend (>0.45), got %.6f", meta.CostUSD)
		}
	})

	t.Run("economic_stoploss_caps_pings", func(t *testing.T) {
		// For claude-sonnet-4-6: writeRate=3.75, readRate=0.30.
		// savingsCap = (3.75 - 0.30) * 100_000 / 1e6 = $0.345.
		// Each ping costs ~$0.030015 -> at most 11 pings ($0.330 <= $0.345), never 12 ($0.360 > $0.345).
		var pings atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			if isStream, _ := body["stream"].(bool); !isStream {
				pings.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type": "message", "role": "assistant", "stop_reason": "max_tokens",
					"content": []any{map[string]any{"type": "text", "text": "."}},
					"usage": map[string]any{
						"input_tokens":                0,
						"cache_read_input_tokens":     100000,
						"cache_creation_input_tokens": 0,
						"output_tokens":               1,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "message", "role": "assistant", "stop_reason": "end_turn",
				"content": []any{map[string]any{"type": "text", "text": "ok"}},
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 2},
			})
		}))
		defer srv.Close()

		drv := &Driver{
			SessionsDir:    t.TempDir(),
			CacheKeepalive: 10 * time.Millisecond,
			Models: func() []ModelConfig {
				return []ModelConfig{{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}}
			},
		}
		s, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "c"}}, func(agent.Event) {}, nil)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer s.Close(time.Second)

		sess := s.(*session)
		sess.lastWireBody = []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":100}`)
		sess.lastCacheTokens = 100_000
		sess.lastPromptTokens = 100_000
		sess.lastWireModel = ModelConfig{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}

		stop := sess.startBashKeepalive(context.Background())
		time.Sleep(260 * time.Millisecond) // enough for >20 ticks if uncapped
		stop()

		got := pings.Load()
		if got < 8 || got > 11 {
			t.Fatalf("economic stop-loss expected 8..11 pings, got %d", got)
		}
	})

	t.Run("stops_on_cache_miss_rewrite_and_400", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			usage  map[string]any
		}{
			{
				name:   "cache_miss",
				status: http.StatusOK,
				usage:  map[string]any{"input_tokens": 1000, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "output_tokens": 1},
			},
			{
				name:   "cache_rewrite",
				status: http.StatusOK,
				usage:  map[string]any{"input_tokens": 10, "cache_read_input_tokens": 500, "cache_creation_input_tokens": 500, "output_tokens": 1},
			},
			{
				name:   "http_400",
				status: http.StatusBadRequest,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var pings atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					pings.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad keepalive"}}`))
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"type": "message", "role": "assistant", "stop_reason": "max_tokens",
						"content": []any{map[string]any{"type": "text", "text": "."}},
						"usage":   tc.usage,
					})
				}))
				defer srv.Close()

				drv := &Driver{
					SessionsDir:    t.TempDir(),
					CacheKeepalive: 15 * time.Millisecond,
					Models: func() []ModelConfig {
						return []ModelConfig{{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}}
					},
				}
				s, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "c"}}, func(agent.Event) {}, nil)
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				defer s.Close(time.Second)

				sess := s.(*session)
				sess.lastWireBody = []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":100}`)
				sess.lastCacheTokens = 50_000
				sess.lastPromptTokens = 50_000
				sess.lastWireModel = ModelConfig{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}

				stop := sess.startBashKeepalive(context.Background())
				time.Sleep(120 * time.Millisecond)
				stop()

				if got := pings.Load(); got != 1 {
					t.Fatalf("%s: expected keepalive to stop after 1 ping, got %d", tc.name, got)
				}
			})
		}
	})

	t.Run("max_cost_usd_caps_keepalive_and_cancel_aborts_inflight", func(t *testing.T) {
		var pings atomic.Int32
		inflightStarted := make(chan struct{}, 1)
		inflightCancelled := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			n := pings.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type": "message", "role": "assistant", "stop_reason": "max_tokens",
					"content": []any{map[string]any{"type": "text", "text": "."}},
					"usage":   map[string]any{"input_tokens": 0, "cache_read_input_tokens": 100000, "output_tokens": 1},
				})
				return
			}
			select {
			case inflightStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case inflightCancelled <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		// Sub-check A: MaxCostUSD = $0.05 with baseCost = $0.01 and estPingCost = $0.03 allows only 1 ping ($0.04 <= $0.05, 2nd would be $0.07 > $0.05).
		drv := &Driver{
			SessionsDir:    t.TempDir(),
			CacheKeepalive: 15 * time.Millisecond,
			MaxCostUSD:     0.05,
			Models: func() []ModelConfig {
				return []ModelConfig{{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}}
			},
		}
		s, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "c"}}, func(agent.Event) {}, nil)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer s.Close(time.Second)

		sess := s.(*session)
		sess.meta.CostUSD = 0.01
		sess.meta.HasCost = true
		sess.lastWireBody = []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":100}`)
		sess.lastCacheTokens = 100_000
		sess.lastPromptTokens = 100_000
		sess.lastWireModel = ModelConfig{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}

		stop := sess.startBashKeepalive(context.Background())
		time.Sleep(100 * time.Millisecond)
		stop()
		if got := pings.Load(); got != 1 {
			t.Fatalf("MaxCostUSD should cap keepalive at 1 ping, got %d", got)
		}

		// Sub-check B: stopping keepalive immediately aborts an in-flight HTTP request.
		drv.MaxCostUSD = 0
		stop2 := sess.startBashKeepalive(context.Background())
		select {
		case <-inflightStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for in-flight keepalive request")
		}
		stop2()
		select {
		case <-inflightCancelled:
		case <-time.After(time.Second):
			t.Fatal("expected in-flight keepalive request to be cancelled immediately on stop")
		}
	})
}

func TestOpenRouterSessionHeaderAndAnthropicCacheControl(t *testing.T) {
	var (
		mu      sync.Mutex
		headers []http.Header
		bodies  []map[string]any
		calls   int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		calls++
		callNo := calls
		headers = append(headers, r.Header.Clone())
		bodies = append(bodies, body)
		mu.Unlock()

		// Reject cache_control on call 2 (when testing 400 degradation).
		if callNo == 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"cache_control unsupported"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     1000,
				"completion_tokens": 100,
				"cost":              0.0123,
			},
		})
	}))
	defer srv.Close()

	cc := &chatClient{httpClient: srv.Client()}

	// Call 1: OpenRouter + anthropic/* model -> x-session-id header + cache_control on system & last message + usage.cost parsed.
	mcAnthropic := ModelConfig{
		Provider: "openrouter",
		BaseURL:  srv.URL + "/v1",
		Model:    "anthropic/claude-sonnet-4-6",
	}
	resp, err := cc.Complete(context.Background(), chatRequest{
		Model:     mcAnthropic,
		System:    "system instructions",
		SessionID: "or-cursor-123",
		Items: []map[string]any{
			{"role": "user", "content": "first"},
			{"role": "assistant", "content": "mid"},
			{"role": "user", "content": "latest"},
		},
	})
	if err != nil {
		t.Fatalf("OpenRouter call 1 failed: %v", err)
	}
	if !resp.Usage.HasCost || math.Abs(resp.Usage.CostUSD-0.0123) > 1e-9 {
		t.Fatalf("expected usage.cost=0.0123, got HasCost=%v CostUSD=%v", resp.Usage.HasCost, resp.Usage.CostUSD)
	}

	// Call 2 -> 400 on cache_control -> call 3 succeeds without cache_control.
	_, err = cc.Complete(context.Background(), chatRequest{
		Model:     mcAnthropic,
		System:    "system instructions",
		SessionID: "or-cursor-123",
		Items:     []map[string]any{{"role": "user", "content": "retry test"}},
	})
	if err != nil {
		t.Fatalf("OpenRouter 400 degrade failed: %v", err)
	}

	// Call 4: OpenRouter + non-anthropic model + custom x-session-id -> keeps custom header, no cache_control.
	mcOpenAI := ModelConfig{
		Provider: "openrouter",
		BaseURL:  srv.URL + "/v1",
		Model:    "openai/gpt-4o",
		Headers:  map[string]string{"x-session-id": "user-custom-sid"},
	}
	_, err = cc.Complete(context.Background(), chatRequest{
		Model:     mcOpenAI,
		System:    "system instructions",
		SessionID: "or-cursor-123",
		Items:     []map[string]any{{"role": "user", "content": "hello"}},
	})
	if err != nil {
		t.Fatalf("OpenRouter non-anthropic call failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("expected 4 calls, got %d", len(bodies))
	}
	if got := headers[0].Get("x-session-id"); got != "or-cursor-123" {
		t.Fatalf("call 1 x-session-id = %q, want or-cursor-123", got)
	}
	// Verify call 1 injected cache_control on system (index 0) and last message (index 3).
	msgs1, _ := bodies[0]["messages"].([]any)
	if len(msgs1) != 4 {
		t.Fatalf("call 1 messages len = %d, want 4", len(msgs1))
	}
	hasCC := func(mAny any) bool {
		m, _ := mAny.(map[string]any)
		parts, _ := m["content"].([]any)
		for _, pAny := range parts {
			if p, ok := pAny.(map[string]any); ok && p["cache_control"] != nil {
				return true
			}
		}
		return false
	}
	if !hasCC(msgs1[0]) || hasCC(msgs1[1]) || hasCC(msgs1[2]) || !hasCC(msgs1[3]) {
		t.Fatalf("unexpected OpenRouter cache_control placement on call 1: %v", msgs1)
	}
	// Call 3 (degraded retry) must have NO cache_control.
	msgs3, _ := bodies[2]["messages"].([]any)
	for i, m := range msgs3 {
		if hasCC(m) {
			t.Fatalf("call 3 msg %d still had cache_control after 400 degradation", i)
		}
	}
	// Call 4 (openai/gpt-4o with custom x-session-id): custom header preserved, no cache_control.
	if got := headers[3].Get("x-session-id"); got != "user-custom-sid" {
		t.Fatalf("call 4 custom x-session-id = %q, want user-custom-sid", got)
	}
	msgs4, _ := bodies[3]["messages"].([]any)
	for _, m := range msgs4 {
		if hasCC(m) {
			t.Fatalf("call 4 non-anthropic model should not receive cache_control")
		}
	}
}

func TestCalculateCostStatusLineAndMaxCostUSD(t *testing.T) {
	// 1. Standard pricing with uncached input + cached read + cache write + output.
	// claude-sonnet-4-6: Input 3.0, CachedRead 0.30, CacheWrite 3.75, Output 15.0.
	mcSonnet := ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-6"}
	uStd := chatUsage{
		PromptTokens:     100_000, // 40k uncached + 40k cached + 20k write
		CachedTokens:     40_000,
		CacheWriteTokens: 20_000,
		CompletionTokens: 10_000,
	}
	cost, ok := CalculateCost(mcSonnet, uStd)
	if !ok {
		t.Fatal("expected known cost for claude-sonnet-4-6")
	}
	wantStd := (40_000*3.0 + 40_000*0.30 + 20_000*3.75 + 10_000*15.0) / 1e6
	if math.Abs(cost-wantStd) > 1e-9 {
		t.Fatalf("standard cost = %.8f, want %.8f", cost, wantStd)
	}

	// 2. Long-context tiered pricing (PromptTokens > 200_000 -> Input 6.0, CachedRead 0.60, CacheWrite 7.50, Output 22.5).
	uLong := chatUsage{
		PromptTokens:     250_000, // 100k uncached + 100k cached + 50k write
		CachedTokens:     100_000,
		CacheWriteTokens: 50_000,
		CompletionTokens: 10_000,
	}
	costLong, ok := CalculateCost(mcSonnet, uLong)
	if !ok {
		t.Fatal("expected long-context cost")
	}
	wantLong := (100_000*6.0 + 100_000*0.60 + 50_000*7.50 + 10_000*22.5) / 1e6
	if math.Abs(costLong-wantLong) > 1e-9 {
		t.Fatalf("long-context cost = %.8f, want %.8f", costLong, wantLong)
	}

	// 3. Upstream usage.cost takes precedence even for unknown models.
	mcUnknown := ModelConfig{Provider: "local", Model: "my-private-llm-7b"}
	if c, ok := CalculateCost(mcUnknown, uStd); ok || c != 0 {
		t.Fatalf("unknown model must return (0, false), got (%v, %v)", c, ok)
	}
	uUpstream := chatUsage{PromptTokens: 500, CompletionTokens: 100, CostUSD: 0.42, HasCost: true}
	if c, ok := CalculateCost(mcUnknown, uUpstream); !ok || math.Abs(c-0.42) > 1e-9 {
		t.Fatalf("upstream cost should win: got (%v, %v)", c, ok)
	}

	// 4. statusLine formatting with and without pricing / cache write.
	sNoPrice := &session{meta: sessionMeta{
		Turn: 2, InputTokens: 5000, CachedTokens: 2000, OutputTokens: 300, LastContextTokens: 5000,
		StartTime: time.Now().Unix() - 5,
	}}
	lineNoPrice := sNoPrice.statusLine(100_000)
	if strings.Contains(lineNoPrice, "$") {
		t.Fatalf("unknown-price statusLine must omit cost: %q", lineNoPrice)
	}
	if !strings.Contains(lineNoPrice, "(cached 2.0k)") {
		t.Fatalf("statusLine missing cached tokens: %q", lineNoPrice)
	}

	sWithPrice := &session{meta: sessionMeta{
		Turn: 3, InputTokens: 12000, CachedTokens: 8000, CacheWriteTokens: 1500, OutputTokens: 400,
		LastContextTokens: 12000, CostUSD: 0.42, HasCost: true, StartTime: time.Now().Unix() - 10,
	}}
	lineWithPrice := sWithPrice.statusLine(200_000)
	if !strings.Contains(lineWithPrice, "$0.42") || !strings.Contains(lineWithPrice, "cached 8.0k, write 1.5k") {
		t.Fatalf("unexpected priced statusLine: %q", lineWithPrice)
	}

	// 5. MaxCostUSD stops multi-turn loop cleanly before exceeding budget on next call.
	var apiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := apiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Return a bash tool call on turn 1 with cost $0.10 (exceeding MaxCostUSD $0.05).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{
					"role":    "assistant",
					"content": fmt.Sprintf("step %d", n),
					"tool_calls": []any{map[string]any{
						"id":   fmt.Sprintf("call_%d", n),
						"type": "function",
						"function": map[string]any{
							"name":      "bash",
							"arguments": `{"command":"echo hi","description":"say hi"}`,
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{
				"prompt_tokens":     1000,
				"completion_tokens": 100,
				"cost":              0.10,
			},
		})
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	drv := &Driver{
		SessionsDir: sessionsDir,
		MaxCostUSD:  0.05,
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: srv.URL + "/v1", Model: "custom-model"}}
		},
	}

	var (
		evMu   sync.Mutex
		errMsg string
	)
	settled := make(chan struct{}, 2)
	s, info, err := drv.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
	}, func(ev agent.Event) {
		if ev.Type == agent.Error {
			evMu.Lock()
			errMsg = ev.Text
			evMu.Unlock()
		}
		if ev.Type == agent.Settled {
			settled <- struct{}{}
		}
	}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close(time.Second)

	if err := s.Prompt(context.Background(), agent.Prompt{Text: "spend money"}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	<-settled

	if got := apiCalls.Load(); got != 1 {
		t.Fatalf("MaxCostUSD should stop before turn 2 model call; got %d API calls", got)
	}
	evMu.Lock()
	gotErr := errMsg
	evMu.Unlock()
	if !strings.Contains(gotErr, "maximum session cost") {
		t.Fatalf("expected maximum session cost error, got %q", gotErr)
	}

	metaRaw, err := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "meta.json"))
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	var meta sessionMeta
	_ = json.Unmarshal(metaRaw, &meta)
	if !meta.HasCost || math.Abs(meta.CostUSD-0.10) > 1e-9 {
		t.Fatalf("persisted meta cost = (%v, %v), want (0.10, true)", meta.CostUSD, meta.HasCost)
	}
}

func TestSelfHealingErrorMatchersPrecision(t *testing.T) {
	// Positive cases.
	toolPairErrs := []*apiError{
		{Status: 400, Body: `{"error":{"message":"An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'."}}`},
		{Status: 400, Body: `{"error":{"message":"Invalid parameter: messages with role 'tool' must be a response to a preceeding message with 'tool_calls'."}}`},
		{Status: 400, Body: `{"error":{"message":"No tool output found for function call call_abc."}}`},
		{Status: 400, Body: `{"error":{"message":"No tool call found for function call output with call_id call_xyz."}}`},
		{Status: 400, Body: "{\"error\":{\"message\":\"messages.1: `tool_use` ids were found without `tool_result` blocks immediately after: toolu_1\"}}"},
		{Status: 400, Body: "{\"error\":{\"message\":\"messages.2: unexpected `tool_use_id` found in `tool_result` blocks: toolu_9\"}}"},
	}
	for i, ae := range toolPairErrs {
		if !ae.isToolPairError() {
			t.Errorf("toolPairErrs[%d] not matched: %s", i, ae.Body)
		}
	}

	imageErrs := []*apiError{
		{Status: 400, Body: `{"error":{"message":"Invalid content type. image_url is only supported by certain models."}}`},
		{Status: 400, Body: `{"error":{"message":"This model does not support image inputs."}}`},
		{Status: 400, Body: `{"error":{"message":"Could not process image"}}`},
		{Status: 422, Body: `{"error":{"message":"Invalid base64 image data"}}`},
	}
	for i, ae := range imageErrs {
		if !ae.isImageError() {
			t.Errorf("imageErrs[%d] not matched: %s", i, ae.Body)
		}
	}

	reasoningErrs := []*apiError{
		{Status: 400, Body: `{"error":{"message":"messages.1.content.0.thinking: Invalid signature in thinking block"}}`},
		{Status: 400, Body: `{"error":{"message":"thinking or redacted_thinking blocks in the latest assistant message cannot be modified"}}`},
		{Status: 400, Body: `{"error":{"message":"Could not decrypt encrypted_content for reasoning item"}}`},
		{Status: 400, Body: `{"error":{"message":"Invalid thought_signature on tool call"}}`},
		{Status: 422, Body: `{"error":{"message":"Unsupported reasoning_details in assistant message"}}`},
	}
	for i, ae := range reasoningErrs {
		if !ae.isReasoningError() {
			t.Errorf("reasoningErrs[%d] not matched: %s", i, ae.Body)
		}
	}

	// Negative cases: auth, billing/quota, rate limits, server errors, overflow must NEVER match stages 3-5.
	nonHealable := []*apiError{
		{Status: 401, Code: "authentication_error", Body: `{"error":{"type":"authentication_error","message":"Invalid API key"}}`},
		{Status: 403, Code: "permission_error", Body: `{"error":{"type":"permission_error","message":"Permission denied for image tool"}}`},
		{Status: 400, Code: "insufficient_quota", Body: `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`},
		{Status: 429, Code: "rate_limit_error", Body: `{"error":{"type":"rate_limit_error","message":"Rate limit exceeded"}}`},
		{Status: 400, Code: "context_length_exceeded", Body: `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`},
		{Status: 500, Code: "server_error", Body: `{"error":{"message":"Could not process image due to internal error"}}`},
	}
	for i, ae := range nonHealable {
		if ae.isToolPairError() || ae.isImageError() || ae.isReasoningError() {
			t.Errorf("nonHealable[%d] falsely matched self-healing: status=%d code=%s body=%s", i, ae.Status, ae.Code, ae.Body)
		}
	}
}

func TestSelfHealingTransformsAcrossAllThreeProtocols(t *testing.T) {
	// 1. OpenAI Chat
	cc := &chatClient{}
	chatItems := []map[string]any{
		{"role": "tool", "tool_call_id": "dangling_0", "content": "orphan"},
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "look"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		}},
		{
			"role":              "assistant",
			"content":           "running",
			"reasoning_content": "secret thought",
			"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "x"}},
			"thought_signature": "sig-chat",
			"tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "thought_signature": "sig-tc", "function": map[string]any{"name": "bash", "arguments": `{}`}},
				map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "bash", "arguments": `{}`}},
			},
		},
		{"role": "tool", "tool_call_id": "c1", "content": "ok1"},
		{"role": "tool", "tool_call_id": "c1", "content": "dup1"},
	}
	repChat, ch := cc.RepairToolPairs(chatItems)
	if ch != 3 { // dropped dangling_0 + dropped dup1 + added synthetic c2
		t.Fatalf("chat RepairToolPairs changes = %d, want 3 (items=%v)", ch, repChat)
	}
	if repChat[0]["role"] != "user" {
		t.Fatalf("expected dangling_0 dropped, got %v", repChat[0])
	}
	if repChat[len(repChat)-1]["tool_call_id"] != "c2" {
		t.Fatalf("expected synthetic tool result for c2, got %v", repChat[len(repChat)-1])
	}

	imgChat, imgCnt := cc.StripImages(repChat)
	if imgCnt != 1 || !strings.Contains(contentText(imgChat[0]["content"]), imageOmittedPlaceholder) {
		t.Fatalf("chat StripImages failed: cnt=%d item=%v", imgCnt, imgChat[0])
	}

	reasChat, reasCnt := cc.StripReasoning(imgChat)
	if reasCnt < 4 {
		t.Fatalf("chat StripReasoning expected >=4 stripped fields, got %d", reasCnt)
	}
	asst := reasChat[1]
	for _, k := range []string{"reasoning_content", "reasoning_details", "thought_signature"} {
		if _, ok := asst[k]; ok {
			t.Fatalf("chat StripReasoning left %q behind", k)
		}
	}

	// 2. OpenAI Responses
	rc := &responsesClient{}
	respItems := []map[string]any{
		{"type": "function_call_output", "call_id": "orphan_out", "output": "stale"},
		{"role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "inspect"},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64,BBBB"},
		}},
		{"type": "reasoning", "encrypted_content": "enc_blob", "summary": []any{map[string]any{"type": "summary_text", "text": "s"}}},
		{"type": "function_call", "call_id": "fc1", "name": "bash", "arguments": `{}`},
		{"type": "function_call", "call_id": "fc2", "name": "bash", "arguments": `{}`},
		{"type": "function_call_output", "call_id": "fc1", "output": "out1"},
		{"type": "function_call_output", "call_id": "fc1", "output": "dup"},
	}
	repResp, rch := rc.RepairToolPairs(respItems)
	if rch != 3 { // dropped orphan_out + dropped dup + added fc2
		t.Fatalf("responses RepairToolPairs changes = %d, want 3", rch)
	}
	imgResp, rImgCnt := rc.StripImages(repResp)
	if rImgCnt != 1 || !strings.Contains(contentText(imgResp[0]["content"]), imageOmittedPlaceholder) {
		t.Fatalf("responses StripImages failed: cnt=%d item=%v", rImgCnt, imgResp[0])
	}
	reasResp, rReasCnt := rc.StripReasoning(imgResp)
	if rReasCnt != 1 {
		t.Fatalf("responses StripReasoning count = %d, want 1", rReasCnt)
	}
	for _, it := range reasResp {
		if it["type"] == "reasoning" {
			t.Fatalf("responses StripReasoning left reasoning item behind")
		}
	}

	// 3. Anthropic Messages
	ac := &anthropicClient{}
	antItems := []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "orphan_u", "content": "bad"},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "see pic"},
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "CCCC"}},
		}},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "deep", "signature": "sig_bad"},
			map[string]any{"type": "redacted_thinking", "data": "opaque"},
			map[string]any{"type": "tool_use", "id": "tu1", "name": "bash", "input": map[string]any{}},
			map[string]any{"type": "tool_use", "id": "tu2", "name": "bash", "input": map[string]any{}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "DDDD"}},
			}},
			map[string]any{"type": "tool_result", "tool_use_id": "tu_wrong", "content": "dangling"},
		}},
	}
	repAnt, ach := ac.RepairToolPairs(antItems)
	if ach != 3 { // dropped orphan_u + dropped tu_wrong + added synthetic tu2
		t.Fatalf("anthropic RepairToolPairs changes = %d, want 3 (items=%v)", ach, repAnt)
	}
	imgAnt, aImgCnt := ac.StripImages(repAnt)
	if aImgCnt != 2 { // user image + nested tool_result image
		t.Fatalf("anthropic StripImages count = %d, want 2", aImgCnt)
	}
	reasAnt, aReasCnt := ac.StripReasoning(imgAnt)
	if aReasCnt != 2 { // thinking + redacted_thinking
		t.Fatalf("anthropic StripReasoning count = %d, want 2", aReasCnt)
	}
	for _, it := range reasAnt {
		if blocks, ok := it["content"].([]any); ok {
			for _, bAny := range blocks {
				if b, ok := bAny.(map[string]any); ok && (b["type"] == "thinking" || b["type"] == "redacted_thinking") {
					t.Fatalf("anthropic StripReasoning left %v behind", b["type"])
				}
			}
		}
	}
}

func TestCallModelSelfHealingEndToEndAndNoInfiniteLoop(t *testing.T) {
	// End-to-end cascading recovery on Anthropic:
	// Call 1 returns tool_pair error -> repairs transcript + adds [harness] note
	// Call 2 returns image error -> strips image + adds [harness] note
	// Call 3 returns thinking signature error -> strips thinking + adds [harness] note
	// Call 4 succeeds!
	var (
		mu     sync.Mutex
		calls  int
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)

		mu.Lock()
		calls++
		cur := calls
		bodies = append(bodies, b)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 1:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.2: unexpected tool_use_id found in tool_result blocks"}}`))
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Could not process image"}}`))
		case 3:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Invalid signature in thinking block"}}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "message", "role": "assistant", "stop_reason": "end_turn",
				"content": []any{map[string]any{"type": "text", "text": "healed-all-three"}},
				"usage":   map[string]any{"input_tokens": 50, "output_tokens": 10},
			})
		}
	}))
	defer srv.Close()

	drv := &Driver{
		SessionsDir:    t.TempDir(),
		CacheKeepalive: -1,
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6"}}
		},
	}
	s, _, err := drv.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "c"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close(time.Second)

	sess := s.(*session)
	// Seed corrupted items directly (dangling tool_result, image, thinking block).
	sess.items = []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "check this"},
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AAAA"}},
		}},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "old thought", "signature": "bad_sig"},
			map[string]any{"type": "text", "text": "working"},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "dangling_id", "content": "orphan"},
			map[string]any{"type": "text", "text": "continue"},
		}},
	}

	resp, ok := sess.callModel(context.Background(), sess.activeProvider(), ModelConfig{
		ID: "c", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6",
	}, "", "", nil)
	if !ok || resp == nil || resp.Text != "healed-all-three" {
		t.Fatalf("expected cascading self-healing success, ok=%v resp=%v", ok, resp)
	}
	mu.Lock()
	gotCalls := calls
	finalBodyBytes, _ := json.Marshal(bodies[len(bodies)-1])
	mu.Unlock()
	if gotCalls != 4 {
		t.Fatalf("expected 4 calls across 3 healing stages, got %d", gotCalls)
	}
	finalStr := string(finalBodyBytes)
	if !strings.Contains(finalStr, imageOmittedPlaceholder) || strings.Contains(finalStr, "dangling_id") || strings.Contains(finalStr, "bad_sig") {
		t.Fatalf("final healed payload still dirty: %s", finalStr)
	}
	if !strings.Contains(finalStr, "[harness] repaired") || !strings.Contains(finalStr, "[harness] omitted") || !strings.Contains(finalStr, "[harness] stripped") {
		t.Fatalf("final healed payload missing [harness] recovery notes: %s", finalStr)
	}

	// Verify infinite-loop protection: persistent image error retries at most once!
	var loopCalls atomic.Int32
	srvLoop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"This model does not support image inputs."}}`))
	}))
	defer srvLoop.Close()

	var errSeen string
	drv2 := &Driver{
		SessionsDir: t.TempDir(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m", API: APIChat, BaseURL: srvLoop.URL + "/v1", Model: "gpt-4o"}}
		},
	}
	s2, _, err := drv2.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "m"}}, func(ev agent.Event) {
		if ev.Type == agent.Error {
			errSeen = ev.Text
		}
	}, nil)
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}
	defer s2.Close(time.Second)

	sess2 := s2.(*session)
	sess2.items = []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		}},
	}
	_, ok2 := sess2.callModel(context.Background(), sess2.activeProvider(), ModelConfig{
		ID: "m", API: APIChat, BaseURL: srvLoop.URL + "/v1", Model: "gpt-4o",
	}, "", "", nil)
	if ok2 {
		t.Fatal("expected callModel to fail after single retry on persistent image error")
	}
	if got := loopCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 calls (initial + 1 image-strip retry), got %d", got)
	}
	if !strings.Contains(errSeen, "image") {
		t.Fatalf("expected error event reporting image failure, got %q", errSeen)
	}

	// Verify Responses protocol end-to-end reasoning-strip recovery.
	var respCalls atomic.Int32
	var respFinalInput []any
	srvResp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		n := respCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"Could not decrypt encrypted_content for reasoning item"}}`))
			return
		}
		respFinalInput, _ = b["input"].([]any)
		_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resp-healed"}]}],"usage":{"input_tokens":30,"output_tokens":5}}`))
	}))
	defer srvResp.Close()

	drv3 := &Driver{
		SessionsDir: t.TempDir(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "r", API: APIResponses, BaseURL: srvResp.URL + "/v1", Model: "gpt-5.4"}}
		},
	}
	s3, _, err := drv3.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "r"}}, func(agent.Event) {}, nil)
	if err != nil {
		t.Fatalf("Start s3: %v", err)
	}
	defer s3.Close(time.Second)

	sess3 := s3.(*session)
	sess3.items = []map[string]any{
		{"role": "user", "content": "hi"},
		{"type": "reasoning", "encrypted_content": "corrupted_blob"},
		{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "prev"}}},
	}
	r3, ok3 := sess3.callModel(context.Background(), sess3.activeProvider(), ModelConfig{
		ID: "r", API: APIResponses, BaseURL: srvResp.URL + "/v1", Model: "gpt-5.4",
	}, "", "", nil)
	if !ok3 || r3 == nil || r3.Text != "resp-healed" {
		t.Fatalf("Responses reasoning self-healing failed: ok=%v resp=%v", ok3, r3)
	}
	if respCalls.Load() != 2 {
		t.Fatalf("expected 2 Responses calls, got %d", respCalls.Load())
	}
	for _, itAny := range respFinalInput {
		if m, ok := itAny.(map[string]any); ok && m["type"] == "reasoning" {
			t.Fatalf("expected reasoning item stripped in retry input: %v", respFinalInput)
		}
	}
}
