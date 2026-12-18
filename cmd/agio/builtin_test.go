package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/builtin"
	"github.com/nsgo-dev/nsgo-agio/chatview"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
	"go.yaml.in/yaml/v3"
)

func TestBuiltinAgentInlineConfig(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":[{"id":"gpt-5-mini"},{"id":"gpt-5.4"}]}`))
	}))
	defer server.Close()

	// No other model service exists; built-in Agio configures name, URL,
	// API key and models directly on its own page.
	st := &store[settings]{s: settings{
		Language: "zh-Hans",
		Providers: []modelProvider{
			{ID: "a-builtin", Agent: agent.Builtin},
		},
	}}
	h := host.New(host.Options{
		Env:   []string{},
		Tools: []agent.Tool{agent.Builtin},
		Drivers: map[agent.Tool]agent.Driver{
			agent.Builtin: &builtin.Driver{
				SessionsDir: t.TempDir(),
				Models:      func() []builtin.ModelConfig { return st.get().builtinModelConfigs() },
			},
		},
		Home: t.TempDir(),
	})
	t.Cleanup(func() { h.Close() })

	// Waits read the model the settings follow, which the UI loop refreshes
	// after the host, so a press never lands on a page about to be rebuilt.
	var m *chatview.Model
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m = chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "zh-Hans" }))
		a.discover = h.Discover
		return chatview.App{
			Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category,
		}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))

	app.WaitUntil(5*time.Second, func() bool { return !m.State().Discovering })
	if got := m.State().Models(); len(got) != 0 {
		t.Fatalf("expected 0 built-in models initially, got %+v", got)
	}

	app.Press("id:open-settings")
	app.WaitFor("text:"+agent.Builtin.Name(), 5*time.Second)
	app.Press("text:" + agent.Builtin.Name())
	app.WaitFor("text:提供商名称", 5*time.Second)
	app.WaitFor("text:Base URL", 5*time.Second)
	app.WaitFor("text:API 密钥", 5*time.Second)

	// Configure name, Base URL and API key directly, then fetch models.
	baseURL := server.URL + "/v1"
	app.Type("role:textbox 提供商名称", "OpenAI")
	app.Type("role:textbox Base URL", baseURL)
	app.Type("role:textbox API 密钥", "sk-inline")
	app.WaitUntil(5*time.Second, func() bool {
		p := st.get().Providers[0]
		return p.Name == "OpenAI" && p.BaseURL == baseURL && p.APIKey == "sk-inline"
	})

	app.Press("id:fetch-models")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[0].Models) == 2 })
	if authHeader != "Bearer sk-inline" {
		t.Fatalf("fetch Authorization = %q, want Bearer sk-inline", authHeader)
	}

	// Models fetched start off, offered once the user turns them on.
	if slices.ContainsFunc(st.get().Providers[0].Models, func(pm providerModel) bool { return !pm.Disabled }) {
		t.Fatalf("models fetched start on: %+v", st.get().Providers[0].Models)
	}
	for i, pm := range st.get().Providers[0].Models {
		app.Press("id:model-" + pm.ID)
		app.WaitUntil(5*time.Second, func() bool { return len(m.State().Models()) == i+1 })
	}
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(models) == 2 && models[0].Tool == agent.Builtin && models[0].Provider == "OpenAI" && models[0].Name == "gpt-5-mini" && models[1].Name == "gpt-5.4"
	})

	// Disabling a model removes it from the built-in catalog.
	miniID := st.get().Providers[0].Models[0].ID
	app.Press("id:model-" + miniID)
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(models) == 1 && models[0].Name == "gpt-5.4"
	})
	app.WaitFor("text:模型 · 1/2 已启用", 5*time.Second)

	// Adding a custom model adds it directly to the built-in catalog.
	app.Press("id:add-model")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[0].Models) == 3 })
	app.Type("role:textbox 模型 ID", "my-local-model")
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(models) == 2 && models[1].Name == "my-local-model"
	})

	cfgs := st.get().builtinModelConfigs()
	if len(cfgs) != 2 || cfgs[0].Provider != "OpenAI" || cfgs[0].BaseURL != baseURL || cfgs[0].APIKey != "sk-inline" || cfgs[0].Model != "gpt-5.4" || cfgs[0].ContextWindow == 0 || cfgs[1].Model != "my-local-model" || cfgs[1].ContextWindow != 0 {
		t.Fatalf("unexpected builtinModelConfigs: %+v", cfgs)
	}

	// Removing a model removes it from both settings and host catalog.
	proID := st.get().Providers[0].Models[1].ID
	app.Press("id:remove-model-" + proID)
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(models) == 1 && models[0].Name == "my-local-model"
	})

	// A second built-in provider can be added with its own name and models;
	// removing one keeps the other enabled, removing the last disables the tool.
	app.Press("role:button 添加提供商")
	app.Press("role:menuitem " + agent.Builtin.Name())
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 2 })
	app.Type("role:textbox 提供商名称", "Local")
	app.Press("id:add-model")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[1].Models) == 1 })
	app.Type("role:textbox 模型 ID", "qwen-coder")
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(models) == 2 && models[0].Provider == "OpenAI" && models[1].Provider == "Local" && models[1].Name == "qwen-coder"
	})

	// Remove the second built-in provider; the first stays enabled with its model.
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool {
		models := m.State().Models()
		return len(st.get().Providers) == 1 && !m.State().Tools[0].Disabled && len(models) == 1 && models[0].Provider == "OpenAI"
	})

	// Remove the last built-in provider; the tool is now disabled.
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool {
		return len(st.get().Providers) == 0 && m.State().Tools[0].Disabled
	})
}

func TestBuiltinModelConfigsIgnoresOtherServices(t *testing.T) {
	s := settings{
		Providers: []modelProvider{
			{
				ID: "svc", Name: "OpenAI", BaseURL: "https://other.example/v1", APIKey: "sk-other",
				Models: []providerModel{{ID: "m1", Model: "gpt-5-mini"}},
			},
			{
				ID: "a-builtin-1", Agent: agent.Builtin, Name: "Primary", BaseURL: "https://mine.example/v1", APIKey: "sk-mine",
				Models: []providerModel{
					{ID: "b1", Model: "model-a", Name: "Model A"},
					{ID: "b2", Model: "model-b", Disabled: true},
					{ID: "b3", Model: "   "},
				},
			},
			{
				ID: "a-builtin-2", Agent: agent.Builtin, BaseURL: "https://local.example/v1",
				Models: []providerModel{
					{ID: "b1", Model: "local-1"},
				},
			},
		},
	}
	got := s.builtinModelConfigs()
	if len(got) != 2 {
		t.Fatalf("got %d configs, want 2: %+v", len(got), got)
	}
	if got[0].ID != "a-builtin-1/b1" || got[0].Name != "Model A" || got[0].Model != "model-a" ||
		got[0].BaseURL != "https://mine.example/v1" || got[0].APIKey != "sk-mine" || got[0].Provider != "Primary" {
		t.Fatalf("unexpected first config: %+v", got[0])
	}
	if got[1].ID != "a-builtin-2/b1" || got[1].Name != "local-1" || got[1].Model != "local-1" ||
		got[1].BaseURL != "https://local.example/v1" || got[1].Provider != "" {
		t.Fatalf("unexpected second config: %+v", got[1])
	}
}

func TestEveryAPIServicesUseTheCLISignIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	every := modelProvider{ID: "e", Kind: everyAPIKind, Name: "EveryAPI"}
	other := modelProvider{ID: "o", Name: "OpenAI"}
	check := func(p modelProvider, wantURL, wantKey string) {
		t.Helper()
		if url, key := p.endpoint(); url != wantURL || key != wantKey {
			t.Fatalf("%s: %q, %q, want %q, %q", p.Name, url, key, wantURL, wantKey)
		}
	}
	check(every, "https://api.everyapi.ai/v1", "")
	check(other, "https://api.openai.com/v1", "")
	creds := filepath.Join(home, ".config", "everyapi", "credentials.json")
	os.MkdirAll(filepath.Dir(creds), 0o700)
	if err := os.WriteFile(creds, []byte(`{"api_base":"https://api-cn.everyapi.ai","relay_key":"sk-everyapi-relay"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	check(every, "https://api-cn.everyapi.ai/v1", "sk-everyapi-relay")
	check(other, "https://api.openai.com/v1", "")
	// A key written wins over the CLI's.
	every.APIKey = " sk-own "
	check(every, "https://api-cn.everyapi.ai/v1", "sk-own")
}

func TestBuiltinProviderConfigAPIHeadersContextWindowAndBackwardCompat(t *testing.T) {
	// Legacy YAML without api, headers, or context_window must default API to
	// openai-chat and look up context window from known model specs.
	legacyYAML := `
providers:
  - id: p-legacy
    agent: builtin
    name: OpenAI
    base_url: https://legacy.example/v1
    api_key: sk-old
    models:
      - id: m1
        model: gpt-5.4
  - id: p-anthropic
    agent: builtin
    name: Anthropic
    api: anthropic
    api_key: sk-ant
    headers:
      X-Custom: val1
    models:
      - id: c1
        model: claude-opus-4-6
        context_window: 500000
  - id: p-responses
    agent: builtin
    name: OpenAI Resp
    api: openai-responses
    base_url: https://resp.example/v1
    models:
      - id: r1
        model: gpt-5.4
  - id: p-gw
    agent: builtin
    name: Gateway
    api: gateway
    base_url: https://gw.example
    models:
      - id: g1
        model: claude-sonnet-4-6
`
	var s settings
	if err := yaml.Unmarshal([]byte(legacyYAML), &s); err != nil {
		t.Fatal(err)
	}
	cfgs := s.builtinModelConfigs()
	if len(cfgs) != 4 {
		t.Fatalf("got %d configs, want 4: %+v", len(cfgs), cfgs)
	}

	// 1. Legacy defaults to APIChat and spec lookup context window.
	if cfgs[0].API != builtin.APIChat || cfgs[0].BaseURL != "https://legacy.example/v1" || cfgs[0].ContextWindow <= 0 {
		t.Fatalf("legacy config = %+v", cfgs[0])
	}
	// 2. Anthropic gets default Anthropic BaseURL, explicit ContextWindow override, and cloned Headers.
	if cfgs[1].API != builtin.APIAnthropic || cfgs[1].BaseURL != builtin.DefaultAnthropicBaseURL ||
		cfgs[1].ContextWindow != 500000 || cfgs[1].Headers["X-Custom"] != "val1" {
		t.Fatalf("anthropic config = %+v", cfgs[1])
	}
	cfgs[1].Headers["X-Custom"] = "mutated"
	if s.Providers[1].Headers["X-Custom"] != "val1" {
		t.Fatalf("mutating ModelConfig.Headers leaked back into settings")
	}
	// 3. Responses API preserved.
	if cfgs[2].API != builtin.APIResponses || cfgs[2].BaseURL != "https://resp.example/v1" {
		t.Fatalf("responses config = %+v", cfgs[2])
	}
	// 4. Gateway API preserved.
	if cfgs[3].API != builtin.APIGateway || cfgs[3].BaseURL != "https://gw.example" {
		t.Fatalf("gateway config = %+v", cfgs[3])
	}

	// Round-trip YAML serialization preserves new fields.
	out, err := yaml.Marshal(&s)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip settings
	if err := yaml.Unmarshal(out, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.Providers[1].API != string(builtin.APIAnthropic) ||
		roundTrip.Providers[1].Headers["X-Custom"] != "val1" ||
		roundTrip.Providers[1].Models[0].ContextWindow != 500000 {
		t.Fatalf("YAML round-trip lost fields: %+v", roundTrip.Providers[1])
	}
}
