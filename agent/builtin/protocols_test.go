package builtin

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func TestResolveAPIAndGatewayRouting(t *testing.T) {
	cases := []struct {
		api   API
		model string
		want  API
	}{
		{"", "gpt-5", APIChat},
		{APIChat, "claude-opus-4-6", APIChat},
		{APIResponses, "gpt-5.4", APIResponses},
		{APIAnthropic, "claude-sonnet-4-6", APIAnthropic},
		{APIGateway, "claude-opus-4-6", APIAnthropic},
		{APIGateway, "anthropic/claude-sonnet-4-5", APIAnthropic},
		{APIGateway, "us.anthropic.claude-sonnet-4-5-v1", APIAnthropic},
		{APIGateway, "gemini-2.5-pro", APIChat},
		{APIGateway, "google/gemini-3-flash", APIChat},
		{APIGateway, "gpt-5.4", APIResponses},
		{APIGateway, "openai/o3", APIResponses},
	}
	for _, tc := range cases {
		mc := ModelConfig{API: tc.api, Model: tc.model}
		if got := mc.resolvedAPI(); got != tc.want {
			t.Errorf("resolvedAPI(%q, %q) = %q, want %q", tc.api, tc.model, got, tc.want)
		}
	}
}

func TestEndpointsJoin(t *testing.T) {
	if got := responsesEndpoint(ModelConfig{}); got != "https://api.openai.com/v1/responses" {
		t.Fatalf("default responses endpoint = %q", got)
	}
	if got := responsesEndpoint(ModelConfig{BaseURL: "https://x.test/v1/responses/"}); got != "https://x.test/v1/responses" {
		t.Fatalf("dedup responses endpoint = %q", got)
	}
	if got := responsesEndpoint(ModelConfig{BaseURL: "https://x.test/v1/chat/completions"}); got != "https://x.test/v1/responses" {
		t.Fatalf("chat->responses endpoint = %q", got)
	}
	if got := anthropicEndpoint(ModelConfig{}); got != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("default anthropic endpoint = %q", got)
	}
	if got := anthropicEndpoint(ModelConfig{BaseURL: "https://x.test/v1"}); got != "https://x.test/v1/messages" {
		t.Fatalf("v1 anthropic endpoint = %q", got)
	}
	if got := anthropicEndpoint(ModelConfig{BaseURL: "https://x.test/v1/messages"}); got != "https://x.test/v1/messages" {
		t.Fatalf("dedup anthropic endpoint = %q", got)
	}
	if got := anthropicEndpoint(ModelConfig{BaseURL: "https://x.test/custom/messages"}); got != "https://x.test/custom/messages" {
		t.Fatalf("custom messages endpoint = %q", got)
	}
}

func writeNamedSSE(w http.ResponseWriter, events [][2]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		if ev[0] != "" {
			fmt.Fprintf(w, "event: %s\n", ev[0])
		}
		fmt.Fprintf(w, "data: %s\n\n", ev[1])
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func TestResponsesHTTPStreamToolEncryptedAndIncomplete(t *testing.T) {
	var (
		mu      sync.Mutex
		reqs    []map[string]any
		headers []http.Header
		call    atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, body)
		headers = append(headers, r.Header.Clone())
		mu.Unlock()

		n := call.Add(1)
		switch n {
		case 1:
			// Reject service_tier with 400 to verify automatic degradation.
			if body["service_tier"] != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unsupported parameter: service_tier"}}`))
				return
			}
			t.Errorf("expected service_tier on first attempt")
		case 2:
			cmd := `echo resp-ok`
			if runtime.GOOS == "windows" {
				cmd = `Write-Output resp-ok`
			}
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Run echo"}`, cmd))
			writeNamedSSE(w, [][2]string{
				{"response.created", `{"type":"response.created","response":{"id":"resp_1"}}`},
				{"response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"Step 1"}`},
				{"response.reasoning_summary_part.done", `{"type":"response.reasoning_summary_part.done"}`},
				{"response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"Step 2"}`},
				{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"completed","encrypted_content":"enc_blob_123","summary":[{"type":"summary_text","text":"Step 1"},{"type":"summary_text","text":"Step 2"}]}}`},
				{"response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_resp_1","name":"bash"}}`},
				{"response.function_call_arguments.delta", fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":1,"delta":%s}`, string(argsJSON))},
				{"response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_resp_1","name":"bash","arguments":%s}}`, string(argsJSON))},
				{"response.completed", `{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":150,"output_tokens":40,"input_tokens_details":{"cached_tokens":50},"output_tokens_details":{"reasoning_tokens":20}}}}`},
			})
		case 3:
			// Return incomplete (max_output_tokens) to test automatic continuation!
			writeNamedSSE(w, [][2]string{
				{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"First half "}`},
				{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"First half "}]}}`},
				{"response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":220,"output_tokens":32}}}`},
			})
		default:
			writeNamedSSE(w, [][2]string{
				{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"second half."}`},
				{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"second half."}]}}`},
				{"response.completed", `{"type":"response.completed","response":{"usage":{"input_tokens":260,"output_tokens":18,"input_tokens_details":{"cached_tokens":180}}}}`},
			})
		}
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	d := &Driver{
		SessionsDir: sessionsDir,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:            "openai/gpt-5.4",
				Provider:      "OpenAI",
				API:           APIResponses,
				BaseURL:       srv.URL + "/v1",
				APIKey:        "sk-resp",
				Headers:       map[string]string{"X-Custom": "yes"},
				Model:         "gpt-5.4",
				MaxTokens:     4096,
				ContextWindow: 400000,
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "openai/gpt-5.4", Effort: "high", Tier: "priority"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "run test"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	var thinkText, toolText string
	var textParts []string
	for _, ev := range events {
		switch ev.Type {
		case agent.ThinkingDone:
			thinkText = ev.Text
		case agent.ToolEnd:
			toolText = ev.Text
		case agent.TextDone:
			textParts = append(textParts, ev.Text)
		}
	}
	if thinkText != "Step 1\n\nStep 2" {
		t.Fatalf("ThinkingDone = %q, want %q", thinkText, "Step 1\n\nStep 2")
	}
	if !strings.Contains(toolText, "resp-ok") {
		t.Fatalf("ToolEnd = %q, want resp-ok", toolText)
	}
	if strings.Join(textParts, "") != "First half second half." {
		t.Fatalf("TextDone parts = %v, want First half second half.", textParts)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}
	if headers[1].Get("X-Custom") != "yes" || headers[1].Get("Authorization") != "Bearer sk-resp" {
		t.Fatalf("unexpected headers: %v", headers[1])
	}
	if reqs[1]["service_tier"] != nil {
		t.Fatalf("service_tier should be stripped after 400: %v", reqs[1]["service_tier"])
	}
	if reqs[1]["max_output_tokens"] != float64(4096) || reqs[1]["store"] != false {
		t.Fatalf("unexpected responses payload flags: %v", reqs[1])
	}
	// Verify request 3 (after tool call) sent encrypted_content and stripped volatile id/status.
	inputJSON, _ := json.Marshal(reqs[2]["input"])
	if !strings.Contains(string(inputJSON), `"encrypted_content":"enc_blob_123"`) {
		t.Fatalf("request 3 missing encrypted_content: %s", inputJSON)
	}
	if strings.Contains(string(inputJSON), `"id":"rs_1"`) || strings.Contains(string(inputJSON), `"id":"fc_1"`) {
		t.Fatalf("request 3 did not strip volatile item id: %s", inputJSON)
	}
	// Verify request 4 received the incomplete cutoff note.
	input4JSON, _ := json.Marshal(reqs[3]["input"])
	if !strings.Contains(string(input4JSON), "cut off") {
		t.Fatalf("request 4 missing cutoff note: %s", input4JSON)
	}

	// Verify transcript.json persisted native Responses items including reasoning encrypted_content.
	rawT, err := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, "transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawT), `"encrypted_content": "enc_blob_123"`) || !strings.Contains(string(rawT), `"function_call_output"`) {
		t.Fatalf("transcript.json missing native Responses items: %s", rawT)
	}
}

func TestResponsesRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeNamedSSE(w, [][2]string{
			{"response.refusal.delta", `{"type":"response.refusal.delta","delta":"I cannot help with that."}`},
			{"response.completed", `{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5}}}`},
		})
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "r1", API: APIResponses, BaseURL: srv.URL, Model: "gpt-5.4"}}
		},
	}
	ch := make(chan agent.Event, 32)
	sess, _, err := d.Start(agent.StartOptions{Dir: t.TempDir(), Settings: agent.Settings{Model: "r1"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "bad request"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)
	sawRefusal := false
	for _, ev := range events {
		if ev.Type == agent.Error && strings.Contains(ev.Text, "I cannot help with that.") {
			sawRefusal = true
		}
	}
	if !sawRefusal {
		t.Fatalf("expected refusal error event, got %+v", events)
	}
}

// writeServerWSFrame writes an unmasked RFC 6455 server-to-client frame.
func writeServerWSFrame(w io.Writer, fin bool, opcode byte, payload []byte) error {
	b0 := opcode & 0x0f
	if fin {
		b0 |= 0x80
	}
	var hdr []byte
	hdr = append(hdr, b0)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 65536:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, ext[:]...)
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

// readMaskedClientWSFrame reads one masked RFC 6455 client-to-server frame.
func readMaskedClientWSFrame(br *bufio.Reader) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0f
	if hdr[1]&0x80 == 0 {
		return 0, nil, errors.New("client frame must be masked per RFC 6455")
	}
	plen := uint64(hdr[1] & 0x7f)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload = make([]byte, int(plen))
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i&3]
	}
	return opcode, payload, nil
}

func TestResponsesWebSocketAndFragmentationAndPing(t *testing.T) {
	var (
		gotCreate map[string]any
		gotPong   atomic.Bool
		mu        sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected websocket", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		accept := computeWSAccept(key)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		op, payload, err := readMaskedClientWSFrame(rw.Reader)
		if err != nil || op != wsOpText {
			return
		}
		var req map[string]any
		_ = json.Unmarshal(payload, &req)
		mu.Lock()
		gotCreate = req
		mu.Unlock()

		// Send fragmented text event with an interleaved RFC 6455 Ping!
		ev1 := `{"type":"response.output_text.delta","delta":"Hello over WS!"}`
		_ = writeServerWSFrame(conn, false, wsOpText, []byte(ev1[:20]))
		_ = writeServerWSFrame(conn, true, wsOpPing, []byte("hb"))
		// Verify client echoes Pong!
		pop, ppayload, perr := readMaskedClientWSFrame(rw.Reader)
		if perr == nil && pop == wsOpPong && string(ppayload) == "hb" {
			gotPong.Store(true)
		}
		_ = writeServerWSFrame(conn, true, wsOpContinuation, []byte(ev1[20:]))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":55,"output_tokens":9}}}`))
	}))
	defer srv.Close()

	cli := &responsesClient{httpClient: srv.Client()}
	var streamed strings.Builder
	resp, err := cli.Complete(context.Background(), chatRequest{
		Model: ModelConfig{
			API:       APIResponses,
			BaseURL:   srv.URL + "/v1",
			APIKey:    "sk-ws",
			Model:     "gpt-5.4",
			Transport: "websocket",
		},
		System: "sys",
		Items:  []map[string]any{{"role": "user", "content": "hi"}},
		OnText: func(d string) { streamed.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("WS Complete error: %v", err)
	}
	if resp.Text != "Hello over WS!" || streamed.String() != "Hello over WS!" {
		t.Fatalf("WS text = %q / streamed = %q", resp.Text, streamed.String())
	}
	if resp.Usage.PromptTokens != 55 || resp.Usage.CompletionTokens != 9 {
		t.Fatalf("WS usage = %+v", resp.Usage)
	}
	if !gotPong.Load() {
		t.Fatal("expected client to respond with Pong to interleaved Ping")
	}
	mu.Lock()
	defer mu.Unlock()
	if gotCreate["type"] != "response.create" || gotCreate["model"] != "gpt-5.4" {
		t.Fatalf("unexpected response.create payload: %+v", gotCreate)
	}
}

func TestResponsesWebSocketFallbackToHTTPSSE(t *testing.T) {
	var (
		wsAttempts   atomic.Int32
		httpAttempts atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			wsAttempts.Add(1)
			http.Error(w, "websocket not supported", http.StatusNotFound)
			return
		}
		httpAttempts.Add(1)
		writeNamedSSE(w, [][2]string{
			{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"via HTTP SSE"}`},
			{"response.completed", `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":4}}}`},
		})
	}))
	defer srv.Close()

	cli := &responsesClient{httpClient: srv.Client()}
	mc := ModelConfig{
		API:       APIResponses,
		BaseURL:   srv.URL + "/v1",
		Model:     "gpt-5.4",
		Transport: "auto",
	}
	req := chatRequest{Model: mc, Items: []map[string]any{{"role": "user", "content": "hi"}}}

	resp1, err := cli.Complete(context.Background(), req)
	if err != nil || resp1.Text != "via HTTP SSE" {
		t.Fatalf("first fallback call = %+v, %v", resp1, err)
	}
	if !cli.isWSDisabled(responsesEndpoint(mc)) {
		t.Fatal("expected WS fallback cache to mark endpoint disabled")
	}

	// Second call should skip WS completely and go straight to HTTP SSE.
	resp2, err := cli.Complete(context.Background(), req)
	if err != nil || resp2.Text != "via HTTP SSE" {
		t.Fatalf("second call = %+v, %v", resp2, err)
	}
	if wsAttempts.Load() != 1 || httpAttempts.Load() != 2 {
		t.Fatalf("attempts ws=%d http=%d, want ws=1 http=2", wsAttempts.Load(), httpAttempts.Load())
	}
}

func TestAnthropicStreamThinkingRedactedToolUsageAndDegradation(t *testing.T) {
	var (
		mu      sync.Mutex
		reqs    []map[string]any
		headers []http.Header
		call    atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, body)
		headers = append(headers, r.Header.Clone())
		mu.Unlock()

		n := call.Add(1)
		switch n {
		case 1:
			// Reject output_config to test degradation while keeping adaptive thinking.
			if body["output_config"] != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"output_config: Extra inputs are not permitted"}}`))
				return
			}
			t.Errorf("expected output_config on attempt 1")
		case 2:
			// Also reject adaptive to test fallback to enabled + budget_tokens.
			if th, ok := body["thinking"].(map[string]any); ok && th["type"] == "adaptive" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking.type: adaptive is not supported"}}`))
				return
			}
			t.Errorf("expected adaptive thinking on attempt 2")
		case 3:
			cmd := `echo claude-ok`
			if runtime.GOOS == "windows" {
				cmd = `Write-Output claude-ok`
			}
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Echo claude"}`, cmd))
			writeNamedSSE(w, [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":100,"cache_read_input_tokens":400,"cache_creation_input_tokens":50,"output_tokens":1}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Deep thought."}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc123"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"redacted_xyz"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_01","name":"bash","input":{}}}`},
				{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%s}}`, string(argsJSON))},
				{"content_block_stop", `{"type":"content_block_stop","index":2}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":60}}`},
				{"message_stop", `{"type":"message_stop"}`},
			})
		default:
			writeNamedSSE(w, [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"msg_2","usage":{"input_tokens":80,"cache_read_input_tokens":500,"cache_creation_input_tokens":20}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"All done!"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`},
				{"message_stop", `{"type":"message_stop"}`},
			})
		}
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	d := &Driver{
		SessionsDir: sessionsDir,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:            "anthropic/claude-opus-4-6",
				Provider:      "Anthropic",
				API:           APIAnthropic,
				BaseURL:       srv.URL,
				APIKey:        "sk-ant-key",
				Headers:       map[string]string{"anthropic-version": "2024-01-01"},
				Model:         "claude-opus-4-6",
				ContextWindow: 200000,
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "anthropic/claude-opus-4-6", Effort: "high"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "check claude"}); err != nil {
		t.Fatal(err)
	}
	events := waitSettled(t, ch)

	var gotThink, gotTool, gotText string
	for _, ev := range events {
		switch ev.Type {
		case agent.ThinkingDone:
			gotThink = ev.Text
		case agent.ToolEnd:
			gotTool = ev.Text
		case agent.TextDone:
			gotText = ev.Text
		}
	}
	if gotThink != "Deep thought." || !strings.Contains(gotTool, "claude-ok") || gotText != "All done!" {
		t.Fatalf("unexpected events: think=%q tool=%q text=%q", gotThink, gotTool, gotText)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}
	// Check headers: x-api-key and custom anthropic-version override.
	if headers[0].Get("x-api-key") != "sk-ant-key" || headers[0].Get("anthropic-version") != "2024-01-01" {
		t.Fatalf("unexpected headers: %v", headers[0])
	}
	// Request 3 should have degraded to enabled + budget_tokens without output_config.
	th3, _ := reqs[2]["thinking"].(map[string]any)
	if th3["type"] != "enabled" || reqs[2]["output_config"] != nil {
		t.Fatalf("expected degraded thinking=enabled on req 3, got thinking=%v output_config=%v", th3, reqs[2]["output_config"])
	}
	// Request 4 should preserve signed thinking + redacted_thinking + tool_result in messages.
	raw4, _ := json.Marshal(reqs[3]["messages"])
	if !strings.Contains(string(raw4), `"signature":"sig_abc123"`) ||
		!strings.Contains(string(raw4), `"type":"redacted_thinking"`) ||
		!strings.Contains(string(raw4), `"data":"redacted_xyz"`) ||
		!strings.Contains(string(raw4), `"tool_result"`) {
		t.Fatalf("request 4 missing preserved thinking/redacted/tool_result: %s", raw4)
	}

	// Verify meta.json recorded CacheWriteTokens (50+20=70) and CachedTokens (400+500=900).
	rawMeta, err := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta sessionMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.API != APIAnthropic || meta.CacheWriteTokens != 70 || meta.CachedTokens != 900 || meta.LastContextTokens != 600 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
}

func TestAnthropicPingDoesNotResetStallTimer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// Keep sending Anthropic ping events every 30ms — stall timeout is 120ms.
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	cli := &anthropicClient{
		httpClient:        srv.Client(),
		streamIdleTimeout: 120 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Complete retries on stall, so invoke completeOnce directly to assert fast stall detection.
	start := time.Now()
	_, err := cli.completeOnce(ctx, anthropicEndpoint(ModelConfig{BaseURL: srv.URL}), modelKey{endpoint: srv.URL, model: "claude"}, chatRequest{
		Model: ModelConfig{API: APIAnthropic, BaseURL: srv.URL, Model: "claude-opus-4-6"},
		Items: []map[string]any{{"role": "user", "content": "hi"}},
	})
	elapsed := time.Since(start)
	var stallErr *streamStallError
	if !errors.As(err, &stallErr) {
		t.Fatalf("expected streamStallError despite ping events, got %v (elapsed %s)", err, elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("stall took too long (%s); ping may have reset timer", elapsed)
	}
}

func TestAnthropicNormalizerFiltersUnsignedThinkingAndResolvesLocalImage(t *testing.T) {
	// Write a tiny valid 1x1 PNG to disk to test local image resolution.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	tempDir := t.TempDir()
	imgPath := filepath.Join(tempDir, "dot.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	items := []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "look"},
			map[string]any{"type": "image", "path": imgPath},
		}},
		{"role": "user", "content": "second user msg"},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "unsigned thought"},
			map[string]any{"type": "thinking", "thinking": "", "signature": "sig_empty"},
			map[string]any{"type": "thinking", "thinking": "valid thought", "signature": "sig_ok"},
			map[string]any{"type": "text", "text": "answer"},
		}},
	}
	norm, _ := normalizeAnthropicMessagesWithScope(items, tempDir, "")
	if len(norm) != 2 {
		t.Fatalf("expected adjacent user messages merged -> 2 msgs, got %d: %+v", len(norm), norm)
	}
	rawUser, _ := json.Marshal(norm[0])
	if !strings.Contains(string(rawUser), `"type":"base64"`) || !strings.Contains(string(rawUser), `"media_type":"image/png"`) {
		t.Fatalf("local image not resolved to Anthropic base64: %s", rawUser)
	}
	rawAsst, _ := json.Marshal(norm[1])
	if strings.Contains(string(rawAsst), "unsigned thought") || strings.Contains(string(rawAsst), "sig_empty") {
		t.Fatalf("unsigned/empty thinking not filtered: %s", rawAsst)
	}
	if !strings.Contains(string(rawAsst), "valid thought") || !strings.Contains(string(rawAsst), "sig_ok") {
		t.Fatalf("valid signed thinking lost: %s", rawAsst)
	}
}

func TestConvertTranscriptCrossProtocolAndToolIDRemap(t *testing.T) {
	illegalID := "call:weird/id.with.dots/and/very/long/suffix/exceeding/sixty/four/characters/0123456789"
	imgDataURL := "data:image/png;base64,AAAA"

	chatItems := []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "inspect this"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": imgDataURL}},
		}},
		{
			"role":              "assistant",
			"content":           "Running bash",
			"reasoning_content": "secret chain of thought",
			"tool_calls": []any{
				map[string]any{
					"id":            illegalID,
					"type":          "function",
					"extra_content": map[string]any{"google": map[string]any{"thought_signature": "gem-sig"}},
					"function":      map[string]any{"name": "bash", "arguments": `{"command":"ls","description":"List"}`},
				},
			},
		},
		{"role": "tool", "tool_call_id": illegalID, "content": "file.txt"},
		{"role": "user", "content": "[harness] turn 1"},
	}

	rawChat, err := itemsToRawMessages(chatItems)
	if err != nil {
		t.Fatal(err)
	}

	// Chat -> Anthropic
	rawAnt, err := convertTranscript(rawChat, APIChat, APIAnthropic)
	if err != nil {
		t.Fatalf("Chat -> Anthropic error: %v", err)
	}
	antItems, err := rawMessagesToItems(rawAnt)
	if err != nil {
		t.Fatal(err)
	}
	// Roles must strictly alternate (user, assistant, user where tool_result + harness merged!).
	if len(antItems) != 3 || antItems[0]["role"] != "user" || antItems[1]["role"] != "assistant" || antItems[2]["role"] != "user" {
		t.Fatalf("unexpected Anthropic roles: %+v", antItems)
	}
	antJSON, _ := json.Marshal(antItems)
	if strings.Contains(string(antJSON), "secret chain of thought") || strings.Contains(string(antJSON), "gem-sig") {
		t.Fatalf("non-portable reasoning/vendor fields leaked into Anthropic: %s", antJSON)
	}
	if !strings.Contains(string(antJSON), `"type":"base64"`) {
		t.Fatalf("image not converted to Anthropic base64 source: %s", antJSON)
	}
	// Check tool_use ID and tool_result tool_use_id are legal, identical, and deterministic!
	asstBlocks := antItems[1]["content"].([]any)
	var mappedUseID string
	for _, b := range asstBlocks {
		m := b.(map[string]any)
		if m["type"] == "tool_use" {
			mappedUseID = m["id"].(string)
		}
	}
	user2Blocks := antItems[2]["content"].([]any)
	if user2Blocks[0].(map[string]any)["type"] != "tool_result" {
		t.Fatalf("expected tool_result first in merged user message, got %+v", user2Blocks)
	}
	mappedResID := user2Blocks[0].(map[string]any)["tool_use_id"].(string)
	if mappedUseID == "" || mappedUseID != mappedResID || !reAnthropicToolID.MatchString(mappedUseID) {
		t.Fatalf("illegal or unpaired Anthropic tool ID: use=%q res=%q", mappedUseID, mappedResID)
	}

	// Verify determinism across repeated conversions.
	rawAnt2, err := convertTranscript(rawChat, APIChat, APIAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAnt[1]) != string(rawAnt2[1]) {
		t.Fatalf("tool ID remapping not deterministic:\n%s\nvs\n%s", rawAnt[1], rawAnt2[1])
	}

	// Anthropic -> Responses
	rawResp, err := convertTranscript(rawAnt, APIAnthropic, APIResponses)
	if err != nil {
		t.Fatalf("Anthropic -> Responses error: %v", err)
	}
	respItems, err := rawMessagesToItems(rawResp)
	if err != nil {
		t.Fatal(err)
	}
	respJSON, _ := json.Marshal(respItems)
	if !strings.Contains(string(respJSON), `"type":"input_image"`) ||
		!strings.Contains(string(respJSON), `"type":"function_call"`) ||
		!strings.Contains(string(respJSON), `"type":"function_call_output"`) {
		t.Fatalf("Responses conversion missing expected item types: %s", respJSON)
	}

	// Responses -> Chat (with a Responses reasoning item that must be stripped)
	withReasoning := append([]json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"enc_secret","summary":[{"type":"summary_text","text":"private"}]}`)}, rawResp...)
	rawBack, err := convertTranscript(withReasoning, APIResponses, APIChat)
	if err != nil {
		t.Fatalf("Responses -> Chat error: %v", err)
	}
	backJSON, _ := json.Marshal(rawBack)
	if strings.Contains(string(backJSON), "enc_secret") {
		t.Fatalf("Responses encrypted reasoning leaked into Chat: %s", backJSON)
	}
	if !strings.Contains(string(backJSON), `"role":"tool"`) || !strings.Contains(string(backJSON), `"image_url"`) {
		t.Fatalf("Chat round-trip missing tool or image_url: %s", backJSON)
	}
}

func TestSessionMidRunProtocolSwitchAndResume(t *testing.T) {
	var (
		mu        sync.Mutex
		paths     []string
		antBodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()

		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			writeSSE(w,
				`{"choices":[{"delta":{"content":"chat reply"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":5}}`,
			)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			writeNamedSSE(w, [][2]string{
				{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"responses reply"}`},
				{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"responses reply"}]}}`},
				{"response.completed", `{"type":"response.completed","response":{"usage":{"input_tokens":50,"output_tokens":6}}}`},
			})
		case strings.HasSuffix(r.URL.Path, "/messages"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			antBodies = append(antBodies, body)
			mu.Unlock()
			writeNamedSSE(w, [][2]string{
				{"message_start", `{"type":"message_start","message":{"usage":{"input_tokens":70}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"anthropic reply"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`},
				{"message_stop", `{"type":"message_stop"}`},
			})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	workDir := t.TempDir()
	d := &Driver{
		SessionsDir: sessionsDir,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{
				{ID: "m-chat", API: APIChat, BaseURL: srv.URL + "/v1", Model: "gpt-4o"},
				{ID: "m-resp", API: APIResponses, BaseURL: srv.URL + "/v1", Model: "gpt-5.4"},
				{ID: "m-ant", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-opus-4-6"},
			}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{Dir: workDir, Settings: agent.Settings{Model: "m-chat"}}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1 on Chat Completions.
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 1"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Switch to Responses via Configure() while idle -> transcript.json & meta.json convert immediately!
	if err := sess.Configure(context.Background(), agent.Settings{Model: "m-resp"}); err != nil {
		t.Fatal(err)
	}
	rawMeta, _ := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "meta.json"))
	var meta sessionMeta
	_ = json.Unmarshal(rawMeta, &meta)
	if meta.API != APIResponses {
		t.Fatalf("meta.API after Configure(m-resp) = %q, want %q", meta.API, APIResponses)
	}
	rawT, _ := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, "transcript.json"))
	rawGood, _ := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, ".state", "transcript.last_good.json"))
	if !strings.Contains(string(rawT), `"output_text"`) || string(rawT) != string(rawGood) {
		t.Fatalf("transcript or last_good not converted to Responses:\n%s", rawT)
	}

	// Turn 2 on Responses.
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "turn 2"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)
	sess.Close(time.Second)

	// Resume the same cursor directly on Anthropic -> auto-converts on load!
	ch2 := make(chan agent.Event, 64)
	sess2, _, err := d.Start(agent.StartOptions{
		Dir:      workDir,
		Cursor:   info.Cursor,
		Settings: agent.Settings{Model: "m-ant"},
	}, func(ev agent.Event) { ch2 <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess2.Close(time.Second)

	if err := sess2.Prompt(context.Background(), agent.Prompt{Text: "turn 3"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch2)

	// Verify journal.jsonl still has all 3 turns intact!
	hist, err := d.History(info.Cursor, workDir)
	if err != nil {
		t.Fatal(err)
	}
	var userMsgs int
	for _, ev := range hist {
		if ev.Type == agent.UserMessage {
			userMsgs++
		}
	}
	if userMsgs != 3 {
		t.Fatalf("journal user messages = %d, want 3 (must not be damaged by protocol switches)", userMsgs)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 3 || !strings.HasSuffix(paths[0], "/chat/completions") || !strings.HasSuffix(paths[1], "/responses") || !strings.HasSuffix(paths[2], "/messages") {
		t.Fatalf("unexpected request paths across protocol switches: %v", paths)
	}
	if len(antBodies) != 1 {
		t.Fatalf("expected 1 anthropic request, got %d", len(antBodies))
	}
	// Verify system prompt on Anthropic mentions Anthropic image block, not image_url.
	sysPrompt := contentText(antBodies[0]["system"])
	if !strings.Contains(sysPrompt, "image block") {
		t.Fatalf("Anthropic system prompt missing native image hint: %s", sysPrompt)
	}
}

func TestCompactionCutPointSafetyAcrossProtocols(t *testing.T) {
	pad := strings.Repeat("x", 2000)

	// 1. OpenAI Responses: must NEVER split reasoning + message + function_call or function_call + function_call_output.
	respItems := []map[string]any{
		{"role": "user", "content": "old task " + pad},
		{"type": "reasoning", "encrypted_content": "enc1", "summary": []any{map[string]any{"type": "summary_text", "text": "t1"}}},
		{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "calling tool " + pad}}},
		{"type": "function_call", "call_id": "fc1", "name": "bash", "arguments": `{"command":"ls"}`},
		{"type": "function_call_output", "call_id": "fc1", "output": "ok " + pad},
		{"role": "user", "content": "[harness] turn 1"},
		{"type": "reasoning", "encrypted_content": "enc2", "summary": []any{map[string]any{"type": "summary_text", "text": "t2"}}},
		{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "mid " + pad}}},
		{"type": "function_call", "call_id": "fc2", "name": "bash", "arguments": `{"command":"pwd"}`},
		{"type": "function_call_output", "call_id": "fc2", "output": "/tmp"},
	}
	respProv := providerForAPI(APIResponses)
	for _, keep := range []int64{10, 100, 500, 1000, 1500} {
		plan := respProv.PrepareCompaction(respItems, keep)
		if plan == nil {
			continue
		}
		first := plan.kept[0]
		if first["type"] == "message" || first["type"] == "function_call" || first["type"] == "function_call_output" {
			t.Fatalf("Responses compaction split group at cut=%d (keep=%d), first kept item = %+v", plan.cut, keep, first)
		}
	}

	// 2. Anthropic: must NEVER split assistant tool_use from user tool_result.
	antItems := []map[string]any{
		{"role": "user", "content": "task 1 " + pad},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "running " + pad},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "bash", "input": map[string]any{"command": "ls"}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "out1 " + pad},
		}},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_2", "name": "bash", "input": map[string]any{"command": "pwd"}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "content": "/tmp"},
		}},
	}
	antProv := providerForAPI(APIAnthropic)
	for _, keep := range []int64{10, 100, 500, 1000} {
		plan := antProv.PrepareCompaction(antItems, keep)
		if plan == nil {
			continue
		}
		if anthropicItemHasToolResult(plan.kept[0]) {
			t.Fatalf("Anthropic compaction split tool_use/tool_result at cut=%d (keep=%d)", plan.cut, keep)
		}
	}

	// 3. PairOpenCalls for Responses and Anthropic.
	repairedR, addedR := respProv.PairOpenCalls([]map[string]any{
		{"role": "user", "content": "go"},
		{"type": "function_call", "call_id": "c_open", "name": "bash", "arguments": "{}"},
	})
	if addedR != 1 || len(repairedR) != 3 || repairedR[2]["type"] != "function_call_output" || repairedR[2]["call_id"] != "c_open" {
		t.Fatalf("Responses PairOpenCalls = (%d, %+v)", addedR, repairedR)
	}

	repairedA, addedA := antProv.PairOpenCalls([]map[string]any{
		{"role": "user", "content": "go"},
		{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_open", "name": "bash", "input": map[string]any{}}}},
		{"role": "user", "content": "follow up"},
	})
	if addedA != 1 || len(repairedA) != 3 || !anthropicItemHasToolResult(repairedA[2]) {
		t.Fatalf("Anthropic PairOpenCalls should merge synthetic tool_result into next user message: (%d, %+v)", addedA, repairedA)
	}
}

// Off is said to a model of any protocol. One that refuses the word is asked without it from then on, and still gets the levels.
func TestThinkingOffIsSaid(t *testing.T) {
	for _, tc := range []struct {
		name             string
		client           apiProvider
		field, off, high string
	}{
		{"chat", &chatClient{}, "reasoning_effort", `"none"`, `"high"`},
		{"responses", &responsesClient{}, "reasoning", `{"effort":"none"}`, `{"effort":"high","summary":"auto"}`},
		{"messages", &anthropicClient{}, "thinking", `{"type":"disabled"}`, `{"type":"adaptive"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				got := string(body[tc.field])
				sent = append(sent, got)
				w.WriteHeader(http.StatusBadRequest)
				if got == tc.off {
					fmt.Fprintf(w, `{"error":{"message":"%s: this model is always thinking"}}`, tc.field)
				} else {
					fmt.Fprint(w, `{"error":{"message":"enough"}}`)
				}
			}))
			defer srv.Close()
			for _, step := range []struct {
				effort string
				want   []string
			}{{"off", []string{tc.off, ""}}, {"none", []string{""}}, {"high", []string{tc.high}}, {"", []string{""}}} {
				sent = nil
				_, err := tc.client.Complete(context.Background(), chatRequest{Model: ModelConfig{BaseURL: srv.URL + "/v1", Model: "some-model"}, Effort: step.effort, Items: []map[string]any{{"role": "user", "content": "hi"}}})
				if err == nil || !slices.Equal(sent, step.want) {
					t.Errorf("with %q the requests had %q, want %q (%v)", step.effort, sent, step.want, err)
				}
			}
		})
	}
}

func TestChatVendorDialectsHeadersMaxTokensTierAndExtraFields(t *testing.T) {
	// 1. Unit test vendor thinking dialect payloads across all supported vendors.
	dialectCases := []struct {
		name     string
		mc       ModelConfig
		effort   string
		checkKey string
		wantJSON string
	}{
		{"OpenRouter", ModelConfig{Provider: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", Model: "openai/gpt-5"}, "high", "reasoning", `{"effort":"high"}`},
		{"OpenRouter off", ModelConfig{Provider: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", Model: "openai/gpt-5"}, "off", "reasoning", `{"enabled":false}`},
		{"DeepSeek", ModelConfig{Provider: "DeepSeek", BaseURL: "https://api.deepseek.com", Model: "deepseek-chat"}, "high", "thinking", `{"type":"enabled"}`},
		{"DeepSeek off", ModelConfig{Provider: "DeepSeek", BaseURL: "https://api.deepseek.com", Model: "deepseek-chat"}, "none", "thinking", `{"type":"disabled"}`},
		{"Qwen", ModelConfig{Provider: "DashScope", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", Model: "qwen3-coder"}, "medium", "enable_thinking", `true`},
		{"Kimi", ModelConfig{Provider: "Moonshot", BaseURL: "https://api.moonshot.cn/v1", Model: "kimi-k2.5"}, "high", "thinking", `{"type":"enabled"}`},
		{"GLM", ModelConfig{Provider: "Zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "glm-5"}, "high", "thinking", `{"type":"enabled"}`},
		{"MiniMax", ModelConfig{Provider: "MiniMax", BaseURL: "https://api.minimax.io/v1", Model: "minimax-m2.5"}, "high", "reasoning_split", `true`},
		{"Gemini", ModelConfig{Provider: "Google", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-2.5-pro"}, "max", "reasoning_effort", `"high"`},
		{"Grok3Mini", ModelConfig{Provider: "xAI", BaseURL: "https://api.x.ai/v1", Model: "grok-3-mini"}, "high", "reasoning_effort", `"high"`},
		{"Groq", ModelConfig{Provider: "Groq", BaseURL: "https://api.groq.com/openai/v1", Model: "qwen/qwen3-32b"}, "off", "reasoning_effort", `"none"`},
		{"Qwen off", ModelConfig{BaseURL: "https://gateway.example/v1", Model: "Qwen/Qwen3-32B"}, "off", "enable_thinking", `false`},
		{"GLM off", ModelConfig{BaseURL: "https://gateway.example/v1", Model: "zai-org/glm-4.6"}, "off", "thinking", `{"type":"disabled"}`},
		{"Doubao", ModelConfig{BaseURL: "https://ark.cn-beijing.volces.com/api/v3", Model: "doubao-seed-1-8"}, "high", "reasoning_effort", `"high"`},
		{"Doubao off", ModelConfig{BaseURL: "https://gateway.example/v1", Model: "doubao-seed-1-8"}, "off", "thinking", `{"type":"disabled"}`},
		{"Ollama", ModelConfig{Provider: "Ollama", BaseURL: "http://localhost:11434/v1", Model: "qwen3:8b"}, "high", "reasoning_effort", `"high"`},
		{"Ollama off", ModelConfig{Provider: "Ollama", BaseURL: "http://localhost:11434/v1", Model: "qwen3:8b"}, "off", "reasoning_effort", `"none"`},
		{"OpenAI off", ModelConfig{BaseURL: "https://api.openai.com/v1", Model: "gpt-5.5"}, "off", "reasoning_effort", `"none"`},
		{"OpenAI default", ModelConfig{BaseURL: "https://api.openai.com/v1", Model: "gpt-5.5"}, "", "reasoning_effort", `null`},
		{"Mistral", ModelConfig{Provider: "Mistral", BaseURL: "https://api.mistral.ai/v1", Model: "magistral-medium"}, "high", "prompt_mode", `"reasoning"`},
	}
	for _, tc := range dialectCases {
		payload := map[string]any{}
		applyChatThinkingDialect(payload, tc.mc, tc.effort)
		got, _ := json.Marshal(payload[tc.checkKey])
		if string(got) != tc.wantJSON {
			t.Errorf("%s: payload[%q] = %s, want %s (full=%v)", tc.name, tc.checkKey, got, tc.wantJSON, payload)
		}
	}

	// 2. End-to-end Chat test: custom Headers, MaxTokens->max_completion_tokens fallback,
	//    service_tier 400 fallback, and Gemini extra_content/thought_signature preservation!
	var (
		mu      sync.Mutex
		reqs    []map[string]any
		headers []http.Header
		call    atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, body)
		headers = append(headers, r.Header.Clone())
		mu.Unlock()

		switch call.Add(1) {
		case 1:
			// Reject service_tier with 400.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"unknown field: service_tier"}}`))
		case 2:
			// Reject max_tokens asking for max_completion_tokens.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"use max_completion_tokens instead of max_tokens"}}`))
		case 3:
			// Stream tool call with Gemini extra_content.google.thought_signature!
			cmd := `echo gem-ok`
			if runtime.GOOS == "windows" {
				cmd = `Write-Output gem-ok`
			}
			argsJSON, _ := json.Marshal(fmt.Sprintf(`{"command":%q,"description":"Echo gem"}`, cmd))
			writeSSE(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"tc_gem","type":"function","extra_content":{"google":{"thought_signature":"sig_gemini_999"}},"function":{"name":"bash","arguments":%s}}]}}]}`, string(argsJSON)),
				`{"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":40,"completion_tokens":15}}`,
			)
		default:
			writeSSE(w,
				`{"choices":[{"delta":{"content":"done"}}]}`,
				`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":5}}`,
			)
		}
	}))
	defer srv.Close()

	sessionsDir := t.TempDir()
	d := &Driver{
		SessionsDir: sessionsDir,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:        "google/gemini-2.5-pro",
				Provider:  "Google",
				API:       APIChat,
				BaseURL:   srv.URL + "/v1",
				APIKey:    "ignored-when-override",
				Headers:   map[string]string{"Authorization": "Bearer custom-token", "X-Org": "acme"},
				Model:     "gemini-2.5-pro",
				MaxTokens: 2048,
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "google/gemini-2.5-pro", Effort: "high", Tier: "flex"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "test gemini"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}
	if headers[0].Get("Authorization") != "Bearer custom-token" || headers[0].Get("X-Org") != "acme" {
		t.Fatalf("custom headers not applied: %v", headers[0])
	}
	if reqs[2]["service_tier"] != nil || reqs[2]["max_tokens"] != nil || reqs[2]["max_completion_tokens"] != float64(2048) {
		t.Fatalf("expected degraded service_tier & max_completion_tokens on req 3: %v", reqs[2])
	}
	// Verify request 4 echoed back Gemini's extra_content.google.thought_signature!
	rawMsgs4, _ := json.Marshal(reqs[3]["messages"])
	if !strings.Contains(string(rawMsgs4), `"thought_signature":"sig_gemini_999"`) {
		t.Fatalf("request 4 lost Gemini thought_signature on tool_calls: %s", rawMsgs4)
	}
	// Verify transcript.json persisted it as well!
	rawT, _ := os.ReadFile(filepath.Join(sessionsDir, info.Cursor, "transcript.json"))
	if !strings.Contains(string(rawT), `"thought_signature": "sig_gemini_999"`) {
		t.Fatalf("transcript.json lost Gemini thought_signature: %s", rawT)
	}
}
