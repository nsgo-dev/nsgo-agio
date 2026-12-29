package usage

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type fileSnap struct {
	mode    fs.FileMode
	size    int64
	modNano int64
	sha256  string
}

func snapshotDir(t *testing.T, root string) map[string]fileSnap {
	t.Helper()
	out := make(map[string]fileSnap)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		snap := fileSnap{
			mode:    info.Mode(),
			size:    info.Size(),
			modNano: info.ModTime().UnixNano(),
		}
		if !d.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			snap.sha256 = hex.EncodeToString(sum[:])
		}
		out[rel] = snap
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDiscoverAllToolsAndImmutability(t *testing.T) {
	home := t.TempDir()
	builtinDir := filepath.Join(home, "builtin-sessions")

	// Claude main + subagent
	claudeMain := filepath.Join(home, ".claude", "projects", "proj-a", "sess-1.jsonl")
	claudeSub := filepath.Join(home, ".claude", "projects", "proj-a", "sess-1", "subagents", "agent-sub1.jsonl")
	writeFixture(t, claudeMain, `{"type":"user","timestamp":"2026-05-01T10:00:00Z","message":{"content":"hello"}}`+"\n")
	writeFixture(t, claudeSub, `{"type":"assistant","isSidechain":true,"timestamp":"2026-05-01T10:00:05Z","message":{"id":"m1","model":"claude-haiku-4-5","usage":{"input_tokens":100,"output_tokens":20}}}`+"\n")

	// Codex rollout
	codexRollout := filepath.Join(home, ".codex", "sessions", "2026", "05", "01", "rollout-2026-05-01T10-00-00-01968a1b-2c3d-7e4f-8a9b-0c1d2e3f4a5b.jsonl")
	writeFixture(t, codexRollout, `{"timestamp":"2026-05-01T10:00:00Z","type":"session_meta","payload":{"id":"01968a1b-2c3d-7e4f-8a9b-0c1d2e3f4a5b","cwd":"/repo"}}`+"\n")

	// Antigravity: conv-full prefers non-empty transcript_full.jsonl; conv-fallback falls back to transcript.jsonl when full is empty or missing.
	agFull := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-full", ".system_generated", "logs", "transcript_full.jsonl")
	agFullCompact := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-full", ".system_generated", "logs", "transcript.jsonl")
	writeFixture(t, agFull, `{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-05-01T10:00:00Z","content":"full"}`+"\n")
	writeFixture(t, agFullCompact, `{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-05-01T10:00:00Z","content":"compact"}`+"\n")

	agEmptyFull := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-fallback", ".system_generated", "logs", "transcript_full.jsonl")
	agFallback := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-fallback", ".system_generated", "logs", "transcript.jsonl")
	writeFixture(t, agEmptyFull, "")
	writeFixture(t, agFallback, `{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-05-01T10:00:00Z","content":"fallback"}`+"\n")

	// Built-in journal + .state/meta.json
	biJournal := filepath.Join(builtinDir, "cur-1", "journal.jsonl")
	biMeta := filepath.Join(builtinDir, "cur-1", ".state", "meta.json")
	writeFixture(t, biJournal, `{"type":1,"text":"hi","time":"2026-05-01T10:00:00Z"}`+"\n")
	writeFixture(t, biMeta, `{"cache_write_tokens":50,"cost_usd":0.12,"has_cost":true,"start_time":1777629600}`+"\n")

	before := snapshotDir(t, home)

	files, err := Discover(DiscoverOptions{
		Home:               home,
		BuiltinSessionsDir: builtinDir,
	})
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(files) != 6 {
		t.Fatalf("got %d files, want 6: %+v", len(files), files)
	}

	byKey := make(map[string]SessionFile, len(files))
	for _, f := range files {
		byKey[string(f.Tool)+":"+f.SessionID] = f
		if _, err := ParseSession(f); err != nil {
			t.Fatalf("ParseSession(%+v) error: %v", f, err)
		}
	}

	// Verify Claude main and subagent linkage.
	if f, ok := byKey["claude:sess-1"]; !ok || f.ParentSessionID != "" || f.Path != claudeMain {
		t.Fatalf("claude main = %+v", f)
	}
	if f, ok := byKey["claude:sess-1/subagents/agent-sub1"]; !ok || f.ParentSessionID != "sess-1" || f.Path != claudeSub {
		t.Fatalf("claude subagent = %+v", f)
	}

	// Verify Codex UUID extraction.
	if f, ok := byKey["codex:01968a1b-2c3d-7e4f-8a9b-0c1d2e3f4a5b"]; !ok || f.Path != codexRollout {
		t.Fatalf("codex = %+v", f)
	}

	// Verify Antigravity transcript_full preference vs fallback.
	if f, ok := byKey["antigravity:conv-full"]; !ok || f.Path != agFull {
		t.Fatalf("antigravity full = %+v", f)
	}
	if f, ok := byKey["antigravity:conv-fallback"]; !ok || f.Path != agFallback {
		t.Fatalf("antigravity fallback = %+v", f)
	}

	// Verify Built-in folds meta.json size and mtime into fingerprint.
	biFile, ok := byKey["builtin:cur-1"]
	if !ok || biFile.Path != biJournal || biFile.MetaPath != biMeta {
		t.Fatalf("builtin = %+v", biFile)
	}
	ji, _ := os.Stat(biJournal)
	mi, _ := os.Stat(biMeta)
	if biFile.Size != ji.Size()+mi.Size() {
		t.Fatalf("builtin folded size = %d, want %d", biFile.Size, ji.Size()+mi.Size())
	}

	// Verify source directory immutability after Discover + ParseSession.
	after := snapshotDir(t, home)
	if len(before) != len(after) {
		t.Fatalf("directory entry count changed: before=%d after=%d", len(before), len(after))
	}
	for rel, b := range before {
		a, ok := after[rel]
		if !ok || a != b {
			t.Fatalf("file %q mutated: before=%+v after=%+v", rel, b, a)
		}
	}

	// Verify env overrides (CLAUDE_CONFIG_DIR, CODEX_HOME) and Tools filter.
	customClaude := filepath.Join(home, "custom-claude")
	customCodex := filepath.Join(home, "custom-codex")
	writeFixture(t, filepath.Join(customClaude, "projects", "p", "c-env.jsonl"), `{"type":"user","message":{"content":"x"}}`+"\n")
	writeFixture(t, filepath.Join(customCodex, "sessions", "2026", "05", "02", "rollout-custom-stem.jsonl"), `{"type":"session_meta","payload":{}}`+"\n")

	envFiles, err := Discover(DiscoverOptions{
		Home:  home,
		Env:   []string{"CLAUDE_CONFIG_DIR=" + customClaude, "CODEX_HOME=" + customCodex},
		Tools: []agent.Tool{agent.Claude, agent.Codex},
	})
	if err != nil {
		t.Fatalf("Discover with env overrides error: %v", err)
	}
	if len(envFiles) != 2 {
		t.Fatalf("env override files = %+v, want 2", envFiles)
	}
	if envFiles[0].Tool != agent.Claude || envFiles[0].SessionID != "c-env" {
		t.Fatalf("unexpected claude env file: %+v", envFiles[0])
	}
	if envFiles[1].Tool != agent.Codex || envFiles[1].SessionID != "custom-stem" {
		t.Fatalf("unexpected codex env file: %+v", envFiles[1])
	}
}

func TestParseClaudeStreamingDedupGatewayIterationsAndCostState(t *testing.T) {
	lines := strings.Join([]string{
		// Meta message should not set Title or TurnCount.
		`{"type":"user","isMeta":true,"uuid":"u0","cwd":"/work/app","timestamp":"2026-05-01T10:00:00Z","message":{"content":"system meta"}}`,
		// First real user message.
		`{"type":"user","uuid":"u1","cwd":"/work/app","timestamp":"2026-05-01T10:00:01Z","message":{"content":"Fix the race condition\nwith extra details"}}`,
		// Streaming assistant snapshots with same message.id: must deduplicate keeping the LAST snapshot.
		`{"type":"assistant","uuid":"a1-1","requestId":"req-1","timestamp":"2026-05-01T10:00:02Z","message":{"id":"msg_01","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":10}}}`,
		`{"type":"assistant","uuid":"a1-2","requestId":"req-1","timestamp":"2026-05-01T10:00:04Z","message":{"id":"msg_01","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":250}}}`,
		// Pure tool_result user line: should not increment TurnCount.
		`{"type":"user","uuid":"u-tr","timestamp":"2026-05-01T10:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`,
		// Second call via gateway model ID, falling back to requestId deduplication, with iterations already summed in top-level usage.
		`{"type":"assistant","uuid":"a2-1","requestId":"req-2","timestamp":"2026-05-01T10:00:06Z","message":{"model":"claude-everyapi-gpt-5.4-f1281652","usage":{"input_tokens":2000,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0,"output_tokens":100,"iterations":[{"input_tokens":1200,"cache_read_input_tokens":600,"output_tokens":40},{"input_tokens":800,"cache_read_input_tokens":400,"output_tokens":60}]}}}`,
		`{"type":"assistant","uuid":"a2-2","requestId":"req-2","timestamp":"2026-05-01T10:00:08Z","message":{"model":"claude-everyapi-gpt-5.4-f1281652","usage":{"input_tokens":2000,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0,"output_tokens":300,"iterations":[{"input_tokens":1200,"cache_read_input_tokens":600,"output_tokens":100},{"input_tokens":800,"cache_read_input_tokens":400,"output_tokens":200}]}}}`,
		// Third call where top-level usage omits earlier iteration (sum > top-level -> use iteration sum).
		`{"type":"assistant","uuid":"a3","timestamp":"2026-05-01T10:00:10Z","message":{"id":"msg_03","model":"claude-sonnet-4-6","usage":{"input_tokens":300,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":50,"iterations":[{"input_tokens":500,"cache_read_input_tokens":100,"cache_creation_input_tokens":50,"output_tokens":40},{"input_tokens":300,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":50}]}}}`,
	}, "\n") + "\n"

	sess, err := Parse(agent.Claude, strings.NewReader(lines))
	if err != nil {
		t.Fatalf("Parse(Claude) error: %v", err)
	}
	if sess.Workspace != "/work/app" {
		t.Fatalf("Workspace = %q, want /work/app", sess.Workspace)
	}
	if sess.Title != "Fix the race condition" {
		t.Fatalf("Title = %q, want %q", sess.Title, "Fix the race condition")
	}
	if sess.TurnCount != 1 {
		t.Fatalf("TurnCount = %d, want 1", sess.TurnCount)
	}
	if sess.PrimaryModel != "claude-sonnet-4-6" {
		t.Fatalf("PrimaryModel = %q, want claude-sonnet-4-6", sess.PrimaryModel)
	}
	if sess.Gateway != "everyapi" {
		t.Fatalf("Gateway = %q, want everyapi", sess.Gateway)
	}
	if len(sess.Calls) != 3 {
		t.Fatalf("len(Calls) = %d, want 3: %+v", len(sess.Calls), sess.Calls)
	}

	// Call 1: deduped to output=250.
	c1 := sess.Calls[0]
	if c1.Seq != 1 || c1.UncachedInput != 1000 || c1.CacheRead != 4000 || c1.CacheWrite != 500 || c1.Output != 250 || c1.Gateway != "" {
		t.Fatalf("call 1 = %+v", c1)
	}
	// Call 2: gateway detected, iterations NOT double-counted.
	c2 := sess.Calls[1]
	if c2.Seq != 2 || c2.UncachedInput != 2000 || c2.CacheRead != 1000 || c2.Output != 300 || c2.Gateway != "everyapi" || c2.CostSource != CostSourceEstimated {
		t.Fatalf("call 2 = %+v", c2)
	}
	// Call 3: iteration sum used because top-level omitted iteration 1.
	c3 := sess.Calls[2]
	if c3.Seq != 3 || c3.UncachedInput != 800 || c3.CacheRead != 100 || c3.CacheWrite != 50 || c3.Output != 90 {
		t.Fatalf("call 3 = %+v", c3)
	}

	if sess.UncachedInput != 3800 || sess.CacheRead != 5100 || sess.CacheWrite != 550 || sess.Output != 640 {
		t.Fatalf("aggregated tokens = (%d,%d,%d,%d)", sess.UncachedInput, sess.CacheRead, sess.CacheWrite, sess.Output)
	}
	if sess.CostSource != CostSourceEstimated || sess.CostUSD <= 0 {
		t.Fatalf("cost = (%v, %s), want positive estimated", sess.CostUSD, sess.CostSource)
	}

	// Now test authoritative cost-state reconciliation.
	withCostState := lines + `{"type":"cost-state","timestamp":"2026-05-01T10:00:12Z","totalCostUSD":0.75}` + "\n"
	sessReported, err := Parse(agent.Claude, strings.NewReader(withCostState))
	if err != nil {
		t.Fatalf("Parse(Claude with cost-state) error: %v", err)
	}
	if sessReported.CostSource != CostSourceReported || math.Abs(sessReported.CostUSD-0.75) > 1e-9 {
		t.Fatalf("reported cost = (%v, %s), want (0.75, reported)", sessReported.CostUSD, sessReported.CostSource)
	}
	var sumCalls float64
	for _, c := range sessReported.Calls {
		sumCalls += c.CostUSD
		if c.CostSource != CostSourceReported {
			t.Fatalf("call cost source = %s, want reported", c.CostSource)
		}
	}
	if math.Abs(sumCalls-0.75) > 1e-9 {
		t.Fatalf("sum of reconciled call costs = %.9f, want 0.75", sumCalls)
	}
}

func TestParseClaudeSubagentPreservesSessionAndParentID(t *testing.T) {
	home := t.TempDir()
	subPath := filepath.Join(home, ".claude", "projects", "p1", "parent-uuid", "subagents", "agent-a1.jsonl")
	// Real Claude subagent files contain sessionId set to parent-uuid and isSidechain: true.
	writeFixture(t, subPath, strings.Join([]string{
		`{"type":"user","sessionId":"parent-uuid","isSidechain":true,"uuid":"u1","timestamp":"2026-05-01T11:00:00Z","message":{"content":"Inspect tests"}}`,
		`{"type":"assistant","sessionId":"parent-uuid","isSidechain":true,"uuid":"a1","timestamp":"2026-05-01T11:00:02Z","message":{"id":"msg_sub1","model":"claude-haiku-4-5","usage":{"input_tokens":500,"cache_read_input_tokens":200,"output_tokens":100}}}`,
	}, "\n")+"\n")

	files, err := Discover(DiscoverOptions{Home: home, Tools: []agent.Tool{agent.Claude}})
	if err != nil || len(files) != 1 {
		t.Fatalf("Discover = (%+v, %v)", files, err)
	}
	sess, err := ParseSession(files[0])
	if err != nil {
		t.Fatalf("ParseSession error: %v", err)
	}
	if sess.SessionID != "parent-uuid/subagents/agent-a1" || sess.ParentSessionID != "parent-uuid" {
		t.Fatalf("subagent IDs = (%q, parent=%q)", sess.SessionID, sess.ParentSessionID)
	}
	if sess.UncachedInput != 500 || sess.CacheRead != 200 || sess.Output != 100 || sess.TurnCount != 1 {
		t.Fatalf("subagent parsed = %+v", sess)
	}
}

func TestParseCodexCacheSubtractionAndNoDoubleCounting(t *testing.T) {
	home := t.TempDir()
	rolloutPath := filepath.Join(home, ".codex", "sessions", "2026", "05", "01", "rollout-2026-05-01T10-00-00-fallback-id.jsonl")
	content := strings.Join([]string{
		`{"timestamp":"2026-05-01T10:00:00Z","type":"session_meta","payload":{"id":"codex-real-id","cwd":"/src/project","model_provider":"everyapi","timestamp":"2026-05-01T09:59:59Z"}}`,
		`{"timestamp":"2026-05-01T10:00:01Z","type":"turn_context","payload":{"model":"gpt-5.4","cwd":"/src/project"}}`,
		// Meta context should be ignored for Title/TurnCount.
		`{"timestamp":"2026-05-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>os=mac</environment_context>"}]}}`,
		// Turn 1 user prompt.
		`{"timestamp":"2026-05-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Implement usage parser"}]}}`,
		// Turn 1 has BOTH token_usage_record (duplicated by response_id) AND event_msg token_count -> must prefer token_usage_record and NOT double-count!
		`{"timestamp":"2026-05-01T10:00:03Z","type":"token_usage_record","payload":{"response_id":"resp_1","model":"gpt-5.4","usage":{"input_tokens":10000,"cached_input_tokens":7500,"cache_write_input_tokens":500,"output_tokens":400,"reasoning_output_tokens":150}}}`,
		`{"timestamp":"2026-05-01T10:00:04Z","type":"token_usage_record","payload":{"response_id":"resp_1","model":"gpt-5.4","usage":{"input_tokens":10000,"cached_input_tokens":7500,"cache_write_input_tokens":500,"output_tokens":600,"reasoning_output_tokens":200}}}`,
		`{"timestamp":"2026-05-01T10:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10000,"cached_input_tokens":7500,"output_tokens":600,"reasoning_output_tokens":200},"last_token_usage":{"input_tokens":10000,"cached_input_tokens":7500,"output_tokens":600,"reasoning_output_tokens":200}}}}`,
		// Turn 2 has ONLY event_msg token_count (with a duplicate snapshot of identical total_token_usage and a null info event) -> must fall back cleanly without duplicating!
		`{"timestamp":"2026-05-01T10:01:00Z","type":"turn_context","payload":{"model":"gpt-5.4-codex","cwd":"/src/project"}}`,
		`{"timestamp":"2026-05-01T10:01:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Add tests too"}]}}`,
		`{"timestamp":"2026-05-01T10:01:02Z","type":"event_msg","payload":{"type":"token_count","info":null}}`,
		`{"timestamp":"2026-05-01T10:01:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15000,"cached_input_tokens":11500,"output_tokens":900,"reasoning_output_tokens":300},"last_token_usage":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":300,"reasoning_output_tokens":100}}}}`,
		`{"timestamp":"2026-05-01T10:01:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15000,"cached_input_tokens":11500,"output_tokens":900,"reasoning_output_tokens":300},"last_token_usage":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":300,"reasoning_output_tokens":100}}}}`,
	}, "\n") + "\n"
	writeFixture(t, rolloutPath, content)

	files, err := Discover(DiscoverOptions{Home: home, Tools: []agent.Tool{agent.Codex}})
	if err != nil || len(files) != 1 {
		t.Fatalf("Discover(Codex) = (%+v, %v)", files, err)
	}
	sess, err := ParseSession(files[0])
	if err != nil {
		t.Fatalf("ParseSession(Codex) error: %v", err)
	}
	if sess.SessionID != "codex-real-id" {
		t.Fatalf("SessionID = %q, want codex-real-id", sess.SessionID)
	}
	if sess.Workspace != "/src/project" || sess.Gateway != "everyapi" {
		t.Fatalf("Workspace=%q Gateway=%q", sess.Workspace, sess.Gateway)
	}
	if sess.Title != "Implement usage parser" || sess.TurnCount != 2 {
		t.Fatalf("Title=%q TurnCount=%d", sess.Title, sess.TurnCount)
	}
	if len(sess.Calls) != 2 {
		t.Fatalf("len(Calls) = %d, want 2: %+v", len(sess.Calls), sess.Calls)
	}

	// Call 1 (from deduped token_usage_record): 10000 - 7500 - 500 = 2000 uncached.
	c1 := sess.Calls[0]
	if c1.Model != "gpt-5.4" || c1.UncachedInput != 2000 || c1.CacheRead != 7500 || c1.CacheWrite != 500 || c1.Output != 600 || c1.Reasoning != 200 || c1.Gateway != "everyapi" {
		t.Fatalf("call 1 = %+v", c1)
	}
	// Call 2 (from fallback token_count, deduped against repeated total_token_usage): 5000 - 4000 = 1000 uncached.
	c2 := sess.Calls[1]
	if c2.Model != "gpt-5.4-codex" || c2.UncachedInput != 1000 || c2.CacheRead != 4000 || c2.CacheWrite != 0 || c2.Output != 300 || c2.Reasoning != 100 {
		t.Fatalf("call 2 = %+v", c2)
	}
	if sess.UncachedInput != 3000 || sess.CacheRead != 11500 || sess.CacheWrite != 500 || sess.Output != 900 || sess.Reasoning != 300 {
		t.Fatalf("session totals = %+v", sess)
	}
	if sess.CostSource != CostSourceEstimated || sess.CostUSD <= 0 {
		t.Fatalf("cost = (%v, %s)", sess.CostUSD, sess.CostSource)
	}

	// Default openai model_provider must leave Gateway empty.
	directSess, err := Parse(agent.Codex, strings.NewReader(`{"timestamp":"2026-05-01T10:00:00Z","type":"session_meta","payload":{"id":"s1","model_provider":"openai"}}`+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if directSess.Gateway != "" {
		t.Fatalf("openai provider Gateway = %q, want empty", directSess.Gateway)
	}
}

func TestParseAntigravity(t *testing.T) {
	hugeOutput := strings.Repeat("x", 2*1024*1024) // 2 MiB GENERIC tool output line
	lines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-05-01T12:00:00Z","content":"<USER_REQUEST>\nRefactor parser\n</USER_REQUEST>"}`,
		// Case 1: input_tokens >= cache_read_tokens -> UncachedInput = input_tokens - cache_read_tokens.
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-05-01T12:00:05Z","model":"gemini-2.5-pro","input_tokens":20000,"cache_read_tokens":15000,"output_tokens":800}`,
		// Giant GENERIC line (source: MODEL, type: GENERIC) must be streamed cleanly and ignored as a model call.
		`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-05-01T12:00:06Z","content":"` + hugeOutput + `"}`,
		// Case 2: input_tokens < cache_read_tokens -> UncachedInput = input_tokens.
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-05-01T12:00:10Z","model":"gemini-4-neon-high","input_tokens":12000,"cache_read_tokens":18000,"output_tokens":500}`,
	}, "\n") + "\n"

	sess, err := Parse(agent.Antigravity, strings.NewReader(lines))
	if err != nil {
		t.Fatalf("Parse(Antigravity) error: %v", err)
	}
	if sess.Title != "Refactor parser" || sess.TurnCount != 1 {
		t.Fatalf("Title=%q TurnCount=%d", sess.Title, sess.TurnCount)
	}
	if len(sess.Calls) != 2 {
		t.Fatalf("len(Calls) = %d, want 2", len(sess.Calls))
	}
	if sess.Calls[0].UncachedInput != 5000 || sess.Calls[0].CacheRead != 15000 || sess.Calls[0].Output != 800 || sess.Calls[0].CostSource != CostSourceEstimated {
		t.Fatalf("call 0 = %+v", sess.Calls[0])
	}
	if sess.Calls[1].UncachedInput != 12000 || sess.Calls[1].CacheRead != 18000 || sess.Calls[1].Output != 500 || sess.Calls[1].CostSource != CostSourceEstimated {
		t.Fatalf("call 1 = %+v", sess.Calls[1])
	}
	if sess.UncachedInput != 17000 || sess.CacheRead != 33000 || sess.Output != 1300 {
		t.Fatalf("totals = (%d, %d, %d)", sess.UncachedInput, sess.CacheRead, sess.Output)
	}
}

func TestParseBuiltinJournalAndMetaReconciliation(t *testing.T) {
	t.Run("reported cost with meta cache write and start time", func(t *testing.T) {
		root := t.TempDir()
		journal := filepath.Join(root, "s1", "journal.jsonl")
		meta := filepath.Join(root, "s1", ".state", "meta.json")
		// Mix numeric agent.EventType (real builtin output) and string event types.
		writeFixture(t, journal, strings.Join([]string{
			`{"type":1,"text":"Audit build script","time":"2026-05-01T10:00:05Z"}`,
			`{"type":9,"tokens":1000,"window":200000,"input":1000,"cached":400,"output":120,"cost":0.05,"time":"2026-05-01T10:00:08Z"}`,
			`{"type":"user_message","text":"Follow up","time":"2026-05-01T10:00:15Z"}`,
			`{"type":"usage","input":2000,"cached":1000,"output":200,"cost":0.08,"time":"2026-05-01T10:00:20Z"}`,
		}, "\n")+"\n")
		// Meta records 300 cache_write_tokens, earlier start_time, and extra auxiliary summary cost totaling 0.15.
		startUnix := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC).Unix()
		writeFixture(t, meta, `{"input_tokens":3000,"cached_tokens":1400,"cache_write_tokens":300,"output_tokens":320,"cost_usd":0.15,"has_cost":true,"start_time":`+
			strconvFormatInt(startUnix)+`}`+"\n")

		files, err := Discover(DiscoverOptions{BuiltinSessionsDir: root, Tools: []agent.Tool{agent.Builtin}})
		if err != nil || len(files) != 1 {
			t.Fatalf("Discover(Builtin) = (%+v, %v)", files, err)
		}
		sess, err := ParseSession(files[0])
		if err != nil {
			t.Fatalf("ParseSession(Builtin) error: %v", err)
		}
		if sess.Title != "Audit build script" || sess.TurnCount != 2 {
			t.Fatalf("Title=%q TurnCount=%d", sess.Title, sess.TurnCount)
		}
		if !sess.StartedAt.Equal(time.Unix(startUnix, 0).UTC()) {
			t.Fatalf("StartedAt = %v, want %v", sess.StartedAt, time.Unix(startUnix, 0).UTC())
		}
		// UncachedInput before meta cache_write = (1000-400) + (2000-1000) = 1600; minus 300 cache_write = 1300.
		if sess.UncachedInput != 1300 || sess.CacheRead != 1400 || sess.CacheWrite != 300 || sess.Output != 320 {
			t.Fatalf("tokens = (%d, %d, %d, %d)", sess.UncachedInput, sess.CacheRead, sess.CacheWrite, sess.Output)
		}
		if sess.CostSource != CostSourceReported || math.Abs(sess.CostUSD-0.15) > 1e-9 {
			t.Fatalf("cost = (%v, %s), want (0.15, reported)", sess.CostUSD, sess.CostSource)
		}
	})

	t.Run("free model vs unpriced model", func(t *testing.T) {
		root := t.TempDir()
		// Free model: Cost=0, Unpriced=false, meta.HasCost=true -> reported ($0) even for a catalog model.
		writeFixture(t, filepath.Join(root, "free", "journal.jsonl"), `{"type":9,"input":500,"cached":100,"output":50,"cost":0,"unpriced":false,"model":"gpt-4.1","provider":"Local","time":"2026-05-01T10:00:01Z"}`+"\n")
		writeFixture(t, filepath.Join(root, "free", ".state", "meta.json"), `{"dir":"/work/free","model":"gpt-4.1","provider":"Local","cost_usd":0,"has_cost":true}`+"\n")
		// Unpriced unknown model: Cost=0, Unpriced=true, meta.HasCost=false -> unpriced.
		writeFixture(t, filepath.Join(root, "unpriced", "journal.jsonl"), `{"type":9,"input":500,"cached":0,"output":50,"cost":0,"unpriced":true,"model":"custom-private-llm","provider":"Local","time":"2026-05-01T10:00:01Z"}`+"\n")
		writeFixture(t, filepath.Join(root, "unpriced", ".state", "meta.json"), `{"dir":"/work/unpriced","model":"custom-private-llm","provider":"Local","cost_usd":0,"has_cost":false}`+"\n")

		files, err := Discover(DiscoverOptions{BuiltinSessionsDir: root, Tools: []agent.Tool{agent.Builtin}})
		if err != nil || len(files) != 2 {
			t.Fatalf("Discover = (%+v, %v)", files, err)
		}
		for _, f := range files {
			sess, err := ParseSession(f)
			if err != nil {
				t.Fatal(err)
			}
			switch f.SessionID {
			case "free":
				if sess.CostSource != CostSourceReported || sess.CostUSD != 0 {
					t.Fatalf("free session = (%v, %s), want (0, reported)", sess.CostUSD, sess.CostSource)
				}
				if sess.Workspace != "/work/free" || sess.PrimaryModel != "gpt-4.1" || sess.Gateway != "Local" {
					t.Fatalf("free metadata = (ws=%q model=%q gw=%q)", sess.Workspace, sess.PrimaryModel, sess.Gateway)
				}
			case "unpriced":
				if sess.CostSource != CostSourceUnpriced || sess.CostUSD != 0 {
					t.Fatalf("unpriced session = (%v, %s), want (0, unpriced)", sess.CostUSD, sess.CostSource)
				}
				if sess.Workspace != "/work/unpriced" || sess.PrimaryModel != "custom-private-llm" || sess.Gateway != "Local" {
					t.Fatalf("unpriced metadata = (ws=%q model=%q gw=%q)", sess.Workspace, sess.PrimaryModel, sess.Gateway)
				}
			}
		}
	})

	t.Run("model provider workspace extraction and meta fallback with cost estimation", func(t *testing.T) {
		root := t.TempDir()
		journal := filepath.Join(root, "s-meta", "journal.jsonl")
		meta := filepath.Join(root, "s-meta", ".state", "meta.json")
		// Call 1 carries explicit model/provider on journal line; Call 2 omits them (older format)
		// and inherits from meta.json. Neither has reported cost and HasCost is false -> estimate via EstimateCostUSD.
		writeFixture(t, journal, strings.Join([]string{
			`{"type":1,"text":"Analyze metrics","time":"2026-05-01T11:00:00Z"}`,
			`{"type":9,"input":100000,"cached":50000,"output":10000,"model":"deepseek-reasoner","provider":"EveryAPI","time":"2026-05-01T11:00:05Z"}`,
			`{"type":9,"input":200000,"cached":100000,"output":20000,"time":"2026-05-01T11:00:10Z"}`,
		}, "\n")+"\n")
		writeFixture(t, meta, `{"dir":"/work/repo","model":"deepseek-chat","provider":"DeepSeek","has_cost":false,"start_time":1777633200}`+"\n")

		files, err := Discover(DiscoverOptions{BuiltinSessionsDir: root, Tools: []agent.Tool{agent.Builtin}})
		if err != nil || len(files) != 1 {
			t.Fatalf("Discover = (%+v, %v)", files, err)
		}
		sess, err := ParseSession(files[0])
		if err != nil {
			t.Fatalf("ParseSession error: %v", err)
		}
		if sess.Workspace != "/work/repo" {
			t.Fatalf("Workspace = %q, want /work/repo", sess.Workspace)
		}
		if len(sess.Calls) != 2 {
			t.Fatalf("len(Calls) = %d, want 2", len(sess.Calls))
		}
		if sess.Calls[0].Model != "deepseek-reasoner" || sess.Calls[0].Gateway != "EveryAPI" || sess.Calls[0].CostSource != CostSourceEstimated {
			t.Fatalf("call 0 = %+v", sess.Calls[0])
		}
		if sess.Calls[1].Model != "deepseek-chat" || sess.Calls[1].Gateway != "DeepSeek" || sess.Calls[1].CostSource != CostSourceEstimated {
			t.Fatalf("call 1 = %+v", sess.Calls[1])
		}
		// Call 2 has higher token count so PrimaryModel selects deepseek-chat; Gateway comes from first non-empty call (EveryAPI).
		if sess.PrimaryModel != "deepseek-chat" || sess.Gateway != "EveryAPI" {
			t.Fatalf("PrimaryModel=%q Gateway=%q", sess.PrimaryModel, sess.Gateway)
		}
		wantC0, _ := EstimateCostUSD("deepseek-reasoner", 50000, 50000, 0, 10000)
		wantC1, _ := EstimateCostUSD("deepseek-chat", 100000, 100000, 0, 20000)
		if sess.CostSource != CostSourceEstimated || math.Abs(sess.CostUSD-(wantC0+wantC1)) > 1e-9 {
			t.Fatalf("cost = (%v, %s), want (%v, estimated)", sess.CostUSD, sess.CostSource, wantC0+wantC1)
		}
	})
}

func TestUnterminatedTrailingLineAndIncrementalGrowth(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "proj", "live-sess.jsonl")

	// Initial write ends with a truncated, unterminated JSON line (simulating active mid-write).
	part1 := strings.Join([]string{
		`{"type":"user","uuid":"u1","cwd":"/repo","timestamp":"2026-05-01T10:00:00Z","message":{"content":"Start task"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-05-01T10:00:02Z","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":500,"cache_read_input_tokens":100,"output_tokens":80}}}`,
	}, "\n") + "\n" + `{"type":"assistant","uuid":"a2","message":{"id":"m2","model":"claude-sonnet` // truncated without newline
	writeFixture(t, path, part1)

	files1, err := Discover(DiscoverOptions{Home: home, Tools: []agent.Tool{agent.Claude}})
	if err != nil || len(files1) != 1 {
		t.Fatalf("Discover 1 = (%+v, %v)", files1, err)
	}
	sess1, err := ParseSession(files1[0])
	if err != nil {
		t.Fatalf("ParseSession 1 failed on truncated trailing line: %v", err)
	}
	if len(sess1.Calls) != 1 || sess1.UncachedInput != 500 || sess1.Output != 80 || sess1.TurnCount != 1 {
		t.Fatalf("sess1 = %+v", sess1)
	}

	// Simulate the agent completing the trailing line and appending a second turn.
	part2 := strings.Join([]string{
		`{"type":"user","uuid":"u1","cwd":"/repo","timestamp":"2026-05-01T10:00:00Z","message":{"content":"Start task"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-05-01T10:00:02Z","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":500,"cache_read_input_tokens":100,"output_tokens":80}}}`,
		`{"type":"user","uuid":"u2","cwd":"/repo","timestamp":"2026-05-01T10:01:00Z","message":{"content":"Continue task"}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-05-01T10:01:05Z","message":{"id":"m2","model":"claude-sonnet-4-6","usage":{"input_tokens":300,"cache_read_input_tokens":600,"output_tokens":120}}}`,
	}, "\n") + "\n"
	writeFixture(t, path, part2)

	files2, err := Discover(DiscoverOptions{Home: home, Tools: []agent.Tool{agent.Claude}})
	if err != nil || len(files2) != 1 {
		t.Fatalf("Discover 2 = (%+v, %v)", files2, err)
	}
	if files2[0].Size == files1[0].Size {
		t.Fatalf("expected fingerprint Size to change after append: before=%d after=%d", files1[0].Size, files2[0].Size)
	}
	sess2, err := ParseSession(files2[0])
	if err != nil {
		t.Fatalf("ParseSession 2 error: %v", err)
	}
	if len(sess2.Calls) != 2 || sess2.TurnCount != 2 || sess2.UncachedInput != 800 || sess2.CacheRead != 700 || sess2.Output != 200 {
		t.Fatalf("sess2 = %+v", sess2)
	}
}

func strconvFormatInt(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
