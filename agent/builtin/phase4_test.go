package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func makeTinyPNGBytes(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func makeSmallJPEGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i+0] = 200
		img.Pix[i+1] = 80
		img.Pix[i+2] = 40
		img.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeOversizedNoisyImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(42, 99))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint64()
		img.Pix[i+0] = byte(v)
		img.Pix[i+1] = byte(v >> 8)
		img.Pix[i+2] = byte(v >> 16)
		img.Pix[i+3] = 255
	}
	return img
}

func TestPhase4ImageFreezingAndThreeProtocols(t *testing.T) {
	workDir := t.TempDir()
	sessRoot := t.TempDir()

	pngBytes := makeTinyPNGBytes(t)
	jpgBytes := makeSmallJPEGBytes(t)

	pngPath := filepath.Join(workDir, "shot.png")
	jpgPath := filepath.Join(workDir, "photo.jpg")
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jpgPath, jpgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		wireReqs []string
		callNum  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		mu.Lock()
		wireReqs = append(wireReqs, body.String())
		mu.Unlock()

		n := callNum.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message":       map[string]any{"role": "assistant", "content": fmt.Sprintf("chat-%d", n)},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5},
			})
		case strings.HasSuffix(r.URL.Path, "/responses"):
			writeNamedSSE(w, [][2]string{
				{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"resp-ok"}`},
				{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resp-ok"}]}}`},
				{"response.completed", `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":5}}}`},
			})
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content":     []any{map[string]any{"type": "text", "text": "anth-ok"}},
				"stop_reason": "end_turn",
				"usage":       map[string]any{"input_tokens": 20, "output_tokens": 5},
			})
		default:
			http.Error(w, "unknown path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: sessRoot,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{
				{ID: "chat-m", API: APIChat, BaseURL: srv.URL + "/v1", Model: "gpt-4o", Images: true},
				{ID: "resp-m", API: APIResponses, BaseURL: srv.URL + "/v1", Model: "gpt-5.4", Images: true},
				{ID: "anth-m", API: APIAnthropic, BaseURL: srv.URL, Model: "claude-sonnet-4-6", Images: true},
			}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      workDir,
		Settings: agent.Settings{Model: "chat-m"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	// Send local images via relative path and file:// URI alongside an inline data URL.
	fileURI := "file://" + filepath.ToSlash(jpgPath)
	if runtime.GOOS == "windows" {
		fileURI = "file:///" + filepath.ToSlash(jpgPath)
	}
	if err := sess.Prompt(context.Background(), agent.Prompt{
		Text: "inspect images",
		Images: []agent.Image{
			{Path: "shot.png"},
			{Path: fileURI},
			{Data: base64.StdEncoding.EncodeToString(pngBytes), MimeType: "image/png"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Verify blobs stored in <sessionDir>/image-blobs/<sha256> and transcript uses agio-image:<sha>.
	sessDir := filepath.Join(sessRoot, info.Cursor)
	pngSHA := shaHex(pngBytes)
	jpgSHA := shaHex(jpgBytes)
	if _, err := os.Stat(filepath.Join(sessDir, "image-blobs", pngSHA)); err != nil {
		t.Fatalf("missing frozen PNG blob: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessDir, "image-blobs", jpgSHA)); err != nil {
		t.Fatalf("missing frozen JPEG blob: %v", err)
	}
	txRaw, err := os.ReadFile(filepath.Join(sessDir, "transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(txRaw), "agio-image:"+pngSHA) || !strings.Contains(string(txRaw), "agio-image:"+jpgSHA) {
		t.Fatalf("transcript.json should rewrite local paths to agio-image URIs, got: %s", txRaw)
	}

	// Delete the original source files! Subsequent turns across all 3 protocols must still expand from image-blobs/.
	if err := os.Remove(pngPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(jpgPath); err != nil {
		t.Fatal(err)
	}

	// Turn 2 on OpenAI Responses.
	if err := sess.Configure(context.Background(), agent.Settings{Model: "resp-m"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "check on responses"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Turn 3 on Anthropic Messages.
	if err := sess.Configure(context.Background(), agent.Settings{Model: "anth-m"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "check on anthropic"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(wireReqs) != 3 {
		t.Fatalf("expected 3 wire requests, got %d", len(wireReqs))
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)
	jpgB64 := base64.StdEncoding.EncodeToString(jpgBytes)

	// Chat Completions expanded to data:image/... URLs.
	if !strings.Contains(wireReqs[0], "data:image/png;base64,"+pngB64) || !strings.Contains(wireReqs[0], "data:image/jpeg;base64,"+jpgB64) {
		t.Fatalf("chat request missing expanded frozen images: %s", wireReqs[0])
	}
	if strings.Contains(wireReqs[0], "agio-image:") {
		t.Fatalf("chat request leaked raw agio-image URI: %s", wireReqs[0])
	}
	// Responses expanded after originals were deleted.
	if !strings.Contains(wireReqs[1], "data:image/png;base64,"+pngB64) || !strings.Contains(wireReqs[1], "data:image/jpeg;base64,"+jpgB64) {
		t.Fatalf("responses request missing expanded frozen images after delete: %s", wireReqs[1])
	}
	if strings.Contains(wireReqs[1], "agio-image:") {
		t.Fatalf("responses request leaked raw agio-image URI: %s", wireReqs[1])
	}
	// Anthropic expanded to base64 image source blocks after originals were deleted.
	if !strings.Contains(wireReqs[2], `"media_type":"image/png"`) || !strings.Contains(wireReqs[2], pngB64) ||
		!strings.Contains(wireReqs[2], `"media_type":"image/jpeg"`) || !strings.Contains(wireReqs[2], jpgB64) {
		t.Fatalf("anthropic request missing expanded frozen base64 images after delete: %s", wireReqs[2])
	}
	if strings.Contains(wireReqs[2], "agio-image:") {
		t.Fatalf("anthropic request leaked raw agio-image URI: %s", wireReqs[2])
	}
}

func TestPhase4ImageSecurityAndResize(t *testing.T) {
	workDir := t.TempDir()
	sessDir := t.TempDir()

	// 1. Fake extension (plain text named .png) must be rejected by magic bytes.
	fakePNG := filepath.Join(workDir, "fake.png")
	if err := os.WriteFile(fakePNG, []byte("this is plain text, not a png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := freezeImageFile(fakePNG, workDir, sessDir); err == nil {
		t.Fatal("expected fake.png with non-image magic bytes to be rejected")
	}

	// 2. Out-of-bounds path (and symlink escaping workDir) must be rejected.
	outsidePath := "/etc/hosts"
	if runtime.GOOS == "windows" {
		outsidePath = filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts")
	}
	if _, err := os.Stat(outsidePath); err == nil {
		if _, err := freezeImageFile(outsidePath, workDir, sessDir); err == nil {
			t.Fatalf("expected out-of-bounds path %q to be rejected", outsidePath)
		}
		if runtime.GOOS != "windows" {
			linkPath := filepath.Join(workDir, "escape.png")
			if err := os.Symlink(outsidePath, linkPath); err == nil {
				if _, err := freezeImageFile(linkPath, workDir, sessDir); err == nil {
					t.Fatal("expected symlink pointing outside allowed roots to be rejected")
				}
			}
		}
	}

	// Verify freezeTranscriptImages replaces rejected entries cleanly and preserves https/data URLs.
	items := []map[string]any{
		{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": fakePNG}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
			},
		},
	}
	changed, warnings := freezeTranscriptImages(items, workDir, sessDir)
	if !changed || len(warnings) != 1 {
		t.Fatalf("expected 1 warning for fake.png, got changed=%v warnings=%v", changed, warnings)
	}
	parts := items[0]["content"].([]any)
	p0 := parts[0].(map[string]any)
	if p0["type"] != "text" || !strings.Contains(p0["text"].(string), "image skipped") {
		t.Fatalf("expected rejected image part replaced with text placeholder, got %+v", p0)
	}
	if rawImageURL(parts[1].(map[string]any)) != "https://example.com/a.png" {
		t.Fatalf("expected https URL preserved, got %+v", parts[1])
	}
	if rawImageURL(parts[2].(map[string]any)) != "data:image/png;base64,AAAA" {
		t.Fatalf("expected data URL preserved, got %+v", parts[2])
	}

	// 3. Oversized PNG (> 4 MiB) is automatically downscaled under 4 MiB and stays valid PNG.
	bigImg := makeOversizedNoisyImage(1250, 1250)
	var pngBuf bytes.Buffer
	noComp := png.Encoder{CompressionLevel: png.NoCompression}
	if err := noComp.Encode(&pngBuf, bigImg); err != nil {
		t.Fatal(err)
	}
	if pngBuf.Len() <= maxImageStoreBytes {
		t.Fatalf("test setup error: expected PNG > 4 MiB, got %d bytes", pngBuf.Len())
	}
	bigPNGPath := filepath.Join(workDir, "huge.png")
	if err := os.WriteFile(bigPNGPath, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	uri, err := freezeImageFile(bigPNGPath, workDir, sessDir)
	if err != nil {
		t.Fatalf("freeze oversized PNG failed: %v", err)
	}
	sha := strings.TrimPrefix(uri, agioImageScheme)
	storedPNG, err := os.ReadFile(filepath.Join(sessDir, "image-blobs", sha))
	if err != nil {
		t.Fatal(err)
	}
	if len(storedPNG) > maxImageStoreBytes {
		t.Fatalf("stored PNG still exceeds 4 MiB: %d bytes", len(storedPNG))
	}
	if detectImageMIME(storedPNG) != "image/png" {
		t.Fatalf("expected resized blob to remain image/png, got %q", detectImageMIME(storedPNG))
	}
	if _, err := png.Decode(bytes.NewReader(storedPNG)); err != nil {
		t.Fatalf("resized PNG failed to decode: %v", err)
	}

	// 4. Oversized JPEG (> 4 MiB) is automatically downscaled under 4 MiB and stays valid JPEG.
	bigJPGImg := makeOversizedNoisyImage(1900, 1900)
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, bigJPGImg, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	if jpgBuf.Len() <= maxImageStoreBytes {
		t.Fatalf("test setup error: expected JPEG > 4 MiB, got %d bytes", jpgBuf.Len())
	}
	bigJPGPath := filepath.Join(workDir, "huge.jpg")
	if err := os.WriteFile(bigJPGPath, jpgBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	jpgURI, err := freezeImageFile(bigJPGPath, workDir, sessDir)
	if err != nil {
		t.Fatalf("freeze oversized JPEG failed: %v", err)
	}
	jpgSHA := strings.TrimPrefix(jpgURI, agioImageScheme)
	storedJPG, err := os.ReadFile(filepath.Join(sessDir, "image-blobs", jpgSHA))
	if err != nil {
		t.Fatal(err)
	}
	if len(storedJPG) > maxImageStoreBytes {
		t.Fatalf("stored JPEG still exceeds 4 MiB: %d bytes", len(storedJPG))
	}
	if detectImageMIME(storedJPG) != "image/jpeg" {
		t.Fatalf("expected resized blob to remain image/jpeg, got %q", detectImageMIME(storedJPG))
	}
	if _, err := jpeg.Decode(bytes.NewReader(storedJPG)); err != nil {
		t.Fatalf("resized JPEG failed to decode: %v", err)
	}
}

func TestPhase4ResponsesWebSocketLiveSteer(t *testing.T) {
	var (
		gotSteerPayload map[string]any
		mu              sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected websocket", http.StatusBadRequest)
			return
		}
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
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

		// Read initial response.create.
		op, payload, err := readMaskedClientWSFrame(rw.Reader)
		if err != nil || op != wsOpText {
			return
		}
		var createReq map[string]any
		_ = json.Unmarshal(payload, &createReq)
		if createReq["type"] != "response.create" {
			return
		}

		// Stream pre-steer response (resp_1).
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_1"}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"Draft A"}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Draft A"}]}}`))

		// Wait for client's live response.steer frame!
		sop, spayload, serr := readMaskedClientWSFrame(rw.Reader)
		if serr != nil || sop != wsOpText {
			return
		}
		var steerReq map[string]any
		_ = json.Unmarshal(spayload, &steerReq)
		mu.Lock()
		gotSteerPayload = steerReq
		mu.Unlock()

		// Accept steer and emit continuation response (resp_2).
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.steer.accepted","response_id":"resp_1"}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"steered"},"usage":{"input_tokens":40,"output_tokens":8}}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_2"}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"Switched to B"}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"Switched to B"}]}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":75,"output_tokens":12}}}`))
	}))
	defer srv.Close()

	sessRoot := t.TempDir()
	d := &Driver{
		SessionsDir: sessRoot,
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:        "ws-m",
				API:       APIResponses,
				BaseURL:   srv.URL + "/v1",
				Model:     "gpt-5.4",
				Transport: "websocket",
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sawDraft := make(chan struct{}, 1)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "ws-m"},
	}, func(ev agent.Event) {
		if ev.Type == agent.TextDelta && strings.Contains(ev.Text, "Draft A") {
			select {
			case sawDraft <- struct{}{}:
			default:
			}
		}
		ch <- ev
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "Work on A"}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-sawDraft:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial Draft A delta")
	}

	steerer := sess.(agent.Steerer)
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "Switch to B"}); err != nil {
		t.Fatalf("live WS steer failed: %v", err)
	}

	events := waitSettled(t, ch)

	// Verify exact WS response.steer wire format.
	mu.Lock()
	steerReq := gotSteerPayload
	mu.Unlock()
	if steerReq == nil {
		t.Fatal("server never received response.steer frame")
	}
	if steerReq["type"] != "response.steer" || steerReq["previous_response_id"] != "resp_1" || steerReq["input"] != "Switch to B" {
		t.Fatalf("unexpected response.steer payload: %+v", steerReq)
	}

	// Verify chronological event sequence: TextDone("Draft A") -> UserMessage("Switch to B") -> TextDone("Switched to B").
	var timeline []string
	for _, ev := range events {
		switch ev.Type {
		case agent.TextDone:
			timeline = append(timeline, "text:"+ev.Text)
		case agent.UserMessage:
			timeline = append(timeline, "user:"+ev.Text)
		}
	}
	wantTimeline := []string{"text:Draft A", "user:Switch to B", "text:Switched to B"}
	if strings.Join(timeline, " | ") != strings.Join(wantTimeline, " | ") {
		t.Fatalf("event timeline = %v, want %v", timeline, wantTimeline)
	}

	// Verify journal.jsonl contains the steered UserMessage in order.
	hist, err := d.History(info.Cursor, "")
	if err != nil {
		t.Fatal(err)
	}
	var histSummary []string
	for _, ev := range hist {
		switch ev.Type {
		case agent.UserMessage:
			histSummary = append(histSummary, "user:"+ev.Text)
		case agent.TextDone:
			histSummary = append(histSummary, "text:"+ev.Text)
		}
	}
	wantHist := []string{"user:Work on A", "text:Draft A", "user:Switch to B", "text:Switched to B"}
	if strings.Join(histSummary, " | ") != strings.Join(wantHist, " | ") {
		t.Fatalf("journal history = %v, want %v", histSummary, wantHist)
	}

	// Verify transcript.json item ordering matches exact chronological sequence.
	txRaw, err := os.ReadFile(filepath.Join(sessRoot, info.Cursor, "transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	items, err := parseTranscriptBytes(txRaw)
	if err != nil {
		t.Fatal(err)
	}
	// Expected: [user("Work on A"), assistant("Draft A"), user("Switch to B"), assistant("Switched to B"), harness status]
	if len(items) != 5 {
		t.Fatalf("expected 5 transcript items, got %d: %s", len(items), txRaw)
	}
	if contentText(items[0]["content"]) != "Work on A" ||
		contentText(items[1]["content"]) != "Draft A" ||
		items[2]["role"] != "user" || contentText(items[2]["content"]) != "Switch to B" ||
		contentText(items[3]["content"]) != "Switched to B" {
		t.Fatalf("unexpected transcript item order: %s", txRaw)
	}

	// Verify meta.json RequestEnds updated for both initial and steered request ends.
	metaRaw, err := os.ReadFile(filepath.Join(sessRoot, info.Cursor, ".state", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta sessionMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if len(meta.RequestEnds) < 2 || meta.RequestEnds[0] != 0 || meta.RequestEnds[1] != 2 {
		t.Fatalf("expected RequestEnds [0, 2], got %v", meta.RequestEnds)
	}
}

func TestPhase4ResponsesWebSocketSteerNoOvertakeImageAndRejectFallback(t *testing.T) {
	var (
		mu             sync.Mutex
		wsSteerFrames  []map[string]any
		createInputs   [][]any
		turnNum        atomic.Int32
		releaseFirstWS = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		hj := w.(http.Hijacker)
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
		if inp, ok := req["input"].([]any); ok {
			createInputs = append(createInputs, inp)
		}
		mu.Unlock()

		n := turnNum.Add(1)
		if n == 1 {
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_img_1"}}`))
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"first"}`))
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first"}]}}`))
			// Wait until test queues image + text steers, then verify NO ws steer frame arrived.
			<-releaseFirstWS
			_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			if fop, fp, ferr := readMaskedClientWSFrame(rw.Reader); ferr == nil && fop == wsOpText {
				var m map[string]any
				if json.Unmarshal(fp, &m) == nil && m["type"] == "response.steer" {
					mu.Lock()
					wsSteerFrames = append(wsSteerFrames, m)
					mu.Unlock()
				}
			}
			_ = conn.SetReadDeadline(time.Time{})
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"id":"resp_img_1","usage":{"input_tokens":10,"output_tokens":5}}}`))
			return
		}
		// Turn 2: also test steer rejection fallback if steer arrives; here just finish.
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_img_2"}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"done-after-img"}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done-after-img"}]}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"id":"resp_img_2","usage":{"input_tokens":30,"output_tokens":5}}}`))
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:        "ws-m",
				API:       APIResponses,
				BaseURL:   srv.URL + "/v1",
				Model:     "gpt-5.4",
				Transport: "websocket",
				Images:    true,
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sawFirst := make(chan struct{}, 1)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "ws-m"},
	}, func(ev agent.Event) {
		if ev.Type == agent.TextDelta && ev.Text == "first" {
			select {
			case sawFirst <- struct{}{}:
			default:
			}
		}
		ch <- ev
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "start"}); err != nil {
		t.Fatal(err)
	}
	<-sawFirst

	steerer := sess.(agent.Steerer)
	tinyB64 := base64.StdEncoding.EncodeToString(makeTinyPNGBytes(t))
	// 1) Steer with an image -> must queue, NOT send over WS.
	if err := steerer.Steer(context.Background(), agent.Prompt{
		Text:   "image-first",
		Images: []agent.Image{{Data: tinyB64, MimeType: "image/png"}},
	}); err != nil {
		t.Fatal(err)
	}
	// 2) Pure text steer while image is pending -> MUST NOT overtake the image via WS!
	if err := steerer.Steer(context.Background(), agent.Prompt{Text: "text-second"}); err != nil {
		t.Fatal(err)
	}
	close(releaseFirstWS)

	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(wsSteerFrames) != 0 {
		t.Fatalf("expected 0 live WS steer frames when image is pending, got %+v", wsSteerFrames)
	}
	if len(createInputs) != 2 {
		t.Fatalf("expected 2 WS turns, got %d", len(createInputs))
	}
	// Verify turn 2 input has "image-first" strictly BEFORE "text-second".
	rawTurn2, _ := json.Marshal(createInputs[1])
	idxImg := strings.Index(string(rawTurn2), "image-first")
	idxTxt := strings.Index(string(rawTurn2), "text-second")
	if idxImg < 0 || idxTxt < 0 || idxImg >= idxTxt {
		t.Fatalf("expected image-first before text-second in turn 2 input, got: %s", rawTurn2)
	}
}

func TestPhase4ResponsesWebSocketSteerRejectedFallback(t *testing.T) {
	var (
		mu       sync.Mutex
		reqTexts []string
		turnNum  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		hj := w.(http.Hijacker)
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
		mu.Lock()
		reqTexts = append(reqTexts, string(payload))
		mu.Unlock()

		n := turnNum.Add(1)
		if n == 1 {
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_rej_1"}}`))
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"turn1"}`))
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"turn1"}]}}`))
			// Read the live steer frame and reject it!
			_, _, _ = readMaskedClientWSFrame(rw.Reader)
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.steer.rejected","reason":"too_late"}`))
			_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"id":"resp_rej_1","usage":{"input_tokens":10,"output_tokens":5}}}`))
			return
		}
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.created","response":{"id":"resp_rej_2"}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_text.delta","delta":"handled-on-turn2"}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"handled-on-turn2"}]}}`))
		_ = writeServerWSFrame(conn, true, wsOpText, []byte(`{"type":"response.completed","response":{"id":"resp_rej_2","usage":{"input_tokens":20,"output_tokens":5}}}`))
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{
				ID:        "ws-m",
				API:       APIResponses,
				BaseURL:   srv.URL + "/v1",
				Model:     "gpt-5.4",
				Transport: "websocket",
			}}
		},
	}

	ch := make(chan agent.Event, 64)
	sawTurn1 := make(chan struct{}, 1)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "ws-m"},
	}, func(ev agent.Event) {
		if ev.Type == agent.TextDelta && ev.Text == "turn1" {
			select {
			case sawTurn1 <- struct{}{}:
			default:
			}
		}
		ch <- ev
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	<-sawTurn1
	if err := sess.(agent.Steerer).Steer(context.Background(), agent.Prompt{Text: "do-not-drop-me"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(reqTexts) != 2 {
		t.Fatalf("expected rejected steer to trigger turn 2, got %d turns", len(reqTexts))
	}
	if !strings.Contains(reqTexts[1], "do-not-drop-me") {
		t.Fatalf("turn 2 did not receive rejected steer message: %s", reqTexts[1])
	}
}

func TestPhase4ProgressUpdates(t *testing.T) {
	var (
		mu      sync.Mutex
		reqs    []string
		sysText string
		call    atomic.Int32
	)
	cmd := "echo ok"
	if runtime.GOOS == "windows" {
		cmd = "Write-Output ok"
	}
	toolArgs, _ := json.Marshal(map[string]any{"command": cmd, "description": "step"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		reqs = append(reqs, string(raw))
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, ok := msgs[0].(map[string]any); ok && m0["role"] == "system" {
				sysText, _ = m0["content"].(string)
			}
		}
		mu.Unlock()

		n := call.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Threshold is 2 silent turns, max 3 reminders per user turn:
		// Call 1 (silent 1) -> tool
		// Call 2 (silent 2) -> triggers reminder 1/3 -> tool
		// Call 3 (silent 1) -> tool
		// Call 4 (body text "status update"!) -> resets silent counter -> tool
		// Call 5 (silent 1) -> tool
		// Call 6 (silent 2) -> triggers reminder 2/3 -> tool
		// Call 7 (silent 1) -> tool
		// Call 8 (silent 2) -> triggers reminder 3/3 -> tool
		// Call 9 (silent 1) -> tool
		// Call 10 (silent 2) -> cap hit (3/3), NO 4th reminder -> tool
		// Call 11 -> final reply
		if n == 11 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message":       map[string]any{"role": "assistant", "content": "all done"},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 5},
			})
			return
		}
		content := ""
		if n == 4 {
			content = "Making steady progress..."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
					"tool_calls": []any{map[string]any{
						"id":   fmt.Sprintf("call_%d", n),
						"type": "function",
						"function": map[string]any{
							"name":      "bash",
							"arguments": string(toolArgs),
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10},
		})
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir:         t.TempDir(),
		Client:              srv.Client(),
		ProgressUpdates:     true,
		progressSilentTurns: 2,
		progressSilentDur:   time.Hour,
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: srv.URL + "/v1", Model: "gpt-4o"}}
		},
	}

	ch := make(chan agent.Event, 128)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "do long work"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(sysText, "progress update") {
		t.Fatalf("expected system prompt to include progress instruction, got: %s", sysText)
	}
	if len(reqs) != 11 {
		t.Fatalf("expected 11 requests, got %d", len(reqs))
	}
	// Reminder 1/3 should appear starting in request 3 (after silent turns 1 & 2).
	if strings.Contains(reqs[1], "progress reminder") {
		t.Fatalf("reminder fired too early in req 2: %s", reqs[1])
	}
	if !strings.Contains(reqs[2], "progress reminder (1/3)") {
		t.Fatalf("expected reminder (1/3) in req 3: %s", reqs[2])
	}
	// Call 4 emitted body text so req 6 (after call 5 = silent 1) should NOT have reminder 2/3 yet.
	if strings.Contains(reqs[5], "progress reminder (2/3)") {
		t.Fatalf("expected body text on call 4 to reset silent count before req 6: %s", reqs[5])
	}
	// Call 6 is silent 2 -> reminder 2/3 appears in req 7.
	if !strings.Contains(reqs[6], "progress reminder (2/3)") {
		t.Fatalf("expected reminder (2/3) in req 7: %s", reqs[6])
	}
	// Call 8 is silent 2 -> reminder 3/3 appears in req 9.
	if !strings.Contains(reqs[8], "progress reminder (3/3)") {
		t.Fatalf("expected reminder (3/3) in req 9: %s", reqs[8])
	}
	// Total reminders in final request 11 must be capped at 3 (no 4th reminder after calls 9 & 10).
	if got := strings.Count(reqs[10], "progress reminder"); got != 3 {
		t.Fatalf("expected exactly 3 progress reminders capped per user turn, got %d", got)
	}
}

func TestPhase4CallTrace(t *testing.T) {
	sessRoot := t.TempDir()
	traceRoot := t.TempDir()

	cmd := "echo hi"
	if runtime.GOOS == "windows" {
		cmd = "Write-Output hi"
	}
	toolArgs, _ := json.Marshal(map[string]any{"command": cmd, "description": "say hi"})

	var (
		call atomic.Int32
		mu   sync.Mutex
		reqs [][]map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		// Strip leading system message to match transcript items.
		if len(body.Messages) > 0 && body.Messages[0]["role"] == "system" {
			reqs = append(reqs, body.Messages[1:])
		} else {
			reqs = append(reqs, body.Messages)
		}
		mu.Unlock()

		n := call.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{map[string]any{
							"id":       "call_ct_1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": string(toolArgs)},
						}},
					},
					"finish_reason": "tool_calls",
				}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": "done"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 160, "completion_tokens": 10},
		})
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir:  sessRoot,
		CallTraceDir: traceRoot,
		Client:       srv.Client(),
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: srv.URL + "/v1", Model: "gpt-4o"}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "trace me"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Verify call trace lives outside sessionDir.
	sessDir := filepath.Join(sessRoot, info.Cursor)
	traceDir := filepath.Join(traceRoot, info.Cursor)
	if isPathWithin(traceDir, sessDir) {
		t.Fatalf("traceDir %q should be outside sessionDir %q", traceDir, sessDir)
	}

	// Verify blobs.jsonl has no duplicate SHAs.
	blobsRaw, err := os.ReadFile(filepath.Join(traceDir, "blobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	seenSHA := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(blobsRaw)), "\n") {
		var b callTraceBlob
		if err := json.Unmarshal([]byte(line), &b); err != nil {
			t.Fatal(err)
		}
		if seenSHA[b.SHA] {
			t.Fatalf("duplicate blob SHA %s in blobs.jsonl", b.SHA)
		}
		seenSHA[b.SHA] = true
	}

	// Reconstruct full request history with ReadCallTrace and compare against server receipts.
	entries, err := ReadCallTrace(traceDir)
	if err != nil {
		t.Fatalf("ReadCallTrace failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 call trace entries, got %d", len(entries))
	}
	if entries[0].Keep != 0 || len(entries[0].Add) != 1 {
		t.Fatalf("turn 1 trace expected keep=0 add=1, got keep=%d add=%d", entries[0].Keep, len(entries[0].Add))
	}
	if entries[1].Keep != 1 || len(entries[1].Add) == 0 {
		t.Fatalf("turn 2 trace expected keep=1 add>0, got keep=%d add=%d", entries[1].Keep, len(entries[1].Add))
	}
	if entries[0].WireSHA == "" || entries[1].WireSHA == "" {
		t.Fatalf("expected non-empty wire_sha in call trace entries: %+v", entries)
	}
	if entries[0].API != APIChat || entries[0].Model != "gpt-4o" || entries[0].Usage.InputTokens != 100 {
		t.Fatalf("unexpected entry[0] metadata: %+v", entries[0])
	}

	mu.Lock()
	defer mu.Unlock()
	for i := range entries {
		gotJSON, _ := json.Marshal(entries[i].Items)
		wantJSON, _ := json.Marshal(reqs[i])
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("entry[%d] reconstructed items mismatch:\ngot:  %s\nwant: %s", i, gotJSON, wantJSON)
		}
	}

	// Guard: configuring CallTraceDir inside sessionDir must disable tracing.
	if ct := newCallTracer(filepath.Join(sessDir, "nested-trace"), info.Cursor, sessDir); ct != nil {
		t.Fatal("expected newCallTracer to refuse writing inside sessionDir")
	}
}

func TestPhase4ShellEnvPolicy(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/dev",
		"OPENAI_API_KEY=sk-secret",
		"GITHUB_TOKEN=ghp_123",
		"DB_CLIENT_SECRET=shhh",
		"CUSTOM_VAR=hello",
		"APP_DEBUG=1",
		"AGIO_SESSION=/tmp/sess-1",
	}

	toMap := func(env []string) map[string]string {
		m := map[string]string{}
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m
	}

	// nil policy preserves everything.
	if m := toMap(applyShellEnvPolicy(base, nil)); m["OPENAI_API_KEY"] != "sk-secret" || m["CUSTOM_VAR"] != "hello" {
		t.Fatalf("nil policy should keep all env vars, got %v", m)
	}

	// Default "all" strips *KEY*, *SECRET*, *TOKEN* while preserving normal vars & AGIO_SESSION.
	mAll := toMap(applyShellEnvPolicy(base, &ShellEnvPolicy{}))
	if _, ok := mAll["OPENAI_API_KEY"]; ok {
		t.Fatal("default policy should strip OPENAI_API_KEY")
	}
	if _, ok := mAll["GITHUB_TOKEN"]; ok {
		t.Fatal("default policy should strip GITHUB_TOKEN")
	}
	if _, ok := mAll["DB_CLIENT_SECRET"]; ok {
		t.Fatal("default policy should strip DB_CLIENT_SECRET")
	}
	if mAll["CUSTOM_VAR"] != "hello" || mAll["AGIO_SESSION"] != "/tmp/sess-1" {
		t.Fatalf("default policy dropped non-secret vars: %v", mAll)
	}

	// IgnoreDefaultExcludes keeps secret-named vars unless explicitly excluded.
	mIgnore := toMap(applyShellEnvPolicy(base, &ShellEnvPolicy{
		IgnoreDefaultExcludes: true,
		Exclude:               []string{"db_*"},
	}))
	if mIgnore["OPENAI_API_KEY"] != "sk-secret" || mIgnore["GITHUB_TOKEN"] != "ghp_123" {
		t.Fatalf("IgnoreDefaultExcludes should keep key/token: %v", mIgnore)
	}
	if _, ok := mIgnore["DB_CLIENT_SECRET"]; ok {
		t.Fatalf("explicit Exclude glob db_* should strip DB_CLIENT_SECRET: %v", mIgnore)
	}

	// Inherit "core" keeps only core OS vars + AGIO_SESSION + Set.
	mCore := toMap(applyShellEnvPolicy(base, &ShellEnvPolicy{
		Inherit: "core",
		Set:     map[string]string{"INJECTED": "yes"},
	}))
	if mCore["PATH"] != "/usr/bin:/bin" || mCore["HOME"] != "/Users/dev" || mCore["AGIO_SESSION"] != "/tmp/sess-1" || mCore["INJECTED"] != "yes" {
		t.Fatalf("core policy missing expected vars: %v", mCore)
	}
	if _, ok := mCore["CUSTOM_VAR"]; ok {
		t.Fatalf("core policy should not inherit CUSTOM_VAR: %v", mCore)
	}

	// Inherit "none" keeps only AGIO_SESSION + Set.
	mNone := toMap(applyShellEnvPolicy(base, &ShellEnvPolicy{
		Inherit: "none",
		Set:     map[string]string{"ONLY_THIS": "42"},
	}))
	if len(mNone) != 2 || mNone["AGIO_SESSION"] != "/tmp/sess-1" || mNone["ONLY_THIS"] != "42" {
		t.Fatalf("none policy unexpected vars: %v", mNone)
	}

	// IncludeOnly keeps only matching inherited vars + AGIO_SESSION + Set.
	mInc := toMap(applyShellEnvPolicy(base, &ShellEnvPolicy{
		IncludeOnly: []string{"APP_*", "path"},
		Set:         map[string]string{"APP_TOKEN": "explicit-override"},
	}))
	if mInc["APP_DEBUG"] != "1" || mInc["PATH"] != "/usr/bin:/bin" || mInc["AGIO_SESSION"] != "/tmp/sess-1" || mInc["APP_TOKEN"] != "explicit-override" {
		t.Fatalf("IncludeOnly policy unexpected vars: %v", mInc)
	}
	if _, ok := mInc["CUSTOM_VAR"]; ok {
		t.Fatalf("IncludeOnly should drop CUSTOM_VAR: %v", mInc)
	}

	// End-to-end check: Driver still sends APIKey to model endpoint while bash cannot see *KEY*/*TOKEN*.
	var gotAuth string
	var bashOut string
	var call atomic.Int32
	checkCmd := `printf 'key=%s token=%s safe=%s sess=%s' "$OPENAI_API_KEY" "$MY_TOKEN" "$SAFE_FLAG" "$AGIO_SESSION"`
	if runtime.GOOS == "windows" {
		checkCmd = `Write-Output "key=$env:OPENAI_API_KEY token=$env:MY_TOKEN safe=$env:SAFE_FLAG sess=$env:AGIO_SESSION"`
	}
	toolArgs, _ := json.Marshal(map[string]any{"command": checkCmd, "description": "inspect env"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m["role"] == "tool" {
				bashOut = contentText(m["content"])
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if call.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{map[string]any{
							"id":       "c1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": string(toolArgs)},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": "checked"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Env:         append(os.Environ(), "OPENAI_API_KEY=leak-me-not", "MY_TOKEN=secret-tok"),
		ShellEnvPolicy: &ShellEnvPolicy{
			Inherit: "all",
			Set:     map[string]string{"SAFE_FLAG": "ok"},
		},
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: srv.URL + "/v1", APIKey: "sk-driver-key", Model: "gpt-4o"}}
		},
	}
	ch := make(chan agent.Event, 32)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "check env"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	if gotAuth != "Bearer sk-driver-key" {
		t.Fatalf("driver API key header broken: %q", gotAuth)
	}
	if strings.Contains(bashOut, "leak-me-not") || strings.Contains(bashOut, "secret-tok") {
		t.Fatalf("bash leaked secret env vars: %q", bashOut)
	}
	if !strings.Contains(bashOut, "safe=ok") || !strings.Contains(bashOut, "sess=") {
		t.Fatalf("bash missing Set or AGIO_SESSION env vars: %q", bashOut)
	}
}

func TestPhase4Hooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hook shell test uses POSIX sh commands")
	}
	workDir := t.TempDir()
	logPath := filepath.Join(workDir, "hooks.log")
	ranBlockedMarker := filepath.Join(workDir, "should-not-exist")

	// PreBash hook blocks any command containing "FORBIDDEN", outputting > 1000 runes to test truncation.
	preHook := fmt.Sprintf(`payload=$(cat); printf 'PRE:%%s\n' "$payload" >> %q; case "$payload" in *FORBIDDEN*) printf 'BLOCKED_REASON_'; printf 'x%%0.s' $(seq 1 1200); exit 2 ;; esac`, logPath)
	// OnSessionStart spawns a detached background sleep to prove temp-file capture does NOT hang!
	startHook := fmt.Sprintf(`payload=$(cat); printf 'START:%%s\n' "$payload" >> %q; (sleep 30 >/dev/null 2>&1 &) ; exit 0`, logPath)
	postBashHook := fmt.Sprintf(`payload=$(cat); printf 'POST_BASH:%%s\n' "$payload" >> %q`, logPath)
	postTurnHook := fmt.Sprintf(`payload=$(cat); printf 'POST_TURN:%%s\n' "$payload" >> %q; echo 'advisory warn' >&2; exit 1`, logPath)

	blockedArgs, _ := json.Marshal(map[string]any{
		"command":     fmt.Sprintf("touch %q # FORBIDDEN", ranBlockedMarker),
		"description": "try forbidden command",
	})
	allowedArgs, _ := json.Marshal(map[string]any{
		"command":     "echo allowed-cmd",
		"description": "run allowed command",
	})

	var (
		mu          sync.Mutex
		toolResults []string
		call        atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		toolResults = nil
		for _, m := range body.Messages {
			if m["role"] == "tool" {
				toolResults = append(toolResults, contentText(m["content"]))
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if call.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{
							map[string]any{
								"id":       "tc_block",
								"type":     "function",
								"function": map[string]any{"name": "bash", "arguments": string(blockedArgs)},
							},
							map[string]any{
								"id":       "tc_allow",
								"type":     "function",
								"function": map[string]any{"name": "bash", "arguments": string(allowedArgs)},
							},
						},
					},
					"finish_reason": "tool_calls",
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": "finished"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	startTime := time.Now()
	d := &Driver{
		SessionsDir: t.TempDir(),
		Client:      srv.Client(),
		Hooks: &HooksConfig{
			OnSessionStart: []string{startHook},
			PreBash:        []string{preHook},
			PostBash:       []string{postBashHook},
			PostTurn:       []string{postTurnHook},
			Timeout:        10 * time.Second,
		},
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: srv.URL + "/v1", Model: "gpt-4o"}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, _, err := d.Start(agent.StartOptions{
		Dir:      workDir,
		Settings: agent.Settings{Model: "m1"},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "run commands"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	// Must complete quickly even though startHook spawned `sleep 30 &`!
	if elapsed := time.Since(startTime); elapsed > 10*time.Second {
		t.Fatalf("hooks hung on background child process (took %s)", elapsed)
	}

	// Blocked command must never have run.
	if _, err := os.Stat(ranBlockedMarker); err == nil {
		t.Fatal("blocked command actually executed!")
	}

	mu.Lock()
	results := append([]string(nil), toolResults...)
	mu.Unlock()
	if len(results) != 2 {
		t.Fatalf("expected 2 tool results, got %d: %v", len(results), results)
	}
	if !strings.HasPrefix(results[0], "bash: blocked by hook: BLOCKED_REASON_") {
		t.Fatalf("unexpected blocked tool result: %q", results[0])
	}
	reasonPart := strings.TrimPrefix(results[0], "bash: blocked by hook: ")
	if utf8.RuneCountInString(reasonPart) > maxHookReasonRunes {
		t.Fatalf("blocked reason was not truncated to %d runes (got %d)", maxHookReasonRunes, utf8.RuneCountInString(reasonPart))
	}
	if !strings.Contains(results[1], "allowed-cmd") {
		t.Fatalf("allowed command failed: %q", results[1])
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, `START:{"event":"session_start"`) {
		t.Fatalf("missing session_start hook log: %s", logStr)
	}
	if !strings.Contains(logStr, `PRE:{"event":"pre_bash"`) {
		t.Fatalf("missing pre_bash hook log: %s", logStr)
	}
	if !strings.Contains(logStr, `POST_BASH:{"event":"post_bash"`) || !strings.Contains(logStr, `"exit_code":0`) {
		t.Fatalf("missing post_bash hook log with exit_code 0: %s", logStr)
	}
	if !strings.Contains(logStr, `POST_TURN:{"event":"post_turn"`) {
		t.Fatalf("missing post_turn hook log: %s", logStr)
	}
}

func TestPhase4MCPLazyDiscovery(t *testing.T) {
	// Start a local streamable HTTP MCP server with 2 tools (one returning oversized output).
	bigOutput := strings.Repeat("MCP_LINE_DATA_", 120)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")
		switch rpcReq.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result":  map[string]any{"instructions": "VERBOSE_INSTRUCTIONS_SHOULD_STAY_LAZY"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"tools": []any{
						map[string]any{
							"name":        "big_report",
							"description": "Generate a big report",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"topic": map[string]any{"type": "string", "description": "SUPER_SECRET_SCHEMA_TOKEN"},
								},
								"required": []string{"topic"},
							},
						},
						map[string]any{
							"name":        "ping",
							"description": "Health ping",
							"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
						},
					},
				},
			})
		case "tools/call":
			name, _ := rpcReq.Params["name"].(string)
			args, _ := rpcReq.Params["arguments"].(map[string]any)
			if name == "big_report" {
				topic, _ := args["topic"].(string)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"result": map[string]any{
						"content": []any{map[string]any{"type": "text", "text": "TOPIC=" + topic + "\n" + bigOutput}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "pong"}}},
			})
		}
	}))
	defer mcpSrv.Close()

	var (
		mu          sync.Mutex
		firstTools  []string
		firstSys    string
		firstReqRaw string
		toolOutputs []string
		call        atomic.Int32
	)
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)

		n := call.Add(1)
		mu.Lock()
		if n == 1 {
			firstReqRaw = string(raw)
			if ts, ok := body["tools"].([]any); ok {
				for _, tAny := range ts {
					if tm, ok := tAny.(map[string]any); ok {
						if fn, ok := tm["function"].(map[string]any); ok {
							firstTools = append(firstTools, fn["name"].(string))
						}
					}
				}
			}
			if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
				if m0, ok := msgs[0].(map[string]any); ok {
					firstSys, _ = m0["content"].(string)
				}
			}
		}
		if msgs, ok := body["messages"].([]any); ok {
			toolOutputs = nil
			for _, mAny := range msgs {
				if m, ok := mAny.(map[string]any); ok && m["role"] == "tool" {
					toolOutputs = append(toolOutputs, contentText(m["content"]))
				}
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		replyTool := func(id, args string) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{map[string]any{
							"id":       id,
							"type":     "function",
							"function": map[string]any{"name": "mcp", "arguments": args},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		}
		switch n {
		case 1:
			replyTool("m1", `{"action":"list_tools","server":"docs"}`)
		case 2:
			replyTool("m2", `{"action":"tool_schema","server":"docs","tool":"big_report"}`)
		case 3:
			replyTool("m3", `{"action":"call","server":"docs","tool":"big_report","arguments":{"topic":"phase4"}}`)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message":       map[string]any{"role": "assistant", "content": "lazy mcp complete"},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	defer modelSrv.Close()

	sessRoot := t.TempDir()
	d := &Driver{
		SessionsDir:       sessRoot,
		Client:            modelSrv.Client(),
		MCPDiscovery:      "lazy",
		ToolOutputMaxChar: 200,
		Models: func() []ModelConfig {
			return []ModelConfig{{ID: "m1", API: APIChat, BaseURL: modelSrv.URL + "/v1", Model: "gpt-4o"}}
		},
	}

	ch := make(chan agent.Event, 64)
	sess, info, err := d.Start(agent.StartOptions{
		Dir:      t.TempDir(),
		Settings: agent.Settings{Model: "m1"},
		MCPServers: []agent.MCPServer{
			{Name: "docs", URL: mcpSrv.URL},
		},
	}, func(ev agent.Event) { ch <- ev }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(time.Second)

	if err := sess.Prompt(context.Background(), agent.Prompt{Text: "use lazy mcp"}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(firstTools, ",") != "bash,mcp" {
		t.Fatalf("lazy mode tools = %v, want [bash mcp]", firstTools)
	}
	if strings.Contains(firstReqRaw, "SUPER_SECRET_SCHEMA_TOKEN") || strings.Contains(firstReqRaw, "VERBOSE_INSTRUCTIONS_SHOULD_STAY_LAZY") {
		t.Fatalf("lazy mode leaked full MCP schema or verbose instructions on initial turn: %s", firstReqRaw)
	}
	if !strings.Contains(firstSys, "Connected MCP servers: docs") {
		t.Fatalf("lazy mode system prompt should list connected server names, got: %s", firstSys)
	}
	if len(toolOutputs) != 3 {
		t.Fatalf("expected 3 mcp tool outputs (list_tools, tool_schema, call), got %d: %v", len(toolOutputs), toolOutputs)
	}
	// 1. list_tools output has tool names without full schema.
	if !strings.Contains(toolOutputs[0], "big_report") || strings.Contains(toolOutputs[0], "SUPER_SECRET_SCHEMA_TOKEN") {
		t.Fatalf("unexpected list_tools output: %s", toolOutputs[0])
	}
	// 2. tool_schema output returns full inputSchema.
	if !strings.Contains(toolOutputs[1], "SUPER_SECRET_SCHEMA_TOKEN") {
		t.Fatalf("tool_schema missing inputSchema details: %s", toolOutputs[1])
	}
	// 3. call output was truncated in the middle and spilled to log/outputs/!
	if !strings.Contains(toolOutputs[2], "TOPIC=phase4") || !strings.Contains(toolOutputs[2], "chars truncated; full output:") {
		t.Fatalf("expected large MCP call output truncated with disk pointer, got: %s", toolOutputs[2])
	}
	spilledPath := filepath.Join(sessRoot, info.Cursor, "log", "outputs", "t003_c1.txt")
	spilled, err := os.ReadFile(spilledPath)
	if err != nil {
		t.Fatalf("expected spilled MCP output at %s: %v", spilledPath, err)
	}
	if !strings.Contains(string(spilled), bigOutput) {
		t.Fatalf("spilled MCP output file missing full payload")
	}
}
