package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/quota"
)

func TestPiModelsJSON(t *testing.T) {
	data := piModelsJSON([]piProvider{
		{ID: "1", Name: " ollama ", BaseURL: " http://localhost:11434/v1 ", API: "openai-completions", APIKey: " $KEY ",
			Models: []piModel{{ID: "m1", Model: "qwen", Name: "Qwen"}, {ID: "m2", Model: " "}}},
		{ID: "2", Name: "ollama", BaseURL: "http://ignored"},
		{ID: "3", Name: " ", BaseURL: "http://unnamed"},
	})
	var parsed struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Providers) != 1 {
		t.Fatalf("providers = %+v", parsed.Providers)
	}
	p := parsed.Providers["ollama"]
	if p.BaseURL != "http://localhost:11434/v1" || p.API != "openai-completions" || p.APIKey != "$KEY" || len(p.Models) != 1 || p.Models[0].ID != "qwen" || p.Models[0].Name != "Qwen" {
		t.Fatalf("ollama = %+v", p)
	}
}

func TestUserPiDirAndWithPiDir(t *testing.T) {
	cases := []struct {
		env  []string
		want string
	}{
		{nil, filepath.Join("/h", ".pi", "agent")},
		{[]string{"PI_CODING_AGENT_DIR=~/custom"}, filepath.Join("/h", "custom")},
		{[]string{"PI_CODING_AGENT_DIR=/etc/pi"}, "/etc/pi"},
	}
	for _, c := range cases {
		if got := userPiDir(c.env, "/h"); got != c.want {
			t.Errorf("userPiDir(%v) = %s, want %s", c.env, got, c.want)
		}
	}
	env := withPiDir([]string{"A=1", "PI_CODING_AGENT_DIR=/etc/pi"}, "/x")
	if !slices.Equal(env, []string{"A=1", "PI_CODING_AGENT_DIR=/x"}) {
		t.Fatalf("withPiDir = %v", env)
	}
}

func TestWritePiDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	user, dir := t.TempDir(), filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(filepath.Join(user, "auth.json"), []byte(`{"anthropic":{"type":"oauth"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, "models.json"), []byte(`{"providers":{"old":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writePiDir(dir, user, []piProvider{{ID: "1", Name: "ollama", BaseURL: "http://localhost:11434/v1"}}); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "auth.json")); err != nil || target != filepath.Join(user, "auth.json") {
		t.Fatalf("auth.json symlink = %q, %v", target, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(piModelsJSON([]piProvider{{ID: "1", Name: "ollama", BaseURL: "http://localhost:11434/v1"}})) {
		t.Fatalf("models.json = %s", data)
	}
	if err := writePiDir(dir, dir, nil); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaReaderAndDeepSeekKey(t *testing.T) {
	providers := []modelProvider{
		{ID: "a1", Agent: agent.Claude},
		{ID: "s1", Kind: deepseekKind, APIKey: " sk-ds "},
	}
	var gotEnv []string
	read := quotaReader(func() []modelProvider { return providers }, func(_ context.Context, env []string, p quota.Provider) (quota.Usage, error) {
		gotEnv = env
		return quota.Usage{Plan: string(p)}, nil
	})
	if _, err := read(context.Background(), nil, quota.Codex); !errors.Is(err, quota.ErrNoCredentials) {
		t.Fatalf("unadded Codex err = %v, want ErrNoCredentials", err)
	}
	if u, err := read(context.Background(), nil, quota.Claude); err != nil || u.Plan != string(quota.Claude) {
		t.Fatalf("added Claude = %+v, %v", u, err)
	}
	if u, err := read(context.Background(), nil, quota.DeepSeek); err != nil || u.Plan != string(quota.DeepSeek) {
		t.Fatalf("DeepSeek = %+v, %v", u, err)
	}
	if !slices.Contains(gotEnv, "DEEPSEEK_API_KEY=sk-ds") {
		t.Fatalf("DeepSeek env = %v, want DEEPSEEK_API_KEY=sk-ds", gotEnv)
	}
	if u, err := read(context.Background(), nil, quota.EveryAPI); err != nil || u.Plan != string(quota.EveryAPI) || slices.ContainsFunc(gotEnv, func(v string) bool { return strings.HasPrefix(v, "EVERYAPI_API_KEY=") }) {
		t.Fatalf("EveryAPI without a service = %+v, %v, env %v", u, err, gotEnv)
	}
	providers = append(providers, modelProvider{ID: "s2", Kind: everyAPIKind}, modelProvider{ID: "s3", Kind: everyAPIKind, APIKey: " sk-everyapi "})
	if _, err := read(context.Background(), nil, quota.EveryAPI); err != nil || !slices.Contains(gotEnv, "EVERYAPI_API_KEY=sk-everyapi") {
		t.Fatalf("EveryAPI env = %v, %v, want EVERYAPI_API_KEY=sk-everyapi", gotEnv, err)
	}
	changed := changedQuotas(
		[]modelProvider{{ID: "s1", Kind: deepseekKind, APIKey: "old"}, {ID: "s2", Kind: everyAPIKind}},
		[]modelProvider{{ID: "s1", Kind: deepseekKind, APIKey: "new"}, {ID: "s2", Kind: everyAPIKind, APIKey: "sk-everyapi"}, {ID: "a1", Agent: agent.Codex}},
	)
	if !slices.Contains(changed, quota.DeepSeek) || !slices.Contains(changed, quota.Codex) || !slices.Contains(changed, quota.EveryAPI) {
		t.Fatalf("changedQuotas = %v", changed)
	}
}
