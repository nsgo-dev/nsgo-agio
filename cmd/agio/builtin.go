package main

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
	"github.com/oneo-me/nsgo-agio/agent/builtin"
)

// builtinModel selects one provider model from Model services for the built-in
// minimalist agent, with an optional context window override.
type builtinModel struct {
	Provider      string `yaml:"provider"`
	Model         string `yaml:"model"`
	ContextWindow int64  `yaml:"context_window,omitempty"`
}

func (b builtinModel) ref() modelReference {
	return modelReference{Provider: b.Provider, Model: b.Model}
}

func (s settings) builtinModelConfigs() []builtin.ModelConfig {
	var out []builtin.ModelConfig
	for _, bm := range s.BuiltinModels {
		p, pm, ok := s.providerModel(bm.ref())
		if !ok {
			continue
		}
		modelName := strings.TrimSpace(pm.Model)
		if modelName == "" {
			continue
		}
		out = append(out, builtin.ModelConfig{
			ID:            bm.Provider + "/" + bm.Model,
			Name:          modelName,
			Provider:      strings.TrimSpace(p.Name),
			BaseURL:       p.BaseURL,
			APIKey:        p.APIKey,
			Model:         modelName,
			ContextWindow: bm.ContextWindow,
			Images:        true,
		})
	}
	return out
}

func (s *settings) hasBuiltinModel(ref modelReference) bool {
	return slices.ContainsFunc(s.BuiltinModels, func(m builtinModel) bool { return m.ref() == ref })
}

func (s *settings) addBuiltinModel(ref modelReference) {
	if ref.Provider == "" || ref.Model == "" || s.hasBuiltinModel(ref) {
		return
	}
	s.BuiltinModels = append(slices.Clone(s.BuiltinModels), builtinModel{Provider: ref.Provider, Model: ref.Model})
}

func (s *settings) removeBuiltinModel(ref modelReference) {
	s.BuiltinModels = slices.DeleteFunc(slices.Clone(s.BuiltinModels), func(m builtinModel) bool { return m.ref() == ref })
}

func (s *settings) setBuiltinContextWindow(ref modelReference, tokens int64) {
	models := slices.Clone(s.BuiltinModels)
	for i := range models {
		if models[i].ref() == ref {
			models[i].ContextWindow = max(tokens, 0)
			s.BuiltinModels = models
			return
		}
	}
}

// builtinCatalogSignature summarizes the built-in agent's visible catalog so
// edits to unrelated fields (like API keys) do not re-trigger discovery.
func (s settings) builtinCatalogSignature() string {
	var b strings.Builder
	for _, mc := range s.builtinModelConfigs() {
		fmt.Fprintf(&b, "%s|%s|%s|%d;", mc.ID, mc.Name, mc.Provider, mc.ContextWindow)
	}
	return b.String()
}

func (a *app) addBuiltinModelButton() core.Node {
	m := a.msgs()
	s := a.get()

	var addItems []core.Node
	for _, p := range s.Providers {
		for _, pm := range p.Models {
			modelName := strings.TrimSpace(pm.Model)
			if modelName == "" {
				continue
			}
			ref := modelReference{Provider: p.ID, Model: pm.ID}
			if s.hasBuiltinModel(ref) {
				continue
			}
			label := a.providerName(p) + " · " + modelName
			addItems = append(addItems, ui.MenuItem{Text: label, OnSelect: func() {
				a.change(func(s *settings) { s.addBuiltinModel(ref) })
			}})
		}
	}
	if len(addItems) == 0 {
		return ui.Button{Text: m.AddBuiltinModel(), Variant: ui.ButtonSecondary, Icon: lucide.Plus, Disabled: func() bool { return true }}
	}
	return ui.Menu{
		Trigger:  ui.Button{Text: m.AddBuiltinModel(), Variant: ui.ButtonSecondary, Icon: lucide.Plus},
		Label:    m.AddBuiltinModel(),
		Children: addItems,
	}
}

// builtinSettings is the Built-in agent page under Tasks: it lets the user
// separately add models from Model services for the built-in minimalist agent.
func (a *app) builtinSettings() ui.SettingsCategory {
	m := a.msgs()
	s := a.st.get()

	group := ui.SettingsGroup{
		ID:      "builtin-models",
		Title:   m.BuiltinModels(),
		Actions: []core.Node{core.Dynamic(func(*core.Scope) core.Node { return a.addBuiltinModelButton() })},
	}

	for _, bm := range s.BuiltinModels {
		p, pm, ok := s.providerModel(bm.ref())
		if !ok {
			continue
		}
		modelName := strings.TrimSpace(pm.Model)
		if modelName == "" {
			continue
		}
		ref := bm.ref()
		title := a.providerName(p) + " · " + modelName
		initialWindow := formatContextWindowInput(bm.ContextWindow)
		group.Items = append(group.Items, ui.SettingsItem{
			ID:       bm.Provider + ":" + bm.Model,
			Title:    title,
			Keywords: []string{modelName, a.providerName(p), "builtin", "agent", "freehand", "内置", "智能体"},
			Control: core.View{
				Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, MinWidth: core.Pt(0)},
				Children: []core.Node{
					compactTextInput(initialWindow, m.BuiltinContextWindow(), m.BuiltinContextPlaceholder(), 132, func(value string) {
						if tokens, ok := parseContextWindowInput(value); ok {
							a.change(func(s *settings) { s.setBuiltinContextWindow(ref, tokens) })
						}
					}),
					ui.IconButton{
						Icon: lucide.Trash, Size: titleSize, IconSize: 16.25,
						Label: m.RemoveBuiltinModel(title),
						OnPress: func() {
							a.change(func(s *settings) { s.removeBuiltinModel(ref) })
						},
					},
				},
			},
		})
	}
	if len(group.Items) == 0 {
		group.Items = []ui.SettingsItem{{ID: "empty", Title: m.BuiltinModelsEmpty()}}
	}

	return ui.SettingsCategory{
		ID:     "builtin-agent",
		Title:  m.BuiltinAgent(),
		Icon:   lucide.Terminal,
		Groups: []ui.SettingsGroup{group},
	}
}

func compactTextInput(initial, label, placeholder string, width core.Points, apply func(string)) core.Node {
	return core.Func(func(cx *core.Scope) core.Node {
		value := core.NewSignal(cx, initial)
		s := core.Style{Width: core.Pt(width), MaxWidth: core.Pct(100), FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}
		return ui.Input{
			Value: value.Get, Label: label, Placeholder: placeholder, Style: s,
			OnChange: func(text string) {
				value.Set(text)
				apply(text)
			},
		}
	})
}

// parseContextWindowInput parses token counts such as "128k", "1m", "200000"
// or empty (0).
func parseContextWindowInput(raw string) (int64, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, ",", "")
	s = strings.ReplaceAll(s, "_", "")
	if s == "" {
		return 0, true
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1000
		s = strings.TrimSpace(strings.TrimSuffix(s, "k"))
	case strings.HasSuffix(s, "m"):
		mult = 1_000_000
		s = strings.TrimSpace(strings.TrimSuffix(s, "m"))
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return int64(math.Round(v * mult)), true
}

func formatContextWindowInput(tokens int64) string {
	switch {
	case tokens <= 0:
		return ""
	case tokens%1_000_000 == 0:
		return fmt.Sprintf("%dm", tokens/1_000_000)
	case tokens%1000 == 0:
		return fmt.Sprintf("%dk", tokens/1000)
	default:
		return strconv.FormatInt(tokens, 10)
	}
}
