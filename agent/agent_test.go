package agent

import "testing"

func TestKeysKeepPiCompatible(t *testing.T) {
	for _, c := range []struct {
		key  string
		tool Tool
		id   string
	}{
		{"anthropic/claude-opus", Pi, "anthropic/claude-opus"},
		{"builtin:p/m", Builtin, "p/m"},
		{"codex:gpt-6-luna", Codex, "gpt-6-luna"},
		{"claude:opus", Claude, "opus"},
		{"opencode:ollama/qwen3:8b", "opencode", "ollama/qwen3:8b"},
		{"pi:p/m", Pi, "p/m"},
		{"custom:x", Pi, "custom:x"},
		{"cursor:auto", "cursor", "auto"},
	} {
		tool, id := ParseKey(c.key)
		if tool != c.tool || id != c.id {
			t.Errorf("%s: %s %s", c.key, tool, id)
		}
	}
	if Key(Pi, "p/m") != "p/m" || Key(Codex, "m") != "codex:m" || Tool("opencode").Name() != "OpenCode" ||
		Tool("cursor").Name() != "Cursor" || !Tool("cursor").Retired() || Codex.Retired() {
		t.Fatal("keys")
	}
	if FirstLine(" a\nb ") != "a …" || Preview([]byte(`{"command":"ls\n-la"}`)) != "ls …" {
		t.Fatal("previews")
	}
}

func TestThinkingOff(t *testing.T) {
	for level, want := range map[string]bool{"off": true, "none": true, "minimal": false, "high": false, "": false} {
		if got := ThinkingOff(level); got != want {
			t.Errorf("ThinkingOff(%q) = %v, want %v", level, got, want)
		}
	}
}

func TestEmitterQueuesUntilOpen(t *testing.T) {
	var got []EventType
	e := NewEmitter(func(ev Event) { got = append(got, ev.Type) })
	e.Emit(Event{Type: Started})
	if len(got) != 0 {
		t.Fatal("delivered before Open")
	}
	e.Open()
	e.Emit(Event{Type: Settled})
	if len(got) != 2 || got[0] != Started || got[1] != Settled {
		t.Fatalf("order: %v", got)
	}
	if StreamDelta.String() != "stream_delta" {
		t.Fatalf("StreamDelta.String() = %q", StreamDelta.String())
	}
}

func TestParseKeyCoversAllTools(t *testing.T) {
	for _, tool := range Tools {
		key := Key(tool, "model-1")
		gotTool, gotID := ParseKey(key)
		if gotTool != tool || gotID != "model-1" {
			t.Errorf("ParseKey(%q) = (%q, %q), want (%q, %q)", key, gotTool, gotID, tool, "model-1")
		}
	}
}

func TestPreviewPriorityAndNonStringFields(t *testing.T) {
	if got := Preview([]byte(`{"command":["ls","-la"],"description":"list files\nmore"}`)); got != "list files …" {
		t.Fatalf("Preview non-string fallback = %q, want %q", got, "list files …")
	}
	if got := Preview([]byte(`{"content":"very large payload","file_path":"pkg/main.go","description":"desc"}`)); got != "pkg/main.go" {
		t.Fatalf("Preview priority = %q, want %q", got, "pkg/main.go")
	}
	if got := Preview([]byte(`null`)); got != "" {
		t.Fatalf("Preview(null) = %q, want empty", got)
	}
	if got := Preview([]byte(`["not","an","object"]`)); got != "" {
		t.Fatalf("Preview(array) = %q, want empty", got)
	}
}

func TestPreviewScannerEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"case-insensitive", `{"FILE_PATH":"/a/b.go","description":"fallback"}`, "/a/b.go"},
		{"escaped-string", `{"command":"echo \"hi\"\nnext"}`, `echo "hi" …`},
		{"unicode-escape", `{"query":"foo\u0020bar"}`, "foo bar"},
		{"escaped-key", `{"file\u005fpath":"/x/y.go"}`, "/x/y.go"},
		{"duplicate-key-last-wins", `{"command":"first","command":"second"}`, "second"},
		{"duplicate-key-overwritten-by-nonstring", `{"command":"first","command":123,"path":"ok.go"}`, "ok.go"},
		{"empty-string-falls-through", `{"command":"","cmd":"","url":"https://example.com"}`, "https://example.com"},
		{"nested-values-skipped", `{"meta":{"nested":[1,true,false,null,-3.14e+2,"{\"command\":\"fake\"}"]},"pattern":"*.go"}`, "*.go"},
		{"trailing-garbage", `{"command":"ls"} trailing`, ""},
		{"malformed-json", `{"command":"ls"`, ""},
		{"empty-object", `{}`, ""},
	}
	for _, tc := range cases {
		if got := Preview([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: Preview(%s) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}
}
