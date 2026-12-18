package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/nsgo-dev/nsgo-agio/quota"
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

func TestQuotaReaderAndChangedServiceQuotas(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/dashboard/billing/subscription":
			if r.Header.Get("Authorization") != "Bearer sk-svc" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"hard_limit_usd":40}`)
		case "/v1/dashboard/billing/usage":
			if r.Header.Get("Authorization") != "Bearer sk-svc" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"total_usage":1000}`)
		case "/api/usage/account":
			switch r.Header.Get("Authorization") {
			case "Bearer sk-relay":
				fmt.Fprint(w, `{"success":true,"data":{"wallet":{"quota":6170000,"currency":"USD"}}}`)
			case "Bearer sk-explicit":
				fmt.Fprint(w, `{"success":true,"data":{"wallet":{"quota":2500000,"currency":"USD"}}}`)
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	credsPath := filepath.Join(home, ".config", "everyapi", "credentials.json")
	if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte(`{"api_base":"`+srv.URL+`","relay_key":"sk-relay"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	s := settings{
		Providers: []modelProvider{
			{ID: "s1", Kind: deepseekKind, APIKey: ""},
			{ID: "s2", BaseURL: srv.URL + "/v1", APIKey: " sk-svc "},
			{ID: "s3", Kind: everyAPIKind, APIKey: ""},
			{ID: "s4", Kind: everyAPIKind, APIKey: " sk-explicit "},
		},
	}
	read := quotaReader(home, func() settings { return s }, func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		return quota.Usage{Plan: string(p)}, nil
	})
	// CLI accounts delegate directly to the CLI reader.
	if u, err := read(context.Background(), nil, quota.Claude); err != nil || u.Plan != string(quota.Claude) {
		t.Fatalf("Claude = %+v, %v", u, err)
	}
	// DeepSeek service with empty key returns ErrNoCredentials even when env has DEEPSEEK_API_KEY.
	if _, err := read(context.Background(), []string{"DEEPSEEK_API_KEY=env-key"}, serviceQuotaProvider("s1")); !errors.Is(err, quota.ErrNoCredentials) {
		t.Fatalf("DeepSeek empty key err = %v, want ErrNoCredentials", err)
	}
	// OpenAI-compatible service queries its billing endpoint directly.
	u, err := read(context.Background(), nil, serviceQuotaProvider("s2"))
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (quota.Balance{Currency: "USD", Amount: "30.00"}) {
		t.Fatalf("service billing = %+v, %v", u, err)
	}
	// EveryAPI service queries /api/usage/account, falling back to the CLI relay key when none is configured.
	u, err = read(context.Background(), nil, serviceQuotaProvider("s3"))
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (quota.Balance{Currency: "USD", Amount: "12.34"}) {
		t.Fatalf("EveryAPI relay balance = %+v, %v", u, err)
	}
	u, err = read(context.Background(), nil, serviceQuotaProvider("s4"))
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (quota.Balance{Currency: "USD", Amount: "5.00"}) {
		t.Fatalf("EveryAPI explicit balance = %+v, %v", u, err)
	}
	// Missing service returns ErrNoCredentials.
	if _, err := read(context.Background(), nil, serviceQuotaProvider("missing")); !errors.Is(err, quota.ErrNoCredentials) {
		t.Fatalf("missing service err = %v, want ErrNoCredentials", err)
	}
	changed := changedServiceQuotas(
		settings{
			Providers: []modelProvider{{ID: "s1", Kind: deepseekKind, APIKey: "old"}, {ID: "s2", BaseURL: "https://a.example", APIKey: "k"}},
			Quotas:    quotaSettings{Services: []string{"s1"}},
		},
		settings{
			Providers: []modelProvider{{ID: "s1", Kind: deepseekKind, APIKey: "new"}, {ID: "s2", BaseURL: "https://b.example", APIKey: "k"}},
			Quotas:    quotaSettings{Services: []string{"s1"}},
		},
	)
	if !slices.Equal(changed, []quota.Provider{serviceQuotaProvider("s1")}) {
		t.Fatalf("changedServiceQuotas = %v, want [service:s1]", changed)
	}
}
