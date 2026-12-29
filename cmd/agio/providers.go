package main

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/builtin"
	"github.com/nsgo-dev/nsgo-agio/chatview"
	"github.com/nsgo-dev/nsgo-agio/naming"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// modelProvider is a provider the user added: a coding agent such as
// Claude Code, whose models and state the host keeps, the built-in agent,
// which configures its own OpenAI-compatible URL, API key and models
// directly, or an OpenAI-compatible model service, of which DeepSeek and
// EveryAPI are kinds with their URLs set. Only the services' models name
// tasks. IDs are stable local identities, not display names or remote
// model IDs. Text keeps its spacing while edited and is trimmed only when
// used.
type modelProvider struct {
	ID string `yaml:"id"`
	// Agent is the coding agent this provider is, empty for a service.
	Agent agent.Tool `yaml:"agent,omitempty"`
	// Kind is a service's: empty for any OpenAI-compatible one, or one of
	// serviceKinds.
	Kind    string            `yaml:"kind,omitempty"`
	Name    string            `yaml:"name,omitempty"`
	API     string            `yaml:"api,omitempty"`
	BaseURL string            `yaml:"base_url,omitempty"`
	APIKey  string            `yaml:"api_key,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty"`
	Models  []providerModel   `yaml:"models,omitempty"`
}

// providerModel is a service's model: Model is its remote ID and Name
// what it shows as, the ID when empty. Fetched ones came from the
// service's list and keep its ID; the others the user wrote.
type providerModel struct {
	ID            string `yaml:"id"`
	Model         string `yaml:"model,omitempty"`
	Name          string `yaml:"name,omitempty"`
	ContextWindow int64  `yaml:"context_window,omitempty"`
	Fetched       bool   `yaml:"fetched,omitempty"`
	Disabled      bool   `yaml:"disabled,omitempty"`
}

// modelReference names a provider's model by their IDs.
type modelReference struct {
	Provider string `yaml:"provider,omitempty"`
	Model    string `yaml:"model,omitempty"`
}

const (
	deepseekKind = "deepseek"
	// everyAPIKind is the EveryAPI gateway, reached as the everyapi CLI signed in to it, which also lends its key when none is written.
	everyAPIKind = "everyapi"
)

// serviceKind is a kind of service at a URL of its own, starting with
// models before the user fetches the list.
type serviceKind struct {
	kind, name, baseURL string
	models              []string
}

// serviceKinds are the kinds of service the Providers menu adds by name,
// before any OpenAI-compatible one.
var serviceKinds = []serviceKind{
	{kind: deepseekKind, name: "DeepSeek", baseURL: "https://api.deepseek.com", models: []string{"deepseek-chat", "deepseek-reasoner"}},
	{kind: everyAPIKind, name: "EveryAPI", baseURL: "https://api.everyapi.ai/v1", models: []string{"gpt-image-2"}},
}

func kindOf(kind string) (serviceKind, bool) {
	for _, k := range serviceKinds {
		if k.kind == kind {
			return k, true
		}
	}
	return serviceKind{}, false
}

// url is the base URL the service is reached at.
func (p modelProvider) url() string {
	if k, ok := kindOf(p.Kind); ok {
		return k.baseURL
	}
	if u := strings.TrimSpace(p.BaseURL); u != "" {
		return u
	}
	if p.Agent == agent.Builtin && builtin.API(strings.TrimSpace(p.API)) == builtin.APIAnthropic {
		return builtin.DefaultAnthropicBaseURL
	}
	return naming.DefaultBaseURL
}

// endpoint is the base URL and API key requests use. EveryAPI's are those
// of the gateway the everyapi CLI signed in to and the relay key it keeps,
// read from disk, so call it off the UI thread.
func (p modelProvider) endpoint() (baseURL, apiKey string) {
	baseURL, apiKey = p.url(), strings.TrimSpace(p.APIKey)
	if p.Kind == everyAPIKind {
		home, _ := os.UserHomeDir()
		cliBase, cliKey := quota.Source{Home: home, Env: os.Environ()}.EveryAPIRelay()
		baseURL = cliBase
		if apiKey == "" {
			apiKey = cliKey
		}
	}
	return baseURL, apiKey
}

// label is what the model shows as.
func (m providerModel) label() string {
	if name := strings.TrimSpace(m.Name); name != "" {
		return name
	}
	return strings.TrimSpace(m.Model)
}

// addedAgents are the coding agents added as providers, the only ones the
// host looks for and offers.
func (s settings) addedAgents() []agent.Tool {
	var tools []agent.Tool
	for _, p := range s.Providers {
		if p.Agent != "" && !slices.Contains(tools, p.Agent) {
			tools = append(tools, p.Agent)
		}
	}
	return tools
}

// disabledAgents are the host's tools not added as providers.
func (s settings) disabledAgents() []agent.Tool {
	added := s.addedAgents()
	var off []agent.Tool
	for _, tool := range agent.Tools {
		if !slices.Contains(added, tool) {
			off = append(off, tool)
		}
	}
	return off
}

// agents are the providers that are coding agents, in the order added.
func (s settings) agents() []modelProvider {
	var out []modelProvider
	for _, p := range s.Providers {
		if p.Agent != "" {
			out = append(out, p)
		}
	}
	return out
}

// services are the providers that are model services, in the order added.
func (s settings) services() []modelProvider {
	var out []modelProvider
	for _, p := range s.Providers {
		if p.Agent == "" {
			out = append(out, p)
		}
	}
	return out
}

// allProviders are the added agents, then the added services.
func (s settings) allProviders() []modelProvider {
	return append(s.agents(), s.services()...)
}

// providerModel returns the service and model ref names, if both remain
// and the model is turned on.
func (s *settings) providerModel(ref modelReference) (modelProvider, providerModel, bool) {
	for _, p := range s.Providers {
		if p.ID != ref.Provider || p.Agent != "" {
			continue
		}
		for _, m := range p.Models {
			if m.ID == ref.Model && !m.Disabled {
				return p, m, true
			}
		}
	}
	return modelProvider{}, providerModel{}, false
}

const (
	providerCategoryPrefix = "provider:"
	// noProvidersCategory stands in for the providers until one is added.
	noProvidersCategory = "providers"
)

func providerCategory(id string) string { return providerCategoryPrefix + id }

// addAgent adds a coding agent, once per CLI agent or any number of times
// for the built-in agent.
func (s *settings) addAgent(tool agent.Tool) string {
	if tool != agent.Builtin {
		for _, p := range s.Providers {
			if p.Agent == tool {
				return p.ID
			}
		}
	}
	id := newID()
	s.Providers = append(slices.Clone(s.Providers), modelProvider{ID: id, Agent: tool})
	return id
}

// removeAgent removes the agent added as the provider id.
func (s *settings) removeAgent(id string) {
	s.Providers = slices.DeleteFunc(slices.Clone(s.Providers), func(p modelProvider) bool { return p.ID == id })
}

// editProvider copies both slice levels before editing, as the settings'
// copies share them.
func (s *settings) editProvider(id string, edit func(*modelProvider)) {
	providers := slices.Clone(s.Providers)
	for i := range providers {
		if providers[i].ID == id {
			providers[i].Models = slices.Clone(providers[i].Models)
			providers[i].Headers = maps.Clone(providers[i].Headers)
			edit(&providers[i])
			s.Providers = providers
			return
		}
	}
}

// editProviderModel edits one of a service's models.
func (s *settings) editProviderModel(provider, model string, edit func(*providerModel)) {
	s.editProvider(provider, func(p *modelProvider) {
		for i := range p.Models {
			if p.Models[i].ID == model {
				edit(&p.Models[i])
			}
		}
	})
}

// addProvider adds a service of kind, which one of serviceKinds starts
// with its models turned off for the user to turn on those they want.
func (s *settings) addProvider(kind, name string) string {
	p := modelProvider{ID: newID(), Kind: kind, Name: name}
	if k, ok := kindOf(kind); ok {
		for _, model := range k.models {
			p.Models = append(p.Models, providerModel{ID: newID(), Model: model, Fetched: true, Disabled: true})
		}
	}
	s.Providers = append(slices.Clone(s.Providers), p)
	return p.ID
}

func (s *settings) removeProvider(id string) {
	s.Providers = slices.DeleteFunc(slices.Clone(s.Providers), func(p modelProvider) bool { return p.ID == id })
	s.Quotas.Services = slices.DeleteFunc(slices.Clone(s.Quotas.Services), func(sid string) bool { return sid == id })
	if s.NamingModel.Provider == id {
		s.NamingModel = modelReference{}
	}
}

// addProviderModel adds a model the user writes to the service id,
// answering the model's ID.
func (s *settings) addProviderModel(id string) string {
	model := newID()
	s.editProvider(id, func(p *modelProvider) {
		p.Models = append(p.Models, providerModel{ID: model})
	})
	return model
}

// fetchedModels replaces the models a service listed before with those it
// lists now: those still listed keep their names and switches, new ones
// follow turned off for the user to turn on those they want, and the
// user's own stay after them all.
func (s *settings) fetchedModels(id string, models []string) {
	var dropped []string
	s.editProvider(id, func(p *modelProvider) {
		var kept, added, custom []providerModel
		for _, m := range p.Models {
			switch {
			case !m.Fetched:
				custom = append(custom, m)
			case slices.Contains(models, strings.TrimSpace(m.Model)):
				kept = append(kept, m)
			default:
				dropped = append(dropped, m.ID)
			}
		}
		for _, model := range models {
			if !slices.ContainsFunc(append(kept, added...), func(m providerModel) bool { return strings.TrimSpace(m.Model) == model }) {
				added = append(added, providerModel{ID: newID(), Model: model, Fetched: true, Disabled: true})
			}
		}
		p.Models = slices.Concat(kept, added, custom)
	})
	for _, model := range dropped {
		s.forgetModel(id, model)
	}
}

// forgetModel turns the choices of a model gone back to none.
func (s *settings) forgetModel(provider, model string) {
	ref := modelReference{Provider: provider, Model: model}
	if s.NamingModel == ref {
		s.NamingModel = modelReference{}
	}
}

func (s *settings) removeProviderModel(provider, model string) {
	s.editProvider(provider, func(p *modelProvider) {
		p.Models = slices.DeleteFunc(p.Models, func(m providerModel) bool { return m.ID == model })
	})
	s.forgetModel(provider, model)
}

func (a *app) providerName(p modelProvider) string {
	if p.Agent != "" && p.Agent != agent.Builtin {
		return p.Agent.Name()
	}
	if name := strings.TrimSpace(p.Name); name != "" {
		return name
	}
	if p.Agent == agent.Builtin {
		return p.Agent.Name()
	}
	return a.msgs().ProviderUnnamed()
}

func (a *app) providerMark(cx *core.Scope, p modelProvider) func() *core.SVG {
	switch {
	case p.Agent != "":
		return chatview.ToolIcon(cx, p.Agent)
	case p.Kind == deepseekKind:
		return chatview.DeepSeekIcon()
	case p.Kind == everyAPIKind:
		return chatview.EveryAPIIcon()
	}
	return lucide.Cloud
}

// showSettingsPage goes on to a page of the settings.
func (a *app) showSettingsPage(category string) { a.category.Set(category) }

// providerPage returns the provider whose page the settings show.
func (a *app) providerPage() (modelProvider, bool) {
	id, ok := strings.CutPrefix(a.category.Get(), providerCategoryPrefix)
	if !ok {
		return modelProvider{}, false
	}
	for _, p := range a.get().allProviders() {
		if p.ID == id {
			return p, true
		}
	}
	return modelProvider{}, false
}

// providerCategories give each provider a page under Providers, the added
// agents first, then the model services, each in the order they were added,
// or a note in the sidebar that none is added yet; the section's heading
// adds them.
func (a *app) providerCategories() []ui.SettingsCategory {
	m := a.msgs()
	section := m.Providers()
	providers := a.st.get().allProviders()
	if len(providers) == 0 {
		return []ui.SettingsCategory{{
			ID: noProvidersCategory, Title: m.ProviderEmpty(), Section: section,
			Placeholder: core.Func(func(cx *core.Scope) core.Node {
				t := core.Text{Content: m.ProviderEmpty(), Style: core.Style{FontSize: 11.375, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
				t.Style = t.Style.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})
				return t
			}),
		}}
	}
	if core.Untracked(a.cx, a.category.Get) == noProvidersCategory {
		a.showSettingsPage(providerCategory(providers[0].ID))
	}
	var categories []ui.SettingsCategory
	for _, p := range providers {
		c := ui.SettingsCategory{
			ID: providerCategory(p.ID), Title: a.providerName(p), Section: section, Icon: a.providerMark(a.cx, p),
			Dimmed: func() bool { return a.providerOff(p.ID) },
		}
		switch {
		case p.Agent == agent.Builtin:
			c.Groups = a.providerGroups(p)
		case p.Agent != "":
			c.Groups = chatview.AgentGroups(a.cx, a.model, p.Agent)
			if p.Agent == agent.Pi {
				// The Pi models settings come before the models pi lists.
				c.Groups = slices.Concat(c.Groups[:1], a.piGroups(), c.Groups[1:])
			}
		default:
			c.Groups = a.providerGroups(p)
		}
		categories = append(categories, c)
	}
	return categories
}

// addProviderButton is the Providers heading's add button, listing the
// agents not added yet and the kinds of service, which goes on to the page
// of the provider added. An agent added is looked for at once.
func (a *app) addProviderButton(cx *core.Scope) core.Node {
	m := a.msgs()
	label := m.AddProvider()
	added := a.get().addedAgents()
	var items []core.Node
	for _, tool := range agent.Tools {
		if tool != agent.Builtin && slices.Contains(added, tool) {
			continue
		}
		items = append(items, ui.MenuItem{Text: tool.Name(), Icon: chatview.ToolIcon(cx, tool), OnSelect: func() {
			var id string
			a.change(func(s *settings) { id = s.addAgent(tool) })
			if a.model != nil {
				a.model.Do(func(b agio.Backend) error { return b.Enable(tool, true) }, nil)
			}
			a.showSettingsPage(providerCategory(id))
		}})
	}
	for _, kind := range append(slices.Clone(serviceKinds), serviceKind{name: m.ProviderType()}) {
		items = append(items, ui.MenuItem{Text: kind.name, Icon: a.providerMark(cx, modelProvider{Kind: kind.kind}), OnSelect: func() {
			var id string
			a.change(func(s *settings) { id = s.addProvider(kind.kind, kind.name) })
			a.showSettingsPage(providerCategory(id))
		}})
	}
	return ui.Menu{
		Trigger:  ui.Button{Variant: ui.ButtonGhost, Icon: lucide.Plus, Label: label, Side: 20, IconSize: 11.375, Tint: ui.ColorsOf(cx).Muted},
		Label:    label,
		Children: items,
	}
}

// providerModelsSwitch turns every model of the provider shown on or off
// at once, and is on while any is: a service's or the built-in agent's in
// the settings, an agent's in the host.
func (a *app) providerModelsSwitch() core.Node {
	anyOn := func() bool { return slices.Contains(a.pageModels(), true) }
	return ui.Switch{TestID: "provider-models",
		LabelFunc: func() string { p, _ := a.providerPage(); return a.msgs().EnableProviderModels(a.providerName(p)) },
		Disabled:  func() bool { return len(a.pageModels()) == 0 },
		Checked:   anyOn,
		OnChange: func(on bool) {
			p, ok := a.providerPage()
			if !ok {
				return
			}
			if p.Agent == "" || p.Agent == agent.Builtin {
				a.change(func(s *settings) {
					s.editProvider(p.ID, func(p *modelProvider) {
						for i := range p.Models {
							p.Models[i].Disabled = !on
						}
					})
				})
				return
			}
			if a.model == nil {
				return
			}
			var keys []string
			for _, t := range a.model.State().Tools {
				if t.Tool == p.Agent {
					for _, mo := range t.Catalog.Models {
						keys = append(keys, mo.Key())
					}
				}
			}
			a.model.Do(func(b agio.Backend) error { return b.EnableModels(keys, on) }, nil)
		}}
}

// pageModels says of each model of the provider shown whether it is on.
func (a *app) pageModels() []bool {
	p, ok := a.providerPage()
	if !ok {
		return nil
	}
	return a.modelsOn(p)
}

// providerOff says whether a provider has models and all are off.
func (a *app) providerOff(id string) bool {
	p, ok := a.provider(id)
	if !ok {
		return false
	}
	on := a.modelsOn(p)
	return len(on) > 0 && !slices.Contains(on, true)
}

// modelsOn says of each model of a provider whether it is on.
func (a *app) modelsOn(p modelProvider) []bool {
	var on []bool
	if p.Agent == "" || p.Agent == agent.Builtin {
		for _, m := range p.Models {
			on = append(on, !m.Disabled)
		}
		return on
	}
	if a.model == nil {
		return nil
	}
	for _, t := range a.model.State().Tools {
		if t.Tool == p.Agent {
			for _, mo := range t.Catalog.Models {
				on = append(on, !slices.Contains(t.DisabledModels, mo.ID))
			}
		}
	}
	return on
}

// removeProviderButton ends a provider's page's title, removing the one
// shown when pressed; an agent removed is no longer offered for new
// conversations. Each provider has a button of its own, keyed and in a view
// with its ID, so a removed one's focus does not pass to the next, which
// another Enter would remove.
func (a *app) removeProviderButton() core.Node {
	m := a.msgs()
	shown := func() []string {
		if p, ok := a.providerPage(); ok {
			return []string{p.ID}
		}
		return nil
	}
	return core.Each(shown, func(id string) string { return id }, func(cx *core.Scope, id func() string, _ func() int) core.Node {
		return core.View{TestID: "remove-provider-" + core.Untracked(cx, id), Children: []core.Node{
			ui.Button{Text: m.RemoveProvider(), Icon: lucide.Trash, Variant: ui.ButtonSecondary, TestID: "remove-provider", OnPress: func() {
				if p, ok := a.providerPage(); ok {
					a.removeProvider(p)
				}
			}}}}
	})
}

// providerGroups are a service's or the built-in agent's connection and
// models. One of serviceKinds has its URL set.
func (a *app) providerGroups(p modelProvider) []ui.SettingsGroup {
	m := a.msgs()
	edit := func(fn func(*modelProvider)) {
		a.change(func(s *settings) { s.editProvider(p.ID, fn) })
	}
	field := func(id, label, initial, placeholder string, secret bool, set func(*modelProvider, string)) ui.SettingsItem {
		return ui.SettingsItem{
			ID: id, Title: label,
			Keywords: []string{a.providerName(p), "OpenAI", "EveryAPI", "provider", "提供商"},
			Control: textInput(initial, label, placeholder, secret, 256, func(value string) {
				edit(func(p *modelProvider) { set(p, value) })
			}),
		}
	}
	connection := ui.SettingsGroup{ID: "connection", Items: []ui.SettingsItem{
		field("name", m.ProviderName(), p.Name, m.ProviderNamePlaceholder(), false, func(p *modelProvider, v string) { p.Name = v }),
	}}
	if p.Agent == agent.Builtin {
		apiOptions := []ui.Option[string]{
			{Value: string(builtin.APIChat), Label: "OpenAI Chat Completions"},
			{Value: string(builtin.APIResponses), Label: "OpenAI Responses"},
			{Value: string(builtin.APIAnthropic), Label: "Anthropic Messages"},
			{Value: string(builtin.APIGateway), Label: m.ProviderApiGateway()},
		}
		apiSelect := ui.Select[string]{
			Options: apiOptions,
			Label:   m.ProviderApi(),
			TestID:  "provider-api",
			Style:   core.Style{Width: core.Pt(256), MaxWidth: core.Pct(100)},
			Value: func() string {
				if q, ok := a.provider(p.ID); ok && strings.TrimSpace(q.API) != "" {
					return strings.TrimSpace(q.API)
				}
				return string(builtin.APIChat)
			},
			OnChange: func(v string) {
				edit(func(p *modelProvider) { p.API = v })
			},
		}
		connection.Items = append(connection.Items, ui.SettingsItem{
			ID:       "api",
			Title:    m.ProviderApi(),
			Keywords: []string{a.providerName(p), "API", "OpenAI", "Responses", "Anthropic", "Gateway", "协议"},
			Control:  apiSelect,
		})
	}
	if _, ok := kindOf(p.Kind); !ok {
		urlPlaceholder := naming.DefaultBaseURL
		if p.Agent == agent.Builtin && builtin.API(strings.TrimSpace(p.API)) == builtin.APIAnthropic {
			urlPlaceholder = builtin.DefaultAnthropicBaseURL
		}
		connection.Items = append(connection.Items,
			field("url", m.ProviderBaseUrl(), p.BaseURL, urlPlaceholder, false, func(p *modelProvider, v string) { p.BaseURL = v }))
	}
	keyPlaceholder := "sk-…"
	if p.Kind == everyAPIKind {
		keyPlaceholder = m.ProviderApiKeyEveryapi()
	}
	connection.Items = append(connection.Items,
		field("key", m.ProviderApiKey(), p.APIKey, keyPlaceholder, true, func(p *modelProvider, v string) { p.APIKey = v }))
	return []ui.SettingsGroup{connection, a.providerModels(p)}
}

// providerModels lists a service's models, each marked fetched or custom
// with its name to edit, a switch and a remove button; those the user
// wrote have their ID to edit too.
func (a *app) providerModels(p modelProvider) ui.SettingsGroup {
	m := a.msgs()
	fetching := a.fetching[p.ID]
	fetch := ui.Button{Text: m.FetchModels(), Icon: lucide.RefreshCw, Variant: ui.ButtonSecondary, TestID: "fetch-models",
		Disabled: func() bool { return fetching }, OnPress: func() { a.fetchModels(p.ID) }}
	if fetching {
		fetch.Text = m.FetchingModels()
	}
	now := func() modelProvider { q, _ := a.provider(p.ID); return q }
	title := chatview.GroupTitle(func() string { q := now(); return m.ProviderModelsCount(len(q.Models), enabledModels(q)) })
	group := ui.SettingsGroup{
		ID: "models",
		Actions: []core.Node{title, fetch, ui.Button{Text: m.AddProviderModel(), Icon: lucide.Plus, Variant: ui.ButtonSecondary, TestID: "add-model", OnPress: func() {
			a.change(func(s *settings) { s.addProviderModel(p.ID) })
		}}},
	}
	if failure := a.fetchFailed[p.ID]; failure != "" {
		group.Items = append(group.Items, ui.SettingsItem{ID: "fetch-failed", Title: m.FetchModelsFailed(failure)})
	}
	// The models are one item whose rows follow the settings, so adding,
	// removing or turning one on keeps the page, its scroll and its focus.
	keywords := []string{a.providerName(p)}
	for _, pm := range p.Models {
		keywords = append(keywords, pm.label(), pm.Model)
	}
	type rowKey struct {
		id      string
		fetched bool
	}
	rows := core.Each(func() []providerModel { return now().Models }, func(pm providerModel) rowKey { return rowKey{pm.ID, pm.Fetched} },
		func(cx *core.Scope, item func() providerModel, _ func() int) core.Node {
			return a.providerModelRow(cx, p.ID, core.Untracked(cx, item))
		})
	empty := core.Show{When: func() bool { return len(now().Models) == 0 }, Then: func(cx *core.Scope) core.Node {
		return core.Text{Content: m.ProviderModelsEmpty(), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorText}}
	}}
	group.Items = append(group.Items, ui.SettingsItem{ID: "models", Title: m.ProviderModels(), Keywords: keywords,
		Content: core.View{Style: core.Style{Gap: 20}, Children: []core.Node{empty, rows}}})
	return group
}

// providerModelRow is a service's model: its tag, name, id, a button
// removing it and a switch turning it on.
func (a *app) providerModelRow(cx *core.Scope, provider string, pm providerModel) core.Node {
	m := a.msgs()
	set := func(fn func(*providerModel)) {
		a.change(func(s *settings) { s.editProviderModel(provider, pm.ID, fn) })
	}
	tag := ui.Badge{Text: m.CustomModel()}
	placeholder := m.CustomModelNamePlaceholder()
	if pm.Fetched {
		tag, placeholder = ui.Badge{Text: m.FetchedModel(), Variant: ui.BadgeAccent}, pm.Model
	}
	row := []core.Node{textInput(pm.Name, m.CustomModelName(), placeholder, false, 144, func(v string) { set(func(pm *providerModel) { pm.Name = v }) })}
	if pm.Fetched {
		row = append(row, modelID(pm.Model))
	} else {
		row = append(row, textInput(pm.Model, m.CustomModelId(), m.ProviderModelPlaceholder(), false, 176, func(v string) { set(func(pm *providerModel) { pm.Model = v }) }))
	}
	label := pm.label()
	if label == "" {
		label = m.CustomModel()
	}
	current := func() (providerModel, bool) {
		q, _ := a.provider(provider)
		i := slices.IndexFunc(q.Models, func(mo providerModel) bool { return mo.ID == pm.ID })
		if i < 0 {
			return providerModel{}, false
		}
		return q.Models[i], true
	}
	row = append(row,
		ui.IconButton{Icon: lucide.Trash, Size: 28, IconSize: 14, Label: m.RemoveProviderModel(label), TestID: "remove-model-" + pm.ID, OnPress: func() {
			a.change(func(s *settings) { s.removeProviderModel(provider, pm.ID) })
		}},
		ui.Switch{Label: m.EnableModel(label), TestID: "model-" + pm.ID,
			Checked:  func() bool { mo, ok := current(); return ok && !mo.Disabled },
			OnChange: func(on bool) { set(func(pm *providerModel) { pm.Disabled = !on }) }})
	return core.View{TestID: "settings-" + providerCategory(provider) + "-" + pm.ID,
		Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 12},
		Children: []core.Node{
			core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Direction: core.Row}, Children: []core.Node{tag}},
			core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, MinWidth: core.Pt(0)}, Children: row},
		}}
}

// provider is the provider of an ID as the settings now have it.
func (a *app) provider(id string) (modelProvider, bool) {
	providers := a.get().allProviders()
	i := slices.IndexFunc(providers, func(p modelProvider) bool { return p.ID == id })
	if i < 0 {
		return modelProvider{}, false
	}
	return providers[i], true
}

// modelID shows a fetched model's ID, which the service gave and the user
// cannot change.
func modelID(id string) core.Node {
	return core.Func(func(cx *core.Scope) core.Node {
		colors := ui.ColorsOf(cx)
		t := core.Text{Content: id, Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
		t.Style.FlexShrink, t.Style.MinWidth = core.Shrink(1), core.Pt(0)
		return core.View{
			StyleFunc: func() core.Style {
				return core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Width: core.Pt(176), Height: core.Pt(32), Padding: core.Symmetric(0, 10),
					CornerRadius: 8, Background: ui.Alpha(colors.Text(), .05)}
			},
			Children: []core.Node{t},
		}
	})
}

// enabledModels counts a service's models turned on.
func enabledModels(p modelProvider) int {
	n := 0
	for _, m := range p.Models {
		if !m.Disabled {
			n++
		}
	}
	return n
}

// fetchModels asks a provider for its models in the background, replacing
// those it listed before, or keeps why it failed for its page to say.
func (a *app) fetchModels(id string) {
	providers := a.st.get().Providers
	i := slices.IndexFunc(providers, func(p modelProvider) bool { return p.ID == id })
	if i < 0 || a.fetching[id] {
		return
	}
	p := providers[i]
	a.fetching[id] = true
	delete(a.fetchFailed, id)
	a.rev.Update(func(n int) int { return n + 1 })
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		baseURL, apiKey := p.endpoint()
		models, err := naming.Provider{BaseURL: baseURL, APIKey: apiKey}.Models(ctx)
		a.cx.Post(func() {
			delete(a.fetching, id)
			if err != nil {
				a.fetchFailed[id] = err.Error()
				a.rev.Update(func(n int) int { return n + 1 })
				return
			}
			a.change(func(s *settings) { s.fetchedModels(id, models) })
		})
	}()
}

// removeProvider removes a provider and goes on to the page of the one
// listed in its place, or else the last one.
func (a *app) removeProvider(p modelProvider) {
	all := a.st.get().allProviders()
	i := slices.IndexFunc(all, func(q modelProvider) bool { return q.ID == p.ID })
	if p.Agent != "" {
		a.change(func(s *settings) { s.removeAgent(p.ID) })
		if a.model != nil && !slices.Contains(a.st.get().addedAgents(), p.Agent) {
			a.model.Do(func(b agio.Backend) error { return b.Enable(p.Agent, false) }, nil)
		}
	} else {
		a.change(func(s *settings) { s.removeProvider(p.ID) })
	}
	next := noProvidersCategory
	if left := a.st.get().allProviders(); len(left) > 0 {
		next = providerCategory(left[min(max(i, 0), len(left)-1)].ID)
	}
	delete(a.fetchFailed, p.ID)
	a.showSettingsPage(next)
}

func (a *app) refreshQuotas(providers []quota.Provider) {
	if a.model == nil || len(providers) == 0 {
		return
	}
	a.model.Do(func(b agio.Backend) error {
		for _, qp := range providers {
			b.RefreshQuota(qp)
		}
		return nil
	}, nil)
}
