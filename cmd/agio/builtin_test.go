package main

import (
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/agent/builtin"
	"github.com/oneo-me/nsgo-agio/chatview"
	"github.com/oneo-me/nsgo-agio/host"
)

func TestBuiltinAgentSeparatelyAddsProviderModels(t *testing.T) {
	st := &store[settings]{s: settings{
		Language: "zh-Hans",
		Providers: []modelProvider{
			{ID: "a-builtin", Agent: agent.Builtin},
			{
				ID: "p1", Name: "OpenAI", BaseURL: "https://api.example.com/v1", APIKey: "sk-test",
				Models: []providerModel{
					{ID: "m-mini", Model: "gpt-5-mini"},
					{ID: "m-pro", Model: "gpt-5.4"},
				},
			},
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

	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "zh-Hans" }))
		a.discover = h.Discover
		return chatview.App{
			Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category,
		}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))

	// Initially, models in Model services are NOT automatically added to the built-in agent.
	app.WaitUntil(5*time.Second, func() bool { return !h.State().Discovering })
	if got := h.State().Models(); len(got) != 0 {
		t.Fatalf("expected 0 built-in models initially, got %+v", got)
	}

	app.Press("id:open-settings")
	app.WaitFor("text:"+agent.Builtin.Name(), 5*time.Second)
	app.Press("text:" + agent.Builtin.Name())
	app.WaitFor("role:button 添加模型", 5*time.Second)

	// Add only gpt-5.4 (leaving gpt-5-mini out).
	app.Press("role:button 添加模型")
	app.WaitFor("text:OpenAI · gpt-5.4", 5*time.Second)
	app.Press("text:OpenAI · gpt-5.4")

	app.WaitUntil(5*time.Second, func() bool {
		models := h.State().Models()
		return len(models) == 1 && models[0].Tool == agent.Builtin && models[0].Name == "gpt-5.4"
	})

	// Removing it removes it from both settings and host catalog.
	app.Press("role:button 移除 OpenAI · gpt-5.4")
	app.WaitUntil(5*time.Second, func() bool {
		return len(st.get().BuiltinModels) == 0 && len(h.State().Models()) == 0
	})
}

func TestParseAndFormatContextWindow(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
		fmt  string
	}{
		{"", 0, true, ""},
		{"128k", 128_000, true, "128k"},
		{"1M", 1_000_000, true, "1m"},
		{"200,000", 200_000, true, "200k"},
		{"131072", 131_072, true, "131072"},
		{"abc", 0, false, ""},
		{"-10", 0, false, ""},
	}
	for _, tc := range cases {
		got, ok := parseContextWindowInput(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseContextWindowInput(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
		if ok {
			if f := formatContextWindowInput(got); f != tc.fmt {
				t.Errorf("formatContextWindowInput(%d) = %q, want %q", got, f, tc.fmt)
			}
		}
	}
}
