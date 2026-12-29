package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/chatview"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
	"github.com/nsgo-dev/nsgo/ui"
)

func TestSettingsApplyTheLanguageAndKeepProviders(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{Language: "zh-Hans"}}
	var m *chatview.Model
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m = chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		return chatview.App{Model: m, Dir: t.TempDir(),
			Header: a.launchButtons, Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category,
			QuotaEnabled: a.quotaEnabled, AltShortcuts: a.altShortcuts}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	settled := func(disabled bool) bool {
		s, hs := m.State(), h.State()
		return !hs.Discovering && hs.Tools[0].Disabled == disabled &&
			!s.Discovering && s.Tools[0].Disabled == disabled && s.Tools[0].Ready() == hs.Tools[0].Ready()
	}
	app.Press("id:open-settings")
	app.WaitFor("text:语言", 5*time.Second)
	// Privacy ends the list under a section of its own, and no provider
	// shows until one is added.
	app.WaitFor("text:关于", 5*time.Second)
	app.WaitFor("text:未添加提供商", 5*time.Second)
	// An agent added is looked for and offered; its page's title removes
	// it beside the close button.
	app.Press("role:button 添加提供商")
	for _, name := range []string{"Claude Code", "DeepSeek", "EveryAPI", "OpenAI 兼容"} {
		if !drawsIcon(app.Find("role:menuitem " + name)) {
			t.Fatalf("the add menu's %s has no mark", name)
		}
	}
	app.Press("text:Claude Code")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 1 && st.get().Providers[0].Agent == agent.Claude })
	app.WaitUntil(5*time.Second, func() bool { return settled(false) })
	app.WaitFor("id:remove-provider", 5*time.Second)
	app.WaitFor("id:settings-close", 5*time.Second)
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 0 && settled(true) })
	app.Press("role:button 添加提供商")
	app.Press("text:OpenAI 兼容")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 1 })
	app.WaitFor("text:Base URL", 5*time.Second)
	app.Press("id:add-model")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[0].Models) == 1 })
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 0 })
	app.Press("role:button 添加提供商")
	app.Press("text:EveryAPI")
	app.WaitUntil(5*time.Second, func() bool {
		ps := st.get().Providers
		return len(ps) == 1 && ps[0].Kind == everyAPIKind && ps[0].url() == "https://api.everyapi.ai/v1" && len(ps[0].Models) == 1 && ps[0].Models[0].Model == "gpt-image-2"
	})
	app.WaitFor("text:模型 · 0/1 已启用", 5*time.Second)
	if app.Exists("text:Base URL") {
		t.Fatal("EveryAPI showed a Base URL field")
	}
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 0 })
	app.Press("text:通用")
	app.Press("role:combobox 语言偏好")
	app.Press("text:English")
	app.WaitFor("text:Theme", 5*time.Second)
	if st.get().Language != "en" {
		t.Fatalf("kept language %q, want en", st.get().Language)
	}
}

// TestRemoveProviderRemovesThePageShown removes the provider whose page
// is shown, though the title holding the button is built on another page.
func TestRemoveProviderRemovesThePageShown(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{
		Language: "en",
		Providers: []modelProvider{
			{ID: "a", Name: "First"},
			{ID: "b", Name: "Second"},
			{ID: "c", Name: "Third"},
		},
	}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		return chatview.App{Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	app.Press("id:open-settings")
	app.WaitFor("text:Second", 5*time.Second)
	app.Press("text:Second")
	app.WaitFor("id:remove-provider", 5*time.Second)
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 2 })
	if ids := []string{st.get().Providers[0].ID, st.get().Providers[1].ID}; !slices.Equal(ids, []string{"a", "c"}) {
		t.Fatalf("kept providers %v, want a and c", ids)
	}
	// The page goes on to the one listed in its place; going to another
	// removes that one.
	app.Press("text:First")
	app.Press("id:remove-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers) == 1 })
	if id := st.get().Providers[0].ID; id != "c" {
		t.Fatalf("kept provider %s, want c", id)
	}
}

// TestASecondEnterLeavesTheNextItem presses Enter twice on each button of
// the settings removing an item, which removes only its own.
func TestASecondEnterLeavesTheNextItem(t *testing.T) {
	providers := func(s settings) int { return len(s.Providers) }
	for _, tc := range []struct {
		name   string
		open   []string
		button string
		count  func(settings) int
	}{
		{"provider", []string{"text:First"}, "id:remove-provider", providers},
		// The page goes back to the one the title was first built on.
		{"last provider", []string{"text:Second", "text:Third"}, "id:remove-provider", providers},
		{"provider's model", []string{"text:First"}, "id:remove-model-m1", func(s settings) int { return len(s.Providers[1].Models) }},
		{"Pi provider", nil, "id:remove-pi-provider-p1", func(s settings) int { return len(s.Pi) }},
		{"Pi model", nil, "id:remove-pi-model-q1", func(s settings) int { return len(s.Pi[0].Models) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Pi}, Disabled: []agent.Tool{agent.Pi},
				Drivers: map[agent.Tool]agent.Driver{agent.Pi: &fakeagent.Driver{}}, Home: t.TempDir()})
			t.Cleanup(func() { h.Close() })
			st := &store[settings]{s: settings{
				Language: "en",
				Providers: []modelProvider{
					{ID: "pi", Agent: agent.Pi},
					{ID: "a", Name: "First", Models: []providerModel{{ID: "m1", Model: "one"}, {ID: "m2", Model: "two"}, {ID: "m3", Model: "three"}}},
					{ID: "b", Name: "Second"},
					{ID: "c", Name: "Third"},
				},
				Pi: []piProvider{
					{ID: "p1", Name: "one", API: piAPIs[0], Models: []piModel{{ID: "q1", Model: "one"}, {ID: "q2", Model: "two"}, {ID: "q3", Model: "three"}}},
					{ID: "p2", Name: "two", API: piAPIs[0]},
					{ID: "p3", Name: "three", API: piAPIs[0]},
				},
			}}
			app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
				m := chatview.Bind(cx, h)
				a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
				a.category.Set(providerCategory("pi"))
				return chatview.App{Model: m, Dir: t.TempDir(),
					Settings: a.settingsCategories, SettingsKey: a.settingsKey,
					SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
			}, nsgotest.Size(minWindowWidth, minWindowHeight), nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}))
			app.Press("id:open-settings")
			for _, page := range tc.open {
				app.WaitFor(page, 5*time.Second)
				app.Press(page)
			}
			app.WaitFor(tc.button, 5*time.Second)
			want := tc.count(st.get()) - 1
			app.Focus(tc.button)
			for _, press := range []string{"first", "second"} {
				app.Key("Enter")
				app.Settle()
				if n := tc.count(st.get()); n != want {
					t.Fatalf("the %s Enter left %d, want %d", press, n, want)
				}
			}
		})
	}
}

// TestOnlyAgentsAddedRun turns off the agents not added as providers.
func TestOnlyAgentsAddedRun(t *testing.T) {
	var s settings
	if len(s.disabledAgents()) != len(agent.Tools) {
		t.Fatalf("%d agents off with no providers, want all", len(s.disabledAgents()))
	}
	s.addAgent(agent.Claude)
	if slices.Contains(s.disabledAgents(), agent.Claude) || len(s.disabledAgents()) != len(agent.Tools)-1 {
		t.Fatalf("agents off %q after adding Claude Code", s.disabledAgents())
	}
}

// TestServicesModels keeps the models a service lists once each, and names
// tasks only with services' models turned on.
func TestServicesModels(t *testing.T) {
	var s settings
	id := s.addProvider(deepseekKind, "DeepSeek")
	p := s.Providers[0]
	if p.url() != "https://api.deepseek.com" || len(p.Models) != 2 || !p.Models[0].Fetched {
		t.Fatalf("DeepSeek starts as %+v", p)
	}
	if slices.ContainsFunc(p.Models, func(m providerModel) bool { return !m.Disabled }) {
		t.Fatalf("DeepSeek starts with models turned on: %+v", p.Models)
	}
	everyapi := s.addProvider(everyAPIKind, "EveryAPI")
	if p := s.Providers[1]; p.url() != "https://api.everyapi.ai/v1" || len(p.Models) != 1 || p.Models[0].Model != "gpt-image-2" || !p.Models[0].Fetched {
		t.Fatalf("EveryAPI starts as %+v", p)
	}
	s.NamingModel = modelReference{Provider: everyapi, Model: s.Providers[1].Models[0].ID}
	s.removeProvider(everyapi)
	if s.NamingModel != (modelReference{}) {
		t.Fatal("the naming model outlived its EveryAPI provider")
	}
	s.fetchedModels(id, []string{"deepseek-chat", "deepseek-v4"})
	if got := len(s.Providers[0].Models); got != 2 {
		t.Fatalf("%d models after fetching, want 2", got)
	}
	model := s.Providers[0].Models[1].ID
	s.NamingModel = modelReference{Provider: id, Model: model}
	if _, _, ok := s.providerModel(s.NamingModel); ok {
		t.Fatal("a model fetched names tasks before it is turned on")
	}
	s.editProviderModel(id, model, func(m *providerModel) { m.Disabled = false })
	if _, _, ok := s.providerModel(s.NamingModel); !ok {
		t.Fatal("a service's model turned on does not name tasks")
	}
	s.editProviderModel(id, model, func(m *providerModel) { m.Disabled = true })
	if _, _, ok := s.providerModel(s.NamingModel); ok {
		t.Fatal("a model turned off names tasks")
	}
	agentID := s.addAgent(agent.Claude)
	if s.addAgent(agent.Claude) != agentID || len(s.addedAgents()) != 1 {
		t.Fatal("an agent was added twice")
	}
	if _, _, ok := s.providerModel(modelReference{Provider: agentID}); ok {
		t.Fatal("an agent names tasks")
	}
	s.removeProviderModel(id, model)
	if s.NamingModel != (modelReference{}) {
		t.Fatalf("naming kept the model removed: %+v", s.NamingModel)
	}
}

// TestRefetchModels replaces the models fetched before with those listed
// now, keeping the names and switches of those still listed and the
// user's own models, adding new ones turned off, and forgets the settings
// using one gone.
func TestRefetchModels(t *testing.T) {
	var s settings
	id := s.addProvider("", "OpenRouter")
	custom := s.addProviderModel(id)
	s.editProviderModel(id, custom, func(m *providerModel) { m.Model = "kimi-k2" })
	s.fetchedModels(id, []string{"gpt-5-mini", "qwen3-coder"})
	models := s.Providers[0].Models
	if len(models) != 3 || !models[0].Fetched || !models[1].Fetched || models[2].ID != custom {
		t.Fatalf("models after fetching: %+v", models)
	}
	if !models[0].Disabled || !models[1].Disabled || models[2].Disabled {
		t.Fatalf("models fetched should start off and the user's own on: %+v", models)
	}
	kept, gone := models[0].ID, models[1].ID
	s.editProviderModel(id, kept, func(m *providerModel) { m.Name = "GPT-5 mini" })
	s.NamingModel = modelReference{Provider: id, Model: gone}
	s.fetchedModels(id, []string{"gpt-5-mini", "deepseek-chat"})
	models = s.Providers[0].Models
	if len(models) != 3 {
		t.Fatalf("models after fetching again: %+v", models)
	}
	if m := models[0]; m.ID != kept || m.Name != "GPT-5 mini" || !m.Disabled {
		t.Fatalf("a model still listed lost its name or switch: %+v", m)
	}
	if m := models[1]; !m.Fetched || m.Model != "deepseek-chat" || !m.Disabled {
		t.Fatalf("a new model is %+v", m)
	}
	if models[2].ID != custom {
		t.Fatalf("the custom model moved or went: %+v", models)
	}
	if s.NamingModel != (modelReference{}) {
		t.Fatalf("naming kept a model no longer listed: %+v", s.NamingModel)
	}
}

// TestFetchModelsUI fetches models from a service endpoint and shows
// fetched badges and toggle switches in the provider page.
func TestFetchModelsUI(t *testing.T) {
	fail := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"message":"invalid key"}}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"gpt-5-mini"},{"id":"gpt-5.4"}]}`))
	}))
	defer server.Close()

	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{
		Language:  "en",
		Providers: []modelProvider{{ID: "p1", Name: "OpenRouter", BaseURL: server.URL + "/v1", APIKey: "sk-test"}},
	}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		return chatview.App{Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	app.Press("id:open-settings")
	app.Press("text:OpenRouter")
	app.WaitFor("id:fetch-models", 5*time.Second)
	app.Press("id:fetch-models")
	app.WaitFor("text:Failed to fetch models: 401 Unauthorized: invalid key", 5*time.Second)

	fail = false
	app.Press("id:fetch-models")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[0].Models) == 2 })
	app.WaitFor("text:Models · 0/2 enabled", 5*time.Second)
	id := st.get().Providers[0].Models[0].ID
	app.Press("id:model-" + id)
	app.WaitUntil(5*time.Second, func() bool { return !st.get().Providers[0].Models[0].Disabled })
	app.WaitFor("text:Models · 1/2 enabled", 5*time.Second)
}

// TestPiModelsOnPisPage edits the Pi models settings on pi's page.
func TestPiModelsOnPisPage(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Pi}, Disabled: []agent.Tool{agent.Pi},
		Drivers: map[agent.Tool]agent.Driver{agent.Pi: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	s := settings{Language: "en"}
	s.addAgent(agent.Pi)
	st := &store[settings]{s: s}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		return chatview.App{Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	app.Press("id:open-settings")
	app.Press("text:" + agent.Pi.Name())
	app.WaitFor("text:pi's models.json", 5*time.Second)
	app.Press("id:add-pi-provider")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Pi) == 1 })
	p := st.get().Pi[0]
	if p.API != piAPIs[0] {
		t.Fatalf("a new provider speaks %q", p.API)
	}
	app.WaitFor("id:add-pi-model-"+p.ID, 5*time.Second)
	app.Type("role:textbox Provider ID", "ollama")
	app.Press("id:add-pi-model-" + p.ID)
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Pi[0].Models) == 1 })
	app.Type("role:textbox Model ID", "qwen")
	app.Press("role:combobox API")
	app.Press("text:Anthropic Messages")
	app.WaitUntil(5*time.Second, func() bool {
		p := st.get().Pi[0]
		return p.Name == "ollama" && p.API == "anthropic-messages" && p.Models[0].Model == "qwen"
	})
	app.Press("id:remove-pi-model-" + st.get().Pi[0].Models[0].ID)
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Pi[0].Models) == 0 })
	app.Press("id:remove-pi-provider-" + p.ID)
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Pi) == 0 })
}

// TestColorSchemes keeps a scheme chosen for each appearance, which shows
// only in its own.
func TestColorSchemes(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{Appearance: "light"}}
	var accent func() core.Color
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		accent = func() core.Color { return core.Untracked(cx, cx.Palette).Accent }
		return chatview.App{Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	app.Press("id:open-settings")
	app.Press("text:Theme")
	app.WaitFor("text:Light colors", 5*time.Second)
	if len(lightSchemes) != 8 || len(darkSchemes) != 8 {
		t.Fatalf("%d light and %d dark schemes, want 8 of each", len(lightSchemes), len(darkSchemes))
	}
	app.Press("id:dark-scheme-dusk")
	if st.get().DarkScheme != "dusk" {
		t.Fatalf("dark scheme = %q, want dusk", st.get().DarkScheme)
	}
	if got := accent(); got != lightSchemes[0].Accent {
		t.Fatalf("accent = %x after a dark scheme in light, want the light one kept", got)
	}
	app.Press("id:light-scheme-meadow")
	if got, want := accent(), scheme(lightSchemes, "meadow").palette().Accent; got != want {
		t.Fatalf("accent = %x after Meadow, want %x", got, want)
	}
	// A scheme chosen under the pointer hears it leave, so it shows no
	// hover once another is chosen.
	app.Hover("id:light-scheme-sunset")
	app.Press("id:light-scheme-sunset")
	app.HoverOut()
	app.Press("id:light-scheme-lagoon")
	if got, want := app.Find("id:light-scheme-sunset").Style.Background, app.Find("id:light-scheme-citrus").Style.Background; got != want {
		t.Fatalf("Sunset's background = %v after leaving it and choosing Lagoon, want %v as unhovered", got, want)
	}
}

// TestLogoFollowsTheAccent draws the hero's logo in the scheme's accent.
func TestLogoFollowsTheAccent(t *testing.T) {
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		cx.SetTheme(theme(settings{LightScheme: "sunset"}))
		cx.SetAppearance(core.AppearanceLight)
		return core.View{Style: core.Style{Width: core.Pt(64), Height: core.Pt(64)}, Children: []core.Node{logo{}}}
	})
	want := scheme(lightSchemes, "sunset").Accent
	for _, op := range app.Find("logo").Children[0].Ops {
		if op.Color == want {
			return
		}
	}
	t.Fatalf("the bubble is not drawn in the accent %x", want)
}

// TestGrain scatters the grain behind the window once the settings turn it
// on, as strong as they say.
func TestGrain(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		return chatview.App{Model: m, Dir: t.TempDir(), Backdrop: a.grain(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	if app.Exists("grain") {
		t.Fatal("grain shows before the settings turn it on")
	}
	if st.get().grainAmount() != defaultGrain {
		t.Fatalf("grain strength = %d, want the default", st.get().grainAmount())
	}
	app.Press("id:open-settings")
	app.Press("text:Theme")
	app.Press("role:switch Background grain")
	if !st.get().Grain {
		t.Fatal("the switch left the grain off")
	}
	app.WaitFor("backdrop >> grain", 5*time.Second)
}

func TestSettingsSections(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude}, Disabled: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{}
	var categories []ui.SettingsCategory
	nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		categories = a.settingsCategories([]ui.SettingsCategory{{ID: "agents"}, {ID: "updates"}})
		return core.Group(nil)
	})
	sections := map[string]string{}
	for _, c := range categories {
		sections[c.ID] = c.Section
	}
	for id, want := range map[string]string{
		"general": "Application", "theme": "Application", "quotas": "Application",
		"naming": "Tasks", "alerts": "Tasks", "power": "Tasks", "tools": "Tasks",
		noProvidersCategory: "Providers",
		"privacy":           "About", "updates": "About",
	} {
		if sections[id] != want {
			t.Errorf("%s is under %q, want %q", id, sections[id], want)
		}
	}
	if _, ok := sections["agents"]; ok {
		t.Error("agents still has a separate page under Tasks")
	}
}

// TestSidebarQuotaRingsFollowExplicitQuotaSettings checks that unconfigured
// quotas stay hidden even when agents are added, and that enabling CLI
// accounts (including ones without credentials) or configured model services
// on the Quotas settings page shows their rings and balances.
func TestSidebarQuotaRingsFollowExplicitQuotaSettings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-gw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/dashboard/billing/subscription":
			fmt.Fprint(w, `{"hard_limit_usd":25}`)
		case "/v1/dashboard/billing/usage":
			fmt.Fprint(w, `{"total_usage":750}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	var s settings
	s.addAgent(agent.Claude)
	svcID := s.addProvider("", "My Gateway")
	s.editProvider(svcID, func(p *modelProvider) {
		p.BaseURL = srv.URL + "/v1"
		p.APIKey = "sk-gw"
	})
	st := &store[settings]{s: s}

	cliRead := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		switch p {
		case quota.Claude:
			return quota.Usage{Plan: "Pro", Windows: []quota.Window{{Minutes: 300, Percent: 20}}}, nil
		default:
			return quota.Usage{}, quota.ErrNoCredentials
		}
	}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers:   map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}},
		Home:      home,
		ReadQuota: quotaReader(home, st.get, cliRead),
		Quotas:    st.get().enabledQuotas(),
	})
	t.Cleanup(func() { h.Close() })

	var a *app
	uiApp := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a = newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "en" }))
		a.setQuotas = h.SetQuotas
		return chatview.App{Model: m, Dir: t.TempDir(),
			Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category,
			QuotaEnabled: a.quotaEnabled, QuotaInfo: a.quotaInfo}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))

	// Unconfigured quotas show no rings even though Claude is added as a provider.
	if uiApp.Exists("id:appearance") {
		t.Fatal("sidebar footer still shows the appearance menu")
	}
	if uiApp.Exists("id:quota-claude") || uiApp.Exists("id:quota-everyapi") {
		t.Fatal("unconfigured quotas should not show rings")
	}

	// Enable Claude, Codex (no credentials), and the OpenAI-compatible service
	// from the independent Quotas settings page.
	uiApp.Press("id:open-settings")
	uiApp.Press("text:Quotas")
	for _, id := range []string{
		"id:quota-switch-claude",
		"id:quota-switch-codex",
		"id:quota-switch-pi-codex",
		"id:quota-switch-grok",
		"id:quota-switch-pi-xai",
		"id:quota-switch-antigravity",
		"id:quota-switch-everyapi",
		"id:quota-switch-service-" + svcID,
	} {
		uiApp.WaitFor(id, 5*time.Second)
	}
	uiApp.Press("id:quota-switch-claude")
	uiApp.Press("id:quota-switch-codex")
	uiApp.Press("id:quota-switch-service-" + svcID)
	uiApp.Press("id:settings-close")

	svcRing := "id:quota-" + string(serviceQuotaProvider(svcID))
	uiApp.WaitFor("id:quota-claude", 5*time.Second)
	uiApp.WaitFor("id:quota-codex", 5*time.Second)
	uiApp.WaitFor(svcRing, 5*time.Second)

	// Codex has no credentials, yet its ring is visible and its popover asks to sign in.
	uiApp.Press("id:quota-codex")
	uiApp.WaitFor("text:Sign in again to read limits.", 5*time.Second)
	uiApp.Press("id:quota-codex")

	// The configured model service ring shows its display name and fetched billing balance.
	uiApp.Press(svcRing)
	uiApp.WaitFor("text:My Gateway", 5*time.Second)
	uiApp.WaitFor("text:$17.50", 5*time.Second)
	uiApp.Press(svcRing)

	// Disabling Claude and the service hides their rings immediately.
	uiApp.Post(func() {
		a.change(func(s *settings) {
			s.setQuotaAccount(quota.Claude, false)
			s.setQuotaService(svcID, false)
		})
	})
	uiApp.WaitUntil(5*time.Second, func() bool {
		return !uiApp.Exists("id:quota-claude") && !uiApp.Exists(svcRing) && uiApp.Exists("id:quota-codex")
	})
}

// drawsIcon reports whether v or a view in it draws an icon.
func drawsIcon(v *nsgotest.View) bool {
	if v.Kind.String() == "canvas" {
		return true
	}
	return slices.ContainsFunc(v.Children, drawsIcon)
}

// TestProviderSwitchTurnsAllItsModelsOnOrOff is on while any of a
// provider's models is, and turns all of them on or off, a service's in
// the settings and an agent's in the host.
func TestProviderSwitchTurnsAllItsModelsOnOrOff(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{Language: "zh-Hans", AgentsMigrated: true, Providers: []modelProvider{
		{ID: "a1", Agent: agent.Claude},
		{ID: "s1", Name: "Service", Models: []providerModel{{ID: "m1", Model: "one"}, {ID: "m2", Model: "two", Disabled: true}}},
	}}}
	var m *chatview.Model
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m = chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "zh-Hans" }))
		return chatview.App{Model: m, Dir: t.TempDir(), Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	modelsOn := func() []bool {
		var on []bool
		for _, p := range st.get().services() {
			for _, mo := range p.Models {
				on = append(on, !mo.Disabled)
			}
		}
		return on
	}
	// A provider whose models are all off is dimmed in the sidebar.
	faded := func(id string) bool {
		parts := app.Find("id:settings-nav-" + providerCategory(id)).Children
		return len(parts) == 2 && parts[0].Style.Opacity < 1 && parts[1].Style.Opacity < 1
	}
	app.Press("id:open-settings")
	app.Press("text:Service")
	app.WaitFor("id:provider-models", 5*time.Second)
	// One model on keeps the switch on, so pressing it turns them all off.
	app.Press("id:provider-models")
	app.WaitUntil(5*time.Second, func() bool { return slices.Equal(modelsOn(), []bool{false, false}) })
	app.WaitUntil(5*time.Second, func() bool { return faded("s1") })
	app.Press("id:provider-models")
	app.WaitUntil(5*time.Second, func() bool { return slices.Equal(modelsOn(), []bool{true, true}) })
	app.WaitUntil(5*time.Second, func() bool { return !faded("s1") })

	// The page follows the model, which the UI loop refreshes after the host.
	claude := func() agio.Tool { return m.State().Tools[0] }
	app.WaitUntil(5*time.Second, func() bool { return len(claude().Catalog.Models) > 0 })
	app.Press("text:Claude Code")
	app.Press("id:provider-models")
	app.WaitUntil(5*time.Second, func() bool { return len(claude().DisabledModels) == len(claude().Catalog.Models) })
	app.WaitUntil(5*time.Second, func() bool { return faded("a1") })
	app.Press("id:provider-models")
	app.WaitUntil(5*time.Second, func() bool { return len(claude().DisabledModels) == 0 })
	app.WaitUntil(5*time.Second, func() bool { return !faded("a1") })
}

// TestEditingModelsKeepsThePage removes and turns off a service's models
// without building the settings page again, which kept the page scrolled.
func TestEditingModelsKeepsThePage(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	var models []providerModel
	for i := range 12 {
		models = append(models, providerModel{ID: fmt.Sprint("m", i), Model: fmt.Sprint("model-", i), Fetched: true})
	}
	st := &store[settings]{s: settings{Language: "zh-Hans", AgentsMigrated: true, Providers: []modelProvider{{ID: "s1", Name: "Service", Models: models}}}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "zh-Hans" }))
		return chatview.App{Model: m, Dir: t.TempDir(), Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	offset := func() float32 {
		for v := app.Find("id:remove-model-m5").Parent; v != nil; v = v.Parent {
			if v.Kind == nsgotest.KindScroll {
				return float32(v.Offset.Y)
			}
		}
		t.Fatal("the models do not scroll")
		return 0
	}
	app.Press("id:open-settings")
	app.Press("text:Service")
	app.WaitFor("id:remove-model-m11", 5*time.Second)
	app.ScrollIntoView("id:remove-model-m8")
	before := offset()
	if before <= 0 {
		t.Fatalf("the page did not scroll: %v", before)
	}
	app.Press("id:remove-model-m10")
	app.WaitUntil(5*time.Second, func() bool { return len(st.get().Providers[0].Models) == 11 })
	app.WaitFor("text:模型 · 11/11 已启用", 5*time.Second)
	app.Press("id:model-m5")
	app.WaitFor("text:模型 · 10/11 已启用", 5*time.Second)
	if got := offset(); got != before {
		t.Fatalf("the page moved from %v to %v", before, got)
	}
	if app.Exists("id:remove-model-m10") {
		t.Fatal("the removed model's row stays")
	}
}

// TestGatewayModelsFollowTheEveryAPIProvider offers the models Claude Code lists through EveryAPI while an EveryAPI provider has them turned on.
func TestGatewayModelsFollowTheEveryAPIProvider(t *testing.T) {
	gateway := []agent.Model{
		{Tool: agent.Claude, ID: "claude-everyapi-kimi-k3-1", Name: "everyapi/kimi-k3", Provider: everyAPIKind},
		{Tool: agent.Claude, ID: "claude-everyapi-glm-5.3-2", Name: "everyapi/glm-5.3", Provider: everyAPIKind},
	}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{Models: gateway}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	st := &store[settings]{s: settings{Language: "zh-Hans", AgentsMigrated: true, Providers: []modelProvider{
		{ID: "a1", Agent: agent.Claude},
		{ID: "e1", Kind: everyAPIKind, Name: "EveryAPI", Models: []providerModel{{ID: "k", Model: "kimi-k3", Fetched: true}, {ID: "g", Model: "glm-5.3", Fetched: true}}},
	}}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := chatview.Bind(cx, h)
		a := newApp(cx, m, st, &awake{}, newNamer(h, st, func() string { return "zh-Hans" }))
		return chatview.App{Model: m, Dir: t.TempDir(), Settings: a.settingsCategories, SettingsKey: a.settingsKey,
			SettingsSectionActions: a.sectionActions, SettingsHeaderActions: a.headerActions, SettingsCategory: a.category}
	}, nsgotest.Size(minWindowWidth, minWindowHeight))
	offered := func(id string) bool { return h.State().Tools[0].Offers(id) }
	app.WaitUntil(5*time.Second, func() bool { return offered("claude-everyapi-kimi-k3-1") && offered("claude-everyapi-glm-5.3-2") })
	app.Press("id:open-settings")
	app.Press("text:EveryAPI")
	app.Press("id:remove-model-g")
	app.WaitUntil(5*time.Second, func() bool { return !offered("claude-everyapi-glm-5.3-2") && offered("claude-everyapi-kimi-k3-1") })
	app.Press("id:model-k")
	app.WaitUntil(5*time.Second, func() bool { return !offered("claude-everyapi-kimi-k3-1") && offered("opus") })
	app.Press("id:model-k")
	app.WaitUntil(5*time.Second, func() bool { return offered("claude-everyapi-kimi-k3-1") })
}
