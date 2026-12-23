package chatview

import (
	"fmt"
	"slices"
	"strings"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
	"github.com/nsgo-dev/nsgo/updater"
)

// SettingsDialog is App's settings dialog, for an app with a window of its
// own: the backend's agents and their models and, with Updates, its
// updates, among the app's own categories, as App's fields of the same
// names place them; Open holds whether it shows.
type SettingsDialog struct {
	Model          *Model
	Open           *core.Signal[bool]
	Updates        bool
	Settings       func(own []ui.SettingsCategory) []ui.SettingsCategory
	Key            func() string
	SectionActions func(cx *core.Scope, section string) core.Node
	HeaderActions  func(cx *core.Scope) core.Node
	Category       *core.Signal[string]
}

// Render implements core.Node.
func (a SettingsDialog) Render(cx *core.Scope) core.Node {
	m, open := a.Model, a.Open
	category, query := a.Category, core.NewSignal(cx, "")
	if category == nil {
		category = core.NewSignal(cx, "")
	}
	// Search matches the agents' statuses, so the page is rebuilt when they
	// change, but not as models are turned on or off, which keeps their
	// dropdown open; the page and search are held here.
	key := func() string {
		k := agentsKey(cx, m)
		if a.Key != nil {
			k += "\n" + a.Key()
		}
		return k
	}
	return ui.SettingsDialog{Open: open.Get, OnOpenChange: func(o bool, _ base.Reason) { open.Set(o) },
		Label: locales.For(cx).Settings(), TestID: "settings-dialog",
		Content: func(narrow func() bool) core.Node {
			return region(m, key, func(cx *core.Scope) core.Node {
				msgs := locales.For(cx)
				categories := []ui.SettingsCategory{agentSettings(m, msgs)}
				if a.Updates {
					categories = append(categories, updateSettings(msgs, func() { updater.Check(cx) }))
				}
				if a.Settings != nil {
					categories = a.Settings(categories)
				}
				return ui.Settings{Categories: categories, Category: category, Query: query, Narrow: narrow, TestID: "settings",
					Title: msgs.Settings(), SearchLabel: msgs.SearchSettings(), SearchPlaceholder: msgs.SearchSettings(),
					ResultsTitle: msgs.SettingsResults(), EmptyText: msgs.NoMatchingSettings(),
					SectionActions: a.SectionActions,
					HeaderActions:  a.HeaderActions,
					OnClose:        func() { open.Set(false) }, CloseLabel: msgs.CloseSettings()}
			})
		}}
}

// agentsKey says what the agents' settings show, except which models are
// turned on, so they are built again only when it changes.
func agentsKey(cx *core.Scope, m *Model) string {
	var b strings.Builder
	msgs := locales.For(cx)
	s := m.State()
	for _, t := range s.Tools {
		// The built-in agent's models are the application's settings, which its own key follows; the catalog echoes them after looking for the agent again, and following it would rebuild the page a moment after each edit, under the user's typing.
		if t.Tool == agent.Builtin {
			continue
		}
		b.WriteString(t.Tool.Name() + toolStatus(msgs, t, s.Discovering) + fmt.Sprint(t.Ready(), len(t.Catalog.Models)) + "\n")
	}
	b.WriteString(i18n.Language(cx))
	return b.String()
}

// GroupTitle is a settings group's title that follows what it says, for a group whose count changes while it shows: set as the first of the group's Actions, with no Title, so the page is not built again for it. ui.SettingsGroup's Title is fixed (https://github.com/nsgo-dev/nsgo/issues/4188).
func GroupTitle(text func() string) core.Node {
	return core.Func(func(cx *core.Scope) core.Node {
		colors := ui.ColorsOf(cx)
		return core.Text{ContentFunc: text, MaxLines: 1,
			// Grows over the empty title before it, so it starts the row.
			Style:     core.Style{FontSize: 13, FontWeight: ui.Regular, FlexGrow: 1e6, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)},
			StyleFunc: func() core.Style { return core.Style{Color: colors.Text()} }}
	})
}

// AgentGroups are one agent provider's settings groups: what looking for
// the agent found, with a button looking again, and its models, those
// turned on first, then by ID, each with a switch turning it on or off for
// new conversations; pi's name their providers.
func AgentGroups(cx *core.Scope, m *Model, id agent.Tool) []ui.SettingsGroup {
	msgs := locales.For(cx)
	s := m.State()
	t := tool(m, id)
	title := id.Name()
	if t.Version != "" {
		title += " " + t.Version
	}
	description := t.Path
	if status := toolStatus(msgs, t, s.Discovering); !found(t) || t.Err != "" {
		description = status
	}
	refresh := ui.IconButton{Icon: lucide.RefreshCw, Size: 28, IconSize: 14, TestID: "refresh-agents",
		LabelFunc: live(m, func() string {
			if m.State().Discovering {
				return msgs.CheckingAgents()
			}
			return msgs.RefreshAgents()
		}),
		Disabled: live(m, func() bool { return m.State().Discovering }),
		OnPress:  func() { m.Do(func(b agio.Backend) error { b.Discover(); return nil }, nil) }}
	groups := []ui.SettingsGroup{{ID: "agent", Items: []ui.SettingsItem{{
		ID: "agent", Title: title, Description: description,
		Keywords: []string{"agent", "智能体", "provider", "提供商"},
		Control:  refresh,
	}}}}
	if len(t.Catalog.Models) == 0 {
		return groups
	}
	models := ui.SettingsGroup{ID: "models", Actions: []core.Node{GroupTitle(live(m, func() string {
		t := tool(m, id)
		return msgs.ProviderModelsCount(len(t.Catalog.Models), enabledToolModels(t))
	}))}}
	for _, mo := range sortedToolModels(t) {
		detail := modelDetail(mo)
		if mo.Tool == agent.Pi && mo.Provider != "" {
			detail = strings.TrimSuffix(mo.Provider+" · "+detail, " · ")
		}
		key := mo.Key()
		models.Items = append(models.Items, ui.SettingsItem{
			ID: key, Title: mo.Name, Description: detail, Keywords: []string{mo.ID, mo.Provider, id.Name()},
			Control: ui.Switch{Label: msgs.EnableModel(mo.Name), TestID: "model-" + key,
				Checked:  live(m, func() bool { return !slices.Contains(tool(m, mo.Tool).DisabledModels, mo.ID) }),
				OnChange: func(on bool) { m.Do(func(b agio.Backend) error { return b.EnableModels([]string{key}, on) }, nil) }},
		})
	}
	return append(groups, models)
}

// sortedToolModels are a tool's models, those turned on first, then by ID.
func sortedToolModels(t agio.Tool) []agent.Model {
	models := slices.Clone(t.Catalog.Models)
	disabled := func(mo agent.Model) bool { return slices.Contains(t.DisabledModels, mo.ID) }
	slices.SortStableFunc(models, func(a, b agent.Model) int {
		if da, db := disabled(a), disabled(b); da != db {
			if da {
				return 1
			}
			return -1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return models
}

// enabledToolModels counts a tool's models turned on.
func enabledToolModels(t agio.Tool) int {
	enabled := 0
	for _, mo := range t.Catalog.Models {
		if !slices.Contains(t.DisabledModels, mo.ID) {
			enabled++
		}
	}
	return enabled
}

// Agents is the agents' settings for an app with a settings page of its
// own: a heading with a button looking for the agents again, over a card
// for each with its models and a switch turning it on or off.
type Agents struct{ Model *Model }

// Render implements core.Node.
func (v Agents) Render(cx *core.Scope) core.Node {
	m := v.Model
	return region(m, func() string { return agentsKey(cx, m) }, func(cx *core.Scope) core.Node {
		g := agentSettings(m, locales.For(cx)).Groups[0]
		return column(8, row(8, append([]core.Node{core.Text{Content: g.Title, Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}}, core.Spacer()}, g.Actions...)...), g.Items[0].Content)
	})
}

// updateSettings shows the app's version with a button checking for a
// newer one, the only way to on Windows and Linux, which have no menu bar.
func updateSettings(msgs locales.Messages, check func()) ui.SettingsCategory {
	version := core.App().Version
	if version == "" {
		version = "—"
	}
	return ui.SettingsCategory{ID: "updates", Title: msgs.Updates(), Icon: lucide.CircleArrowUp, Groups: []ui.SettingsGroup{{
		ID: "updates", Title: msgs.Updates(), Items: []ui.SettingsItem{{
			ID: "check", Title: msgs.CurrentVersion(version), Description: msgs.UpdatesDetail(),
			Keywords: []string{"update", "version", "更新", "版本"},
			Control:  ui.Button{Text: msgs.CheckForUpdates(), Variant: ui.ButtonOutline, TestID: "check-for-updates", OnPress: check},
		}}}}}
}

// agentSettings shows each agent as a card: what looking for it found,
// its models and a switch turning it on or off. Agents turned off and
// those not found come last.
func agentSettings(m *Model, msgs locales.Messages) ui.SettingsCategory {
	tools := slices.Clone(m.State().Tools)
	slices.SortStableFunc(tools, func(x, y agio.Tool) int { return toolRank(x) - toolRank(y) })
	cards := make([]core.Node, len(tools))
	for i, t := range tools {
		cards[i] = toolCard(m, msgs, t.Tool)
	}
	refresh := ui.IconButton{Icon: lucide.RefreshCw, Size: 20, IconSize: 11.375, TestID: "refresh-agents",
		LabelFunc: live(m, func() string {
			if m.State().Discovering {
				return msgs.CheckingAgents()
			}
			return msgs.RefreshAgents()
		}),
		Disabled: live(m, func() bool { return m.State().Discovering }),
		OnPress:  func() { m.Do(func(b agio.Backend) error { b.Discover(); return nil }, nil) }}
	// One item holds every card, so they sit closer than rows; its
	// description gathers their statuses for search.
	return ui.SettingsCategory{ID: "agents", Title: msgs.Agents(), Icon: lucide.Bot, Groups: []ui.SettingsGroup{{
		ID: "agents", Title: msgs.CodingAgents(), Actions: []core.Node{refresh}, Items: []ui.SettingsItem{{
			ID: "tools", Title: msgs.CodingAgents(), Description: strings.Join(agentWords(m, msgs), " "),
			Keywords: []string{"agent", "model", "enable", "disable", "智能体", "模型", "启用", "禁用"},
			Content:  column(8, cards...),
		}}}}}
}

// agentWords are each agent's name and status, with its models' count once
// usable.
func agentWords(m *Model, msgs locales.Messages) []string {
	s := m.State()
	var words []string
	for _, t := range s.Tools {
		status := toolStatus(msgs, t, s.Discovering)
		if t.Ready() {
			status = strings.TrimPrefix(status+" · "+modelsSummary(msgs, t), " · ")
		}
		words = append(words, t.Tool.Name()+" "+status)
	}
	return words
}

// found reports whether looking for a tool found it.
func found(t agio.Tool) bool { return t.Path != "" || len(t.Catalog.Models) > 0 }

// toolRank orders a tool in the settings: in use or being looked for, then
// turned off, then not found.
func toolRank(t agio.Tool) int {
	switch {
	case t.Err != "" && !found(t):
		return 2
	case t.Disabled:
		return 1
	}
	return 0
}

// toolStatus describes what looking for a tool found, as in "0.50.0 ·
// Off"; the card shows its path in a tooltip.
func toolStatus(msgs locales.Messages, t agio.Tool, discovering bool) string {
	switch {
	case !found(t) && t.Err == "" && !t.Disabled && discovering:
		return msgs.CheckingAgent()
	case t.Tool == agent.Builtin && !found(t) && !t.Disabled:
		return msgs.AgentNoModels()
	case !found(t) && (t.Err != "" || !t.Disabled):
		return msgs.AgentNotFound()
	}
	var parts []string
	if t.Version != "" {
		parts = append(parts, t.Version)
	}
	switch {
	case t.Disabled:
		parts = append(parts, msgs.AgentDisabled())
	case t.Err != "":
		parts = append(parts, t.Err)
	}
	return strings.Join(parts, " · ")
}

// modelsSummary counts a tool's models turned on, as in "10/12 models".
func modelsSummary(msgs locales.Messages, t agio.Tool) string {
	enabled := 0
	for _, mo := range t.Catalog.Models {
		if !slices.Contains(t.DisabledModels, mo.ID) {
			enabled++
		}
	}
	return msgs.ModelsEnabled(len(t.Catalog.Models), enabled)
}

// tool is the latest state of a tool.
func tool(m *Model, id agent.Tool) agio.Tool {
	for _, t := range m.State().Tools {
		if t.Tool == id {
			return t
		}
	}
	return agio.Tool{Tool: id}
}

// toolCard is a tool's row on a rounded face: its mark, name and status, a
// tooltip with its path, and once found or turned off its switch. A usable
// tool's status ends with a link counting its models turned on, which
// opens their dropdown.
func toolCard(m *Model, msgs locales.Messages, id agent.Tool) core.Node {
	return core.Func(func(cx *core.Scope) core.Node {
		colors := ui.ColorsOf(cx)
		s := m.State()
		t := tool(m, id)
		status := core.Text{Content: toolStatus(msgs, t, s.Discovering), Style: core.Style{FontSize: 11.375, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
		line := core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 4, Wrap: core.Wrap, MinWidth: core.Pt(0)},
			Children: []core.Node{status}}
		if t.Ready() {
			line.Children = append(line.Children, modelsPopover(cx, m, msgs, id))
		}
		info := core.View{Style: core.Style{Direction: core.Row, FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), AlignItems: core.AlignCenter, Gap: 12},
			Children: []core.Node{
				mark(toolIcon(id), 20),
				core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Gap: 4},
					Children: []core.Node{core.Text{Content: id.Name(), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorText}}, line}},
			}}
		children := []core.Node{info}
		if t.Path != "" {
			children[0] = ui.Tooltip{Text: t.Path, Trigger: info, Style: ui.FillRest}
		}
		if found(t) || t.Disabled {
			children = append(children, ui.Switch{Label: msgs.EnableAgent(id.Name()), TestID: "agent-" + string(id),
				Checked:  live(m, func() bool { return !tool(m, id).Disabled }),
				OnChange: func(on bool) { m.Do(func(b agio.Backend) error { return b.Enable(id, on) }, nil) }})
		}
		return core.View{Style: core.Style{Direction: core.Row, MinWidth: core.Pt(0), Padding: core.All(12), Gap: 12, AlignItems: core.AlignCenter, CornerRadius: 12},
			StyleFunc: func() core.Style { return core.Style{Background: ui.Alpha(colors.Text(), .04)} }, Children: children}
	})
}

// modelsPopover is a dropdown of a usable tool's models from a link counting
// those turned on, with a check box each, a search and actions turning all
// matches on or off at once.
func modelsPopover(cx *core.Scope, m *Model, msgs locales.Messages, id agent.Tool) core.Node {
	open, query := core.NewSignal(cx, false), core.NewSignal(cx, "")
	colors := ui.ColorsOf(cx)
	models := tool(m, id).Catalog.Models
	matches := func() []agent.Model {
		q := strings.ToLower(strings.TrimSpace(query.Get()))
		var out []agent.Model
		for _, mo := range models {
			if q == "" || matchesModel(mo, q) {
				out = append(out, mo)
			}
		}
		return out
	}
	enabled := func(list []agent.Model) int {
		off := tool(m, id).DisabledModels
		on := 0
		for _, mo := range list {
			if !slices.Contains(off, mo.ID) {
				on++
			}
		}
		return on
	}
	enable := func(list []agent.Model, on bool) {
		keys := make([]string, len(list))
		for i, mo := range list {
			keys[i] = mo.Key()
		}
		m.Do(func(b agio.Backend) error { return b.EnableModels(keys, on) }, nil)
	}
	return base.Popover{Open: open.Get, OnOpenChange: func(v bool, _ base.Reason) { open.Set(v); query.Set("") }, Placement: core.PlaceBottom, Align: core.AlignStart, Offset: 4, Margin: 8,
		Label: msgs.ToolModels(id.Name()), TestID: "models-" + string(id),
		Trigger:    core.Text{ContentFunc: live(m, func() string { return modelsSummary(msgs, tool(m, id)) }), Style: core.Style{FontSize: 11.375, FontWeight: ui.Regular, Color: core.ColorAccent}},
		PopupStyle: core.Style{Width: core.Pt(400), MaxWidth: core.Pct(100), Gap: 0},
		PopupStyleFunc: func() core.Style {
			return ui.FinOf(cx).Menu().Over(core.Style{CornerRadius: ui.RadiusCard, BorderWidth: 1, Color: colors.Text()})
		},
		Children: []core.Node{
			core.View{Style: core.Style{Direction: core.Row, Padding: core.All(8), Gap: 8, AlignItems: core.AlignCenter}, Children: []core.Node{
				core.View{Style: ui.FillRest, Children: []core.Node{ui.Input{Value: query.Get, OnChange: query.Set, AutoFocus: true, Label: msgs.SearchModels(), Placeholder: msgs.SearchModels()}}},
				ui.Button{Text: msgs.SelectAllModels(), Variant: ui.ButtonSecondary, TestID: "select-all-models",
					Disabled: live(m, func() bool { list := matches(); return enabled(list) == len(list) }),
					OnPress:  func() { enable(core.Untracked(cx, matches), true) }},
				ui.Button{Text: msgs.SelectNoModels(), Variant: ui.ButtonSecondary, TestID: "select-no-models",
					Disabled: live(m, func() bool { return enabled(matches()) == 0 }),
					OnPress:  func() { enable(core.Untracked(cx, matches), false) }},
			}},
			core.View{Style: core.Style{Height: core.Pt(1), Background: core.ColorBorder}},
			core.Scroll{Style: core.Style{MaxHeight: core.Pt(340)}, Children: []core.Node{
				core.View{Style: core.Style{Padding: core.Edges{Top: 4, Right: 8, Bottom: 8, Left: 8}, Gap: 1}, Children: []core.Node{
					core.Dynamic(func(cx *core.Scope) core.Node {
						list := matches()
						if len(list) == 0 {
							t := core.Text{Content: msgs.NoResults(), Style: core.Style{FontSize: 12.5, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
							t.Style.Padding = core.All(8)
							return t
						}
						var rows []core.Node
						group := ""
						for i, mo := range list {
							if heading := mo.Provider; (mo.Tool == agent.Pi || mo.Tool == agent.Builtin) && heading != "" && (i == 0 || heading != group) {
								t := core.Text{Content: heading, Style: core.Style{FontSize: 11.5, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
								t.Style.Padding = core.Edges{Top: 8, Right: 8, Bottom: 3, Left: 8}
								rows = append(rows, t)
								group = heading
							}
							rows = append(rows, modelCheckbox(m, mo))
						}
						return core.View{Style: core.Style{Gap: 1}, Children: rows}
					})}}}},
		}}
}

// modelCheckbox turns one model on or off.
func modelCheckbox(m *Model, mo agent.Model) core.Node {
	key := mo.Key()
	return core.View{Style: core.Style{Direction: core.Row, MinWidth: core.Pt(0), Padding: core.Symmetric(5, 8), Gap: 8, AlignItems: core.AlignCenter}, Children: []core.Node{
		ui.Checkbox{Text: mo.Name, Style: core.Style{MaxWidth: core.Pt(220), FlexShrink: core.NoShrink}, TestID: "model-" + key,
			Checked:  live(m, func() bool { return !slices.Contains(tool(m, mo.Tool).DisabledModels, mo.ID) }),
			OnChange: func(on bool) { m.Do(func(b agio.Backend) error { return b.EnableModels([]string{key}, on) }, nil) }},
		fillLine(modelDetail(mo), 11.5, core.ColorTextMuted),
	}}
}

// matchesModel reports whether a lower-case query occurs in a model's
// names.
func matchesModel(m agent.Model, query string) bool {
	return strings.Contains(strings.ToLower(strings.Join([]string{m.Name, m.ID, m.Provider, m.Detail, m.Tool.Name()}, " ")), query)
}

// modelDetail names the concrete model behind a display name, with its
// context window when known, as in "claude-opus-5-5 · 200.0k".
func modelDetail(m agent.Model) string {
	var parts []string
	if m.Detail != "" && !strings.EqualFold(m.Detail, m.Name) {
		parts = append(parts, m.Detail)
	}
	if m.ContextWindow > 0 {
		parts = append(parts, formatTokens(m.ContextWindow))
	}
	return strings.Join(parts, " · ")
}

// fillLine is a line of text that takes the room left in its row.
func fillLine(text string, size core.Points, color core.Color) core.Text {
	t := core.Text{Content: text, Style: core.Style{FontSize: size, FontWeight: ui.Regular, Color: color}}
	t.MaxLines = 1
	t.Style = t.Style.Merge(core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})
	return t
}
