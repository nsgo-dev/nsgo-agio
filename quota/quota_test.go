package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

var now = time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// server answers each path with a status and body and records the headers
// of the last request.
func server(t *testing.T, routes map[string]func(w http.ResponseWriter)) (string, *http.Header) {
	t.Helper()
	var last http.Header
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := routes[r.URL.Path]
		if route == nil {
			http.NotFound(w, r)
			return
		}
		last = r.Header.Clone()
		route(w)
	}))
	t.Cleanup(s.Close)
	return s.URL, &last
}

func reply(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func source(t *testing.T, p Provider, base string) Source {
	return Source{Home: t.TempDir(), Now: func() time.Time { return now }, BaseURLs: map[Provider]string{p: base}}
}

// claudeBody is trimmed from a live response captured on 2026-08-07.
const claudeBody = `{
	"five_hour": {"utilization": 41.0, "resets_at": "2026-08-07T14:59:59.729061+00:00"},
	"limits": [
		{"kind": "session", "percent": 41, "resets_at": "2026-08-07T14:59:59.729061+00:00", "scope": null},
		{"kind": "weekly_all", "percent": 20, "resets_at": "2026-08-13T11:59:59.729091+00:00", "scope": null},
		{"kind": "weekly_scoped", "percent": 38, "resets_at": "2026-08-13T11:59:59.729307+00:00",
		 "scope": {"model": {"id": null, "display_name": "Fable"}, "surface": null}},
		{"kind": "overage", "percent": 3}
	]
}`

func TestClaudeReadsKeychainLimitsAndProfilePlan(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/api/oauth/usage":   reply(200, claudeBody),
		"/api/oauth/profile": reply(200, `{"organization":{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}}`),
	})
	s := source(t, Claude, base)
	s.Keychain = func(service string) (string, error) {
		if service != "Claude Code-credentials" {
			return "", errors.New("missing")
		}
		return `{"claudeAiOauth":{"accessToken":"key-token","expiresAt":` + jsonMillis(now.Add(time.Hour)) +
			`,"subscriptionType":"max","rateLimitTier":"default_claude_max_5x"}}`, nil
	}
	u, err := s.Fetch(context.Background(), Claude)
	if err != nil {
		t.Fatal(err)
	}
	if got := headers.Get("Authorization"); got != "Bearer key-token" {
		t.Fatalf("authorization %q", got)
	}
	if headers.Get("anthropic-beta") != oauthBeta {
		t.Fatal("missing beta header")
	}
	if u.Plan != "Max (20x)" {
		t.Fatalf("plan %q, want the profile's", u.Plan)
	}
	want := []Window{
		{Minutes: fiveHours, Percent: 41},
		{Minutes: week, Percent: 20},
		{Minutes: week, Scope: "Fable", Percent: 38},
	}
	if len(u.Windows) != len(want) {
		t.Fatalf("windows %+v", u.Windows)
	}
	for i, w := range want {
		got := u.Windows[i]
		if got.Minutes != w.Minutes || got.Scope != w.Scope || got.Percent != w.Percent || got.ResetsAt.IsZero() {
			t.Fatalf("window %d = %+v, want %+v", i, got, w)
		}
	}
}

func TestClaudeFallsBackToFlatFieldsAndPiCredential(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/api/oauth/usage": reply(200, `{"five_hour":{"utilization":12.5,"resets_at":"2026-08-07T14:59:59+00:00"},
			"seven_day":{"utilization":3},"seven_day_opus":{"utilization":7}}`),
		"/api/oauth/profile": reply(500, ``),
	})
	s := source(t, Claude, base)
	// An expired Claude Code credential gives way to pi's.
	write(t, filepath.Join(s.Home, ".claude", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"old","expiresAt":`+jsonMillis(now.Add(-time.Minute))+`}}`)
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"),
		`{"anthropic":{"type":"oauth","access":"pi-token","expires":`+jsonMillis(now.Add(time.Hour))+`}}`)
	u, err := s.Fetch(context.Background(), Claude)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer pi-token" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Windows) != 3 || u.Windows[2].Scope != "Opus" || u.Windows[0].Percent != 12.5 {
		t.Fatalf("windows %+v", u.Windows)
	}
}

func TestClaudeReportsMissingExpiredAndRateLimitedAccounts(t *testing.T) {
	base, _ := server(t, map[string]func(http.ResponseWriter){
		"/api/oauth/usage": func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "3340")
			reply(429, `{"error":{"type":"rate_limit_error","message":"Rate limited. Please try again later."}}`)(w)
		},
	})
	s := source(t, Claude, base)
	if _, err := s.Fetch(context.Background(), Claude); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	path := filepath.Join(s.Home, ".claude", ".credentials.json")
	write(t, path, `{"claudeAiOauth":{"accessToken":"old","expiresAt":`+jsonMillis(now.Add(-time.Minute))+`}}`)
	if _, err := s.Fetch(context.Background(), Claude); !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want expired", err)
	}
	write(t, path, `{"claudeAiOauth":{"accessToken":"token"}}`)
	_, err := s.Fetch(context.Background(), Claude)
	var status *StatusError
	if !errors.As(err, &status) || status.Status != 429 || status.RetryAfter != 3340*time.Second ||
		status.Message != "Rate limited. Please try again later." {
		t.Fatalf("err = %#v", err)
	}
}

func TestClaudePlanNames(t *testing.T) {
	for _, c := range []struct{ subscription, tier, want string }{
		{"max", "default_claude_max_20x", "Max (20x)"},
		{"", "default_claude_max_5x", "Max (5x)"},
		{"pro", "", "Pro"},
		{"", "", ""},
	} {
		if got := claudePlan(c.subscription, c.tier); got != c.want {
			t.Errorf("claudePlan(%q, %q) = %q, want %q", c.subscription, c.tier, got, c.want)
		}
	}
}

// codexBody is the shape of a live response captured on 2026-10-11 with a
// model-scoped lane added.
const codexBody = `{
	"plan_type": "prolite",
	"rate_limit": {
		"primary_window": {"used_percent": 89, "limit_window_seconds": 604800, "reset_after_seconds": 577009, "reset_at": 1792226600},
		"secondary_window": null
	},
	"additional_rate_limits": [
		{"limit_name": "GPT-5.3-Codex-Spark", "rate_limit": {"primary_window": {"used_percent": 0, "limit_window_seconds": 604800}}},
		{"limit_name": "GPT-5.3-Codex", "rate_limit": {"primary_window": {"used_percent": 12, "limit_window_seconds": 18000}}}
	]
}`

func TestCodexReadsChatGPTWindows(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){"/backend-api/wham/usage": reply(200, codexBody)})
	s := source(t, Codex, base)
	s.Env = []string{"CODEX_HOME=~/custom-codex"}
	write(t, filepath.Join(s.Home, "custom-codex", "auth.json"),
		`{"tokens":{"access_token":"`+jwt(map[string]any{"exp": now.Add(time.Hour).Unix()})+`","account_id":"acct"}}`)
	u, err := s.Fetch(context.Background(), Codex)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("ChatGPT-Account-Id") != "acct" {
		t.Fatalf("account header %q", headers.Get("ChatGPT-Account-Id"))
	}
	if u.Plan != "Pro (5x)" || len(u.Windows) != 2 {
		t.Fatalf("usage %+v", u)
	}
	if w := u.Windows[0]; w.Minutes != week || w.Percent != 89 || w.ResetsAt.Unix() != 1792226600 {
		t.Fatalf("account window %+v", w)
	}
	if w := u.Windows[1]; w.Minutes != fiveHours || w.Scope != "GPT-5.3-Codex" || w.Percent != 12 {
		t.Fatalf("scoped window %+v", w)
	}
}

func TestPiCodexReadsOnlyPiTokenWithAccountClaim(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){"/backend-api/wham/usage": reply(200, codexBody)})
	s := source(t, PiCodex, base)
	s.BaseURLs[Codex] = base
	// Codex's own login is a different account.
	write(t, filepath.Join(s.Home, ".codex", "auth.json"), `{"tokens":{"access_token":"codex-token","account_id":"codex"}}`)
	if _, err := s.Fetch(context.Background(), PiCodex); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	access := jwt(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "from-claim"}})
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"),
		`{"openai-codex":{"type":"oauth","access":"`+access+`","expires":`+jsonMillis(now.Add(time.Hour))+`}}`)
	if _, err := s.Fetch(context.Background(), PiCodex); err != nil {
		t.Fatal(err)
	}
	if headers.Get("ChatGPT-Account-Id") != "from-claim" {
		t.Fatalf("account header %q", headers.Get("ChatGPT-Account-Id"))
	}
	if _, err := s.Fetch(context.Background(), Codex); err != nil || headers.Get("ChatGPT-Account-Id") != "codex" {
		t.Fatalf("err = %v, Codex account header %q", err, headers.Get("ChatGPT-Account-Id"))
	}
}

func TestDeepSeekReadsBalanceWithPiOrEnvironmentKey(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/user/balance": reply(200, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"86.6","granted_balance":"0.00","topped_up_balance":"86.6"}]}`),
	})
	s := source(t, DeepSeek, base)
	if _, err := s.Fetch(context.Background(), DeepSeek); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	s.Env = []string{"DEEPSEEK_API_KEY=env-key"}
	u, err := s.Fetch(context.Background(), DeepSeek)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer env-key" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "CNY", Amount: "86.60"}) {
		t.Fatalf("balances %+v", u.Balances)
	}
	// A stored key wins; one naming a variable reads it.
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"), `{"deepseek":{"type":"api_key","key":"MY_DEEPSEEK"}}`)
	s.Env = append(s.Env, "MY_DEEPSEEK=named-key")
	if _, err := s.Fetch(context.Background(), DeepSeek); err != nil || headers.Get("Authorization") != "Bearer named-key" {
		t.Fatalf("err = %v, authorization %q", err, headers.Get("Authorization"))
	}
	// Command keys are never run.
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"), `{"deepseek":{"type":"api_key","key":"!echo secret"}}`)
	if _, err := s.Fetch(context.Background(), DeepSeek); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
}

func TestEveryAPIReadsTheWalletWithTheCLILogin(t *testing.T) {
	routes := map[string]func(http.ResponseWriter){
		"/api/status":    reply(200, `{"success":true,"data":{"quota_per_unit":500000}}`),
		"/api/user/self": reply(200, `{"success":true,"data":{"id":7,"quota":6170000,"used_quota":830000}}`),
	}
	base, headers := server(t, routes)
	s := source(t, EveryAPI, base)
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	// A login without its user has nothing to read with.
	creds := filepath.Join(s.Home, ".config", "everyapi", "credentials.json")
	write(t, creds, `{"access_token":"user-token"}`)
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	write(t, creds, `{"api_base":"https://api.everyapi.ai","access_token":"user-token","relay_key":"sk-everyapi-relay","user_id":7}`)
	u, err := s.Fetch(context.Background(), EveryAPI)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer user-token" || headers.Get("EveryAPI-User-Id") != "7" {
		t.Fatalf("authorization %q, user %q", headers.Get("Authorization"), headers.Get("EveryAPI-User-Id"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "12.34"}) {
		t.Fatalf("balances %+v", u.Balances)
	}
	// XDG_CONFIG_HOME moves the login, as it moves the CLI's.
	s.Env = []string{"XDG_CONFIG_HOME=" + filepath.Join(s.Home, "xdg")}
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	write(t, filepath.Join(s.Home, "xdg", "everyapi", "credentials.json"), `{"access_token":"xdg-token","user_id":7}`)
	if _, err := s.Fetch(context.Background(), EveryAPI); err != nil || headers.Get("Authorization") != "Bearer xdg-token" {
		t.Fatalf("err = %v, authorization %q", err, headers.Get("Authorization"))
	}
	// An ended session is answered with 200 and success false.
	routes["/api/user/self"] = reply(200, `{"success":false,"message":"invalid token"}`)
	var status *StatusError
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.As(err, &status) || status.Status != http.StatusUnauthorized || status.Message != "invalid token" {
		t.Fatalf("err = %v, want a 401 with the gateway's message", err)
	}
}

func TestEveryAPIReadsAKeysCreditWithoutTheCLILogin(t *testing.T) {
	routes := map[string]func(http.ResponseWriter){
		"/api/usage/account": reply(200, `{"success":true,"data":{"quota":8670000,"wallet":{"quota":8670000,"currency":"USD"}}}`),
	}
	base, headers := server(t, routes)
	s := Source{Home: t.TempDir(), BaseURLs: map[Provider]string{EveryAPI: base}}
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	s.Env = []string{"EVERYAPI_API_KEY= sk-everyapi-own "}
	u, err := s.Fetch(context.Background(), EveryAPI)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer sk-everyapi-own" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "17.34"}) {
		t.Fatalf("api key balance: %+v", u.Balances)
	}
	// An invalid key is answered with 200 and success false.
	routes["/api/usage/account"] = reply(200, `{"success":false,"message":" invalid key "}`)
	var status *StatusError
	if _, err := s.Fetch(context.Background(), EveryAPI); !errors.As(err, &status) || status.Status != http.StatusUnauthorized || status.Message != "invalid key" {
		t.Fatalf("err = %v, want a 401 with the gateway's message", err)
	}
	// The CLI's sign-in reads the wallet instead.
	write(t, filepath.Join(s.Home, ".config", "everyapi", "credentials.json"), `{"api_base":"`+base+`","access_token":"user-token","user_id":7}`)
	routes["/api/status"] = reply(200, `{"success":true,"data":{"quota_per_unit":500000}}`)
	routes["/api/user/self"] = reply(200, `{"success":true,"data":{"quota":6170000}}`)
	if u, err = s.Fetch(context.Background(), EveryAPI); err != nil || headers.Get("Authorization") != "Bearer user-token" || u.Balances[0] != (Balance{Currency: "USD", Amount: "12.34"}) {
		t.Fatalf("signed in: %+v, %v, authorization %q", u.Balances, err, headers.Get("Authorization"))
	}
}

func TestEveryAPIRelayUsesTheCLISignIn(t *testing.T) {
	s := Source{Home: t.TempDir()}
	if base, key := s.EveryAPIRelay(); base != "https://api.everyapi.ai/v1" || key != "" {
		t.Fatalf("without a sign-in: %q, %q", base, key)
	}
	creds := filepath.Join(s.Home, ".config", "everyapi", "credentials.json")
	write(t, creds, `{"access_token":"user-token","relay_key":" sk-everyapi-relay ","user_id":7}`)
	if base, key := s.EveryAPIRelay(); base != "https://api.everyapi.ai/v1" || key != "sk-everyapi-relay" {
		t.Fatalf("official gateway: %q, %q", base, key)
	}
	write(t, creds, `{"api_base":"https://api-cn.everyapi.ai/","relay_key":"sk-everyapi-cn"}`)
	if base, key := s.EveryAPIRelay(); base != "https://api-cn.everyapi.ai/v1" || key != "sk-everyapi-cn" {
		t.Fatalf("another gateway: %q, %q", base, key)
	}
	write(t, creds, `not json`)
	if base, key := s.EveryAPIRelay(); base != "https://api.everyapi.ai/v1" || key != "" {
		t.Fatalf("unreadable sign-in: %q, %q", base, key)
	}
}

// xaiBody is trimmed from a live response captured on 2026-10-13.
const xaiBody = `{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-08-06T11:39:26.268+00:00",
	"end":"2026-08-13T11:39:26.268+00:00"},"creditUsagePercent":37.5,"productUsage":[{"product":"GrokBuild","usagePercent":37.5}],
	"isUnifiedBillingUser":true,"prepaidBalance":{"val":0}}}`

func TestPiXAIReadsOnlyPiCredential(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/v1/billing":  reply(200, xaiBody),
		"/v1/settings": reply(200, `{"subscription_tier_display":"SuperGrok"}`),
	})
	s := source(t, PiXAI, base)
	if _, err := s.Fetch(context.Background(), PiXAI); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"),
		`{"xai":{"type":"oauth","access":"pi-xai-token","expires":`+jsonMillis(now.Add(time.Hour))+`}}`)
	u, err := s.Fetch(context.Background(), PiXAI)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer pi-xai-token" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if u.Plan != "SuperGrok" || len(u.Windows) != 1 || u.Windows[0].Percent != 37.5 {
		t.Fatalf("usage %+v", u)
	}
}

func TestGrokReadsCredentialPathsAndEntries(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/v1/billing":  reply(200, xaiBody),
		"/v1/settings": reply(200, `{"subscription_tier_display":"SuperGrok"}`),
	})
	s := source(t, Grok, base)
	s.BaseURLs[PiXAI] = base
	// pi's xAI login is a separate account.
	write(t, filepath.Join(s.Home, ".pi", "agent", "auth.json"),
		`{"xai":{"type":"oauth","access":"pi-xai-token","expires":`+jsonMillis(now.Add(time.Hour))+`}}`)
	if _, err := s.Fetch(context.Background(), Grok); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want no credentials", err)
	}
	// Default ~/.grok/auth.json picks the newest unexpired entry.
	write(t, filepath.Join(s.Home, ".grok", "auth.json"), `{
		"https://accounts.x.ai/sign-in": {"key":"legacy-token","expires_at":"2026-08-07T14:00:00Z","create_time":"2026-08-01T00:00:00Z"},
		"https://auth.x.ai::client-123": {"key":"oidc-token","expires_at":"2026-08-07T14:00:00Z","create_time":"2026-08-07T10:00:00Z"}
	}`)
	u, err := s.Fetch(context.Background(), Grok)
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer oidc-token" {
		t.Fatalf("default path authorization %q", headers.Get("Authorization"))
	}
	wantReset := time.Date(2026, 8, 13, 11, 39, 26, 268000000, time.UTC)
	if u.Plan != "SuperGrok" || len(u.Windows) != 1 || u.Windows[0].Minutes != week || u.Windows[0].Percent != 37.5 || !u.Windows[0].ResetsAt.Equal(wantReset) {
		t.Fatalf("usage %+v", u)
	}
	// PiXAI stays independent of ~/.grok/auth.json.
	if _, err := s.Fetch(context.Background(), PiXAI); err != nil || headers.Get("Authorization") != "Bearer pi-xai-token" {
		t.Fatalf("err = %v, PiXAI authorization %q", err, headers.Get("Authorization"))
	}
	// GROK_HOME overrides ~/.grok.
	s.Env = []string{"GROK_HOME=~/custom-grok"}
	write(t, filepath.Join(s.Home, "custom-grok", "auth.json"),
		`{"https://auth.x.ai::home":{"key":"home-token","expires_at":"2026-08-07T14:00:00Z"}}`)
	if _, err := s.Fetch(context.Background(), Grok); err != nil || headers.Get("Authorization") != "Bearer home-token" {
		t.Fatalf("GROK_HOME err = %v, authorization %q", err, headers.Get("Authorization"))
	}
	// GROK_AUTH_PATH takes precedence over GROK_HOME.
	authFile := filepath.Join(s.Home, "override", "my-auth.json")
	write(t, authFile, `{"https://auth.x.ai::override":{"key":"override-token","expires_at":"2026-08-07T14:00:00Z"}}`)
	s.Env = append(s.Env, "GROK_AUTH_PATH="+authFile)
	if _, err := s.Fetch(context.Background(), Grok); err != nil || headers.Get("Authorization") != "Bearer override-token" {
		t.Fatalf("GROK_AUTH_PATH err = %v, authorization %q", err, headers.Get("Authorization"))
	}
}

func TestGrokReportsMissingExpiredAndJWTExpiry(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/v1/billing":  reply(200, xaiBody),
		"/v1/settings": reply(200, `{}`),
	})
	s := source(t, Grok, base)
	path := filepath.Join(s.Home, ".grok", "auth.json")
	if _, err := s.Fetch(context.Background(), Grok); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("missing file: %v", err)
	}
	write(t, path, `{"https://auth.x.ai::empty":{"key":""}}`)
	if _, err := s.Fetch(context.Background(), Grok); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty key: %v", err)
	}
	// Expired expires_at returns ErrExpired.
	write(t, path, `{"https://auth.x.ai::client":{"key":"old","expires_at":"2026-08-07T11:59:00Z"}}`)
	if _, err := s.Fetch(context.Background(), Grok); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired expires_at: %v", err)
	}
	// Missing expires_at falls back to JWT exp.
	expiredJWT := jwt(map[string]any{"exp": now.Add(-time.Minute).Unix()})
	write(t, path, `{"https://auth.x.ai::client":{"key":"`+expiredJWT+`"}}`)
	if _, err := s.Fetch(context.Background(), Grok); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired JWT exp: %v", err)
	}
	validJWT := jwt(map[string]any{"exp": now.Add(time.Hour).Unix()})
	write(t, path, `{
		"https://auth.x.ai::expired":{"key":"old","expires_at":"2026-08-07T11:59:00Z","create_time":"2026-08-07T11:00:00Z"},
		"https://accounts.x.ai/sign-in":{"key":"`+validJWT+`","create_time":"2026-08-01T00:00:00Z"}
	}`)
	if _, err := s.Fetch(context.Background(), Grok); err != nil {
		t.Fatalf("valid JWT fallback: %v", err)
	}
	if headers.Get("Authorization") != "Bearer "+validJWT {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
}

func TestXAIOmittedCreditUsagePercentIsZeroWhenPeriodPresent(t *testing.T) {
	body := `{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-08-06T11:39:26.268+00:00","end":"2026-08-13T11:39:26.268+00:00"}}}`
	base, _ := server(t, map[string]func(http.ResponseWriter){
		"/v1/billing":  func(w http.ResponseWriter) { reply(200, body)(w) },
		"/v1/settings": reply(200, `{"subscription_tier_display":"SuperGrok"}`),
	})
	s := source(t, Grok, base)
	write(t, filepath.Join(s.Home, ".grok", "auth.json"),
		`{"https://auth.x.ai::client":{"key":"grok-token","expires_at":"2026-08-07T14:00:00Z"}}`)
	u, err := s.Fetch(context.Background(), Grok)
	if err != nil {
		t.Fatal(err)
	}
	wantReset := time.Date(2026, 8, 13, 11, 39, 26, 268000000, time.UTC)
	if len(u.Windows) != 1 || u.Windows[0].Percent != 0 || u.Windows[0].Minutes != week || !u.Windows[0].ResetsAt.Equal(wantReset) {
		t.Fatalf("usage %+v", u)
	}
	// Neither creditUsagePercent nor currentPeriod still reports an error.
	body = `{"config":{}}`
	if _, err := s.Fetch(context.Background(), Grok); err == nil {
		t.Fatal("expected error when neither creditUsagePercent nor currentPeriod is present")
	}
}

func TestGrokProviderAndModelMapping(t *testing.T) {
	if !slices.Contains(Providers, Grok) {
		t.Fatalf("Providers %v does not contain Grok", Providers)
	}
	if Grok.Name() != "Grok Build" {
		t.Fatalf("Name = %q", Grok.Name())
	}
	if Grok.UsagePage() != "https://grok.com/?_s=usage" {
		t.Fatalf("UsagePage = %q", Grok.UsagePage())
	}
	if p, ok := For(agent.Model{Tool: agent.Grok, ID: "grok-4"}); !ok || p != Grok {
		t.Fatalf("For(agent.Grok) = %q, %v", p, ok)
	}
	if p, ok := For(agent.Model{Tool: agent.Pi, Provider: "xai", ID: "grok-4"}); !ok || p != PiXAI {
		t.Fatalf("For(agent.Pi xai) = %q, %v", p, ok)
	}
}

func TestErrorMessageFallback(t *testing.T) {
	body := `{"code":"unauthenticated","message":"Not logged in"}`
	if got := errorMessage([]byte(body)); got != "Not logged in" {
		t.Fatalf("message = %q", got)
	}
}

func jsonMillis(t time.Time) string {
	data, _ := json.Marshal(t.UnixMilli())
	return string(data)
}

func jwt(claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func TestUsagePages(t *testing.T) {
	for _, p := range Providers {
		if !strings.HasPrefix(p.UsagePage(), "https://") {
			t.Errorf("%s usage page = %q", p, p.UsagePage())
		}
	}
	if got := Antigravity.UsagePage(); got != "https://gemini.google.com/usage" {
		t.Errorf("Antigravity usage page = %q", got)
	}
}

// antigravitySummaryBody is trimmed from a live AICode response captured
// on 2026-11-24.
const antigravitySummaryBody = `{"summary": {"response": {"groups": [
	{"displayName": "Gemini Models", "buckets": [
		{"bucketId": "gemini-weekly", "window": "weekly", "resetTime": "2026-08-14T09:00:00Z", "remainingFraction": 0.75},
		{"bucketId": "gemini-5h", "window": "5h", "resetTime": "2026-08-07T14:00:00Z"}]},
	{"displayName": "Claude and GPT models", "buckets": [
		{"bucketId": "3p-5h", "window": "5h", "resetTime": "2026-08-07T15:00:00Z", "remainingFraction": 1}]}
]}}}`

func antigravityKeychain(payload string) func(string) (string, error) {
	return func(service string) (string, error) {
		if service != "gemini" {
			return "", errors.New("missing")
		}
		return "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payload)), nil
	}
}

func TestAntigravityReadsGroupLimitsAndPlan(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/v1alpha/remote:getUserQuotaSummary": reply(200, antigravitySummaryBody),
		"/v1internal:loadCodeAssist":          reply(200, `{"currentTier":{"name":"Antigravity"},"paidTier":{"name":"Google AI Pro"}}`),
	})
	s := source(t, Antigravity, base)
	s.Keychain = antigravityKeychain(`{"token":{"access_token":"agy-token","expiry":"2026-08-07T14:00:00+01:00"},"auth_method":"consumer"}`)
	u, err := s.Fetch(context.Background(), Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	if got := headers.Get("Authorization"); got != "Bearer agy-token" {
		t.Fatalf("authorization %q", got)
	}
	if headers.Get("User-Agent") != "antigravity" {
		t.Fatalf("user agent %q", headers.Get("User-Agent"))
	}
	if u.Plan != "Google AI Pro" {
		t.Fatalf("plan %q", u.Plan)
	}
	want := []Window{
		{Minutes: week, Scope: "Gemini", Percent: 25, ResetsAt: time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC)},
		{Minutes: fiveHours, Scope: "Gemini", Percent: 100, ResetsAt: time.Date(2026, 8, 7, 14, 0, 0, 0, time.UTC)},
		{Minutes: fiveHours, Scope: "Claude and GPT", Percent: 0, ResetsAt: time.Date(2026, 8, 7, 15, 0, 0, 0, time.UTC)},
	}
	if len(u.Windows) != len(want) {
		t.Fatalf("windows %+v", u.Windows)
	}
	for i, w := range want {
		if got := u.Windows[i]; got != w {
			t.Fatalf("window %d = %+v, want %+v", i, got, w)
		}
	}
}

func TestAntigravityFallsBackToCodeAssist(t *testing.T) {
	base, _ := server(t, map[string]func(http.ResponseWriter){
		"/v1alpha/remote:getUserQuotaSummary": reply(403, `{"error":{"message":"not routed"}}`),
		"/v1internal:retrieveUserQuotaSummary": reply(200, `{"groups":[{"displayName":"Claude and GPT models",
			"buckets":[{"window":"weekly","resetTime":"2026-08-14T09:00:00Z","remainingFraction":0.5}]}]}`),
	})
	s := source(t, Antigravity, base)
	s.Keychain = antigravityKeychain(`{"token":{"access_token":"agy-token","expiry":"2026-08-07T14:00:00+01:00"}}`)
	u, err := s.Fetch(context.Background(), Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Windows) != 1 || u.Windows[0].Scope != "Claude and GPT" || u.Windows[0].Minutes != week || u.Windows[0].Percent != 50 || u.Plan != "" {
		t.Fatalf("usage %+v", u)
	}
}

func TestAntigravityReportsMissingAndExpiredLogins(t *testing.T) {
	s := source(t, Antigravity, "http://127.0.0.1:1")
	if _, err := s.Fetch(context.Background(), Antigravity); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("no keychain: %v", err)
	}
	s.Keychain = antigravityKeychain(`{"token":{"access_token":"old","expiry":"2026-08-07T11:59:00Z"}}`)
	if _, err := s.Fetch(context.Background(), Antigravity); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
}

func TestAntigravityReadsTheLoginFile(t *testing.T) {
	const (
		valid   = `{"token":{"access_token":"file-token","token_type":"Bearer","refresh_token":"refresh","expiry":"2026-08-07T14:00:00.633183+01:00","expires_in":3599},"auth_method":"consumer"}`
		expired = `{"token":{"access_token":"old-file","expiry":"2026-08-07T11:59:00Z"}}`
		unified = `{"token":{"access_token":"unified-token","token_type":"Bearer","refresh_token":"refresh","expiry":"2026-08-07T21:00:00.671080213+08:00"},"auth_method":"consumer","unified":true,"id_token_email":"user@example.com"}`
	)
	keychain := func(expiry string) func(string) (string, error) {
		return antigravityKeychain(`{"token":{"access_token":"keychain-token","expiry":"` + expiry + `"}}`)
	}
	raw := func(payload string) func(string) (string, error) {
		return func(string) (string, error) { return payload, nil }
	}
	const later, earlier = "2026-08-07T13:00:00Z", "2026-08-07T11:59:00Z"
	for _, test := range []struct {
		name     string
		keychain func(string) (string, error)
		unified  string
		file     string
		want     string
		err      error
	}{
		{name: "file without a keychain", file: valid, want: "file-token"},
		{name: "file when the keychain has no login", keychain: func(string) (string, error) { return "", errors.New("missing") }, file: valid, want: "file-token"},
		{name: "file when the keychain expired", keychain: keychain(earlier), file: valid, want: "file-token"},
		{name: "file when the keychain is corrupt", keychain: raw("go-keyring-base64:%"), file: valid, want: "file-token"},
		{name: "keychain before the file", keychain: keychain(later), file: valid, want: "keychain-token"},
		{name: "keychain when the file is corrupt", keychain: keychain(later), file: `{"token":`, want: "keychain-token"},
		{name: "unified file alone", unified: unified, want: "unified-token"},
		{name: "unified file before the older one", unified: unified, file: valid, want: "unified-token"},
		{name: "older file when the unified one expired", unified: expired, file: valid, want: "file-token"},
		{name: "older file when the unified one is corrupt", unified: `{"token":`, file: valid, want: "file-token"},
		{name: "keychain before the unified file", keychain: keychain(later), unified: unified, want: "keychain-token"},
		{name: "both expired", keychain: keychain(earlier), file: expired, err: ErrExpired},
		{name: "neither", err: ErrNoCredentials},
		{name: "corrupt file", file: `{"token":`, err: ErrNoCredentials},
		{name: "file without a token", file: `{"auth_method":"consumer"}`, err: ErrNoCredentials},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, headers := server(t, map[string]func(http.ResponseWriter){
				"/v1alpha/remote:getUserQuotaSummary": reply(200, antigravitySummaryBody),
			})
			s := source(t, Antigravity, base)
			s.Keychain = test.keychain
			dir := filepath.Join(s.Home, ".gemini", "antigravity-cli")
			if test.unified != "" {
				write(t, filepath.Join(dir, "antigravity-oauth-token-unified"), test.unified)
			}
			if test.file != "" {
				write(t, filepath.Join(dir, "antigravity-oauth-token"), test.file)
			}
			_, err := s.Fetch(context.Background(), Antigravity)
			if !errors.Is(err, test.err) {
				t.Fatalf("err = %v, want %v", err, test.err)
			}
			if test.want != "" && headers.Get("Authorization") != "Bearer "+test.want {
				t.Fatalf("authorization %q, want %q", headers.Get("Authorization"), test.want)
			}
		})
	}
}

func TestAntigravityModelsUseItsAccount(t *testing.T) {
	if p, ok := For(agent.Model{Tool: agent.Antigravity, ID: "claude-opus-5-5-low"}); !ok || p != Antigravity {
		t.Fatalf("For = %q, %v", p, ok)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBillingUsesExplicitEndpointAndKeyOnly(t *testing.T) {
	routes := map[string]func(http.ResponseWriter){
		"/v1/dashboard/billing/subscription": reply(200, `{"hard_limit_usd":30}`),
		"/v1/dashboard/billing/usage":        reply(200, `{"total_usage":1250}`),
	}
	base, headers := server(t, routes)
	home := t.TempDir()
	// Local CLI credentials and env vars must never be read by Billing.
	write(t, filepath.Join(home, ".config", "everyapi", "credentials.json"), `{"api_base":"`+base+`","access_token":"cli-token","user_id":7}`)
	s := Source{Home: home, Env: []string{"EVERYAPI_API_KEY=env-key"}}
	if _, err := s.Billing(context.Background(), base+"/v1", "   "); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty key err = %v, want ErrNoCredentials", err)
	}
	// Trims whitespace, trailing slashes and /chat/completions.
	u, err := s.Billing(context.Background(), "  "+base+"/v1/chat/completions/  ", " sk-direct ")
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer sk-direct" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "17.50"}) {
		t.Fatalf("limited balance = %+v", u.Balances)
	}
	// Overspent clamps remaining balance to 0.00.
	routes["/v1/dashboard/billing/usage"] = reply(200, `{"total_usage":4500}`)
	u, err = s.Billing(context.Background(), base+"/v1/", "sk-direct")
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "0.00"}) {
		t.Fatalf("overspent balance = %+v, %v", u.Balances, err)
	}
	// Unlimited limit reports amount spent.
	routes["/v1/dashboard/billing/subscription"] = reply(200, `{"hard_limit_usd":100000000}`)
	routes["/v1/dashboard/billing/usage"] = reply(200, `{"total_usage":4215}`)
	u, err = s.Billing(context.Background(), base+"/v1", "sk-direct")
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "42.15", Spent: true}) {
		t.Fatalf("unlimited balance = %+v, %v", u.Balances, err)
	}
	// Default base URL is https://api.everyapi.ai/v1 when empty.
	var seen []string
	s.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		body := `{"hard_limit_usd":10}`
		if strings.HasSuffix(r.URL.Path, "/usage") {
			body = `{"total_usage":250}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	u, err = s.Billing(context.Background(), "", "sk-default")
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "7.50"}) {
		t.Fatalf("default base balance = %+v, %v", u.Balances, err)
	}
	if len(seen) != 2 || seen[0] != "https://api.everyapi.ai/v1/dashboard/billing/subscription" || seen[1] != "https://api.everyapi.ai/v1/dashboard/billing/usage" {
		t.Fatalf("default URLs = %v", seen)
	}
}

func TestDeepSeekBalanceUsesExplicitEndpointAndKeyOnly(t *testing.T) {
	base, headers := server(t, map[string]func(http.ResponseWriter){
		"/user/balance": reply(200, `{"balance_infos":[{"currency":"CNY","total_balance":"42.5"}]}`),
	})
	home := t.TempDir()
	// Local pi auth and env vars must never be read by DeepSeekBalance.
	write(t, filepath.Join(home, ".pi", "agent", "auth.json"), `{"deepseek":{"type":"api_key","key":"pi-key"}}`)
	s := Source{Home: home, Env: []string{"DEEPSEEK_API_KEY=env-key"}}
	if _, err := s.DeepSeekBalance(context.Background(), base, " \t "); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty key err = %v, want ErrNoCredentials", err)
	}
	u, err := s.DeepSeekBalance(context.Background(), " "+base+"/chat/completions/ ", " sk-ds ")
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer sk-ds" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "CNY", Amount: "42.50"}) {
		t.Fatalf("balances = %+v", u.Balances)
	}
	// Default base URL is https://api.deepseek.com when empty.
	var gotURL string
	s.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.String()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"balance_infos":[{"currency":"USD","total_balance":"5"}]}`)), Header: http.Header{}}, nil
	})}
	u, err = s.DeepSeekBalance(context.Background(), "", "sk-ds")
	if err != nil || gotURL != "https://api.deepseek.com/user/balance" || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "5.00"}) {
		t.Fatalf("default deepseek = %+v, url=%q, err=%v", u.Balances, gotURL, err)
	}
}

func TestEveryAPIBalanceUsesExplicitEndpointAndKeyOnly(t *testing.T) {
	routes := map[string]func(http.ResponseWriter){
		"/api/usage/account": reply(200, `{"success":true,"data":{"quota":1000000,"wallet":{"quota":6170000,"currency":"USD"}}}`),
	}
	base, headers := server(t, routes)
	home := t.TempDir()
	// Local CLI credentials and env vars must never be read by EveryAPIBalance.
	write(t, filepath.Join(home, ".config", "everyapi", "credentials.json"), `{"api_base":"`+base+`","access_token":"cli-token","relay_key":"cli-relay","user_id":7}`)
	s := Source{Home: home, Env: []string{"EVERYAPI_API_KEY=env-key"}}
	if _, err := s.EveryAPIBalance(context.Background(), base+"/v1", " \t "); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty key err = %v, want ErrNoCredentials", err)
	}
	// Trims whitespace, trailing slashes, /chat/completions and /v1.
	u, err := s.EveryAPIBalance(context.Background(), "  "+base+"/v1/chat/completions/  ", " sk-direct ")
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get("Authorization") != "Bearer sk-direct" {
		t.Fatalf("authorization %q", headers.Get("Authorization"))
	}
	if len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "12.34"}) {
		t.Fatalf("wallet balance = %+v", u.Balances)
	}
	// Also trims /v1 directly and respects pricing.quota_per_unit and wallet currency.
	routes["/api/usage/account"] = reply(200, `{"success":true,"data":{"wallet":{"quota":500000,"currency":"CNY"},"pricing":{"quota_per_unit":100000}}}`)
	u, err = s.EveryAPIBalance(context.Background(), base+"/v1/", "sk-direct")
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "CNY", Amount: "5.00"}) {
		t.Fatalf("custom pricing balance = %+v, %v", u.Balances, err)
	}
	// Falls back to data.quota and USD when wallet is absent.
	routes["/api/usage/account"] = reply(200, `{"success":true,"data":{"quota":2500000}}`)
	u, err = s.EveryAPIBalance(context.Background(), base, "sk-direct")
	if err != nil || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "5.00"}) {
		t.Fatalf("data.quota fallback = %+v, %v", u.Balances, err)
	}
	// Missing wallet and quota reports an error.
	routes["/api/usage/account"] = reply(200, `{"success":true,"data":{}}`)
	if _, err := s.EveryAPIBalance(context.Background(), base, "sk-direct"); err == nil {
		t.Fatal("expected error when wallet and quota are missing")
	}
	routes["/api/usage/account"] = reply(200, `{"success":true,"data":{"wallet":{},"quota":6170000}}`)
	if _, err := s.EveryAPIBalance(context.Background(), base, "sk-direct"); err == nil {
		t.Fatal("expected error when wallet is present without quota")
	}
	// success: false returns 401 StatusError with trimmed message.
	routes["/api/usage/account"] = reply(200, `{"success":false,"message":" bad api key "}`)
	var status *StatusError
	if _, err := s.EveryAPIBalance(context.Background(), base, "sk-direct"); !errors.As(err, &status) || status.Status != http.StatusUnauthorized || status.Message != "bad api key" {
		t.Fatalf("success false err = %#v", err)
	}
	// Default origin is https://api.everyapi.ai when baseURL is empty.
	var gotURL string
	s.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.String()
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"success":true,"data":{"wallet":{"quota":6170000}}}`)),
			Header:     http.Header{},
		}, nil
	})}
	u, err = s.EveryAPIBalance(context.Background(), "", "sk-default")
	if err != nil || gotURL != "https://api.everyapi.ai/api/usage/account" || len(u.Balances) != 1 || u.Balances[0] != (Balance{Currency: "USD", Amount: "12.34"}) {
		t.Fatalf("default everyapi = %+v, url=%q, err=%v", u.Balances, gotURL, err)
	}
}
