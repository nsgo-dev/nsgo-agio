package acpcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func TestEveryOtherToolServesACP(t *testing.T) {
	for _, tool := range agent.Tools {
		switch tool {
		case agent.Builtin, agent.Pi, agent.Codex, agent.Claude, agent.CodeBuddy:
			continue
		}
		if cli, ok := CLIs[tool]; !ok || cli.Spec.Tool != tool || len(cli.Names) == 0 {
			t.Fatalf("%s: %+v", tool, cli)
		}
	}
}

func TestLocateReadsTheEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLIs are shell scripts")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "grok"), []byte("#!/bin/sh\n"), 0o755)
	env := []string{"PATH=" + bin}
	d, err := Locate(agent.Grok, env)
	if err != nil || d.Path != filepath.Join(bin, "grok") || d.AuthMethod != "cached_token" {
		t.Fatalf("grok: %+v, %v", d, err)
	}
	if d, _ := Locate(agent.Grok, append(env, "XAI_API_KEY=k")); d.AuthMethod != "xai.api_key" || CLIs[agent.Grok].Spec.AuthMethod != "cached_token" {
		t.Fatalf("grok with a key: %+v", d.Spec)
	}
	if _, err := Locate(agent.Kiro, env); err == nil {
		t.Fatal("found kiro-cli")
	}
}

func TestAntigravityReachesMCPOverHTTP(t *testing.T) {
	spec := CLIs[agent.Antigravity].Spec
	if !spec.HTTPMCP {
		t.Fatal("antigravity cannot take HTTP MCP servers")
	}
	if spec.SystemPromptMeta != "antigravity" || !strings.Contains(spec.SystemPrompt, "ask_question") {
		t.Fatalf("antigravity prompt spec: %+v", spec)
	}
}

func TestOtherACPCLIsWarnAgainstQuestionTools(t *testing.T) {
	for _, tool := range []agent.Tool{agent.Grok, agent.Kiro, agent.Muse, agent.Fx} {
		if CLIs[tool].Spec.SystemPrompt == "" {
			t.Fatalf("%s missing interactive question SystemPrompt note", tool)
		}
	}
}

func TestOpenCodeDisablesQuestionToolInConfigEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLIs are shell scripts")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\n"), 0o755)

	parseConfig := func(t *testing.T, env []string) map[string]any {
		t.Helper()
		raw := agent.EnvValue(env, openCodeConfigEnv)
		if raw == "" {
			t.Fatalf("missing %s in %v", openCodeConfigEnv, env)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("invalid %s JSON %q: %v", openCodeConfigEnv, raw, err)
		}
		return cfg
	}

	// Default: no OPENCODE_CONFIG_CONTENT in env.
	env := []string{"PATH=" + bin, "FOO=bar"}
	origEnv := slices.Clone(env)
	d, err := Locate(agent.OpenCode, env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(env, origEnv) {
		t.Fatalf("caller env mutated: %v", env)
	}
	cfg := parseConfig(t, d.Env)
	perm, _ := cfg["permission"].(map[string]any)
	if perm["question"] != "deny" {
		t.Fatalf("permission = %#v, want question=deny", cfg["permission"])
	}

	// Existing JSON object: preserve other keys and permissions, override question.
	envWithCfg := []string{"PATH=" + bin, `OPENCODE_CONFIG_CONTENT={"theme":"dark","permission":{"bash":"allow","question":"allow"}}`}
	origWithCfg := slices.Clone(envWithCfg)
	d, err = Locate(agent.OpenCode, envWithCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(envWithCfg, origWithCfg) {
		t.Fatalf("caller env mutated: %v", envWithCfg)
	}
	cfg = parseConfig(t, d.Env)
	if cfg["theme"] != "dark" {
		t.Fatalf("lost existing top-level key: %#v", cfg)
	}
	perm, _ = cfg["permission"].(map[string]any)
	if perm["bash"] != "allow" || perm["question"] != "deny" {
		t.Fatalf("merged permission = %#v", perm)
	}
	// Ensure no duplicate OPENCODE_CONFIG_CONTENT entries remain.
	count := 0
	for _, entry := range d.Env {
		if strings.HasPrefix(entry, openCodeConfigEnv+"=") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 %s entry, got %d in %v", openCodeConfigEnv, count, d.Env)
	}

	// Existing string permission is preserved as wildcard default while denying question.
	envWithStringPerm := []string{"PATH=" + bin, `OPENCODE_CONFIG_CONTENT={"permission":"allow"}`}
	d, err = Locate(agent.OpenCode, envWithStringPerm)
	if err != nil {
		t.Fatal(err)
	}
	cfg = parseConfig(t, d.Env)
	perm, _ = cfg["permission"].(map[string]any)
	if perm["*"] != "allow" || perm["question"] != "deny" {
		t.Fatalf("string permission = %#v", perm)
	}

	// Invalid JSON falls back cleanly.
	envWithBad := []string{"PATH=" + bin, `OPENCODE_CONFIG_CONTENT={not-json`}
	d, err = Locate(agent.OpenCode, envWithBad)
	if err != nil {
		t.Fatal(err)
	}
	cfg = parseConfig(t, d.Env)
	perm, _ = cfg["permission"].(map[string]any)
	if perm["question"] != "deny" {
		t.Fatalf("fallback permission = %#v", perm)
	}
}

func TestWithOpenCodeConfigHandlesNilEnv(t *testing.T) {
	t.Setenv(openCodeConfigEnv, `{"model":"demo"}`)
	out := withOpenCodeConfig(nil)
	if agent.EnvValue(out, "PATH") == "" && os.Getenv("PATH") != "" {
		t.Fatal("nil env dropped process PATH")
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(agent.EnvValue(out, openCodeConfigEnv)), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	perm, _ := cfg["permission"].(map[string]any)
	if cfg["model"] != "demo" || perm["question"] != "deny" {
		t.Fatalf("merged nil env config: %#v", cfg)
	}
}
