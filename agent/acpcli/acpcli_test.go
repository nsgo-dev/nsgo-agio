package acpcli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/oneo-me/nsgo-agio/agent"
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
	if !CLIs[agent.Antigravity].Spec.HTTPMCP {
		t.Fatal("antigravity cannot take HTTP MCP servers")
	}
}
