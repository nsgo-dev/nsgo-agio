package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// Agio runs pi with a configuration folder of its own (piAgentDirEnv),
// whose models.json comes from settings.Pi, so the computer's own
// models.json stays as it is. Everything else in it links to the user's
// own folder: the login (auth.json) and the settings, extensions and
// sessions, so pi signs in as it did, and conversations go on where they
// were and read as before.

const (
	piAgentDirEnv = "PI_CODING_AGENT_DIR"
	piModelsFile  = "models.json"
)

// piAPIs are the APIs of a Pi provider, the first for a new one: those of
// the OpenAI-, Anthropic- and Google-compatible endpoints models.json
// takes.
var piAPIs = []string{"openai-completions", "openai-responses", "anthropic-messages", "google-generative-ai"}

// piAPINames are how piAPIs show.
var piAPINames = map[string]string{
	"openai-completions":   "OpenAI Chat Completions",
	"openai-responses":     "OpenAI Responses",
	"anthropic-messages":   "Anthropic Messages",
	"google-generative-ai": "Google Generative AI",
}

// piProvider is a provider of the Pi models settings: Name is its ID in
// pi's models.json, which its models' keys start with, at BaseURL,
// speaking API with APIKey, which pi reads as models.json has it, so
// $NAME reads the environment.
type piProvider struct {
	ID      string    `yaml:"id"`
	Name    string    `yaml:"name,omitempty"`
	BaseURL string    `yaml:"base_url,omitempty"`
	API     string    `yaml:"api,omitempty"`
	APIKey  string    `yaml:"api_key,omitempty"`
	Models  []piModel `yaml:"models,omitempty"`
}

// piModel is a Pi provider's model: Model is its ID on the provider and
// Name what pi shows it as, the ID when empty.
type piModel struct {
	ID    string `yaml:"id"`
	Model string `yaml:"model,omitempty"`
	Name  string `yaml:"name,omitempty"`
}

// addPiProvider adds a Pi provider speaking the first of piAPIs.
func (s *settings) addPiProvider() string {
	p := piProvider{ID: newID(), API: piAPIs[0]}
	s.Pi = append(slices.Clone(s.Pi), p)
	return p.ID
}

// editPiProvider copies both slice levels before editing, as the settings'
// copies share them.
func (s *settings) editPiProvider(id string, edit func(*piProvider)) {
	list := slices.Clone(s.Pi)
	for i := range list {
		if list[i].ID == id {
			list[i].Models = slices.Clone(list[i].Models)
			edit(&list[i])
			s.Pi = list
			return
		}
	}
}

func (s *settings) removePiProvider(id string) {
	s.Pi = slices.DeleteFunc(slices.Clone(s.Pi), func(p piProvider) bool { return p.ID == id })
}

// addPiModel adds a model to the Pi provider, answering the model's ID.
func (s *settings) addPiModel(provider string) string {
	id := newID()
	s.editPiProvider(provider, func(p *piProvider) { p.Models = append(p.Models, piModel{ID: id}) })
	return id
}

func (s *settings) editPiModel(provider, model string, edit func(*piModel)) {
	s.editPiProvider(provider, func(p *piProvider) {
		for i := range p.Models {
			if p.Models[i].ID == model {
				edit(&p.Models[i])
			}
		}
	})
}

func (s *settings) removePiModel(provider, model string) {
	s.editPiProvider(provider, func(p *piProvider) {
		p.Models = slices.DeleteFunc(p.Models, func(m piModel) bool { return m.ID == model })
	})
}

// piModelsJSON is pi's models.json of the providers: each named, by its
// name, the first of a name, leaving out what is left empty, which pi
// refuses.
func piModelsJSON(list []piProvider) []byte {
	type model struct {
		ID   string `json:"id"`
		Name string `json:"name,omitempty"`
	}
	type provider struct {
		BaseURL string  `json:"baseUrl,omitempty"`
		API     string  `json:"api,omitempty"`
		APIKey  string  `json:"apiKey,omitempty"`
		Models  []model `json:"models,omitempty"`
	}
	providers := map[string]provider{}
	for _, p := range list {
		name := strings.TrimSpace(p.Name)
		if _, ok := providers[name]; name == "" || ok {
			continue
		}
		out := provider{BaseURL: strings.TrimSpace(p.BaseURL), API: p.API, APIKey: strings.TrimSpace(p.APIKey)}
		for _, m := range p.Models {
			if id := strings.TrimSpace(m.Model); id != "" {
				out.Models = append(out.Models, model{ID: id, Name: strings.TrimSpace(m.Name)})
			}
		}
		providers[name] = out
	}
	data, _ := json.MarshalIndent(map[string]any{"providers": providers}, "", "  ")
	return append(data, '\n')
}

// piChanged reports whether the Pi models settings make pi's models.json
// differ.
func piChanged(before, after settings) bool {
	return !bytes.Equal(piModelsJSON(before.Pi), piModelsJSON(after.Pi))
}

// userPiDir is the user's own pi configuration folder as env has it.
func userPiDir(env []string, home string) string {
	dir := agent.EnvValue(env, piAgentDirEnv)
	if dir == "" {
		return filepath.Join(home, ".pi", "agent")
	}
	if rest, ok := strings.CutPrefix(dir, "~"); ok && (rest == "" || rest[0] == '/') {
		return filepath.Join(home, rest)
	}
	return dir
}

// withPiDir is env with pi's configuration folder set to dir.
func withPiDir(env []string, dir string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, piAgentDirEnv+"=") })
	return append(out, piAgentDirEnv+"="+dir)
}

// writePiDir makes dir pi's configuration folder of the providers: their
// models.json, which only the user reads, and a link to each other thing
// of the user's own folder user.
func writePiDir(dir, user string, providers []piProvider) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(dir, piModelsFile), piModelsJSON(providers)); err != nil {
		return err
	}
	if sameDir(dir, user) {
		return nil
	}
	var errs []error
	theirs, err := os.ReadDir(user)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, e := range theirs {
		name := e.Name()
		if name == piModelsFile || strings.HasSuffix(name, ".lock") {
			continue
		}
		errs = append(errs, linkPath(filepath.Join(user, name), filepath.Join(dir, name)))
	}
	ours, err := os.ReadDir(dir)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, e := range ours {
		path := filepath.Join(dir, e.Name())
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, os.Remove(path))
		}
	}
	return errors.Join(errs...)
}

func linkPath(target, path string) error {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode()&fs.ModeSymlink != 0:
		if to, _ := os.Readlink(path); to == target {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	case filepath.Base(path) == "auth.json" && noLogin(path):
		if err := os.Remove(path); err != nil {
			return err
		}
	default:
		return nil
	}
	return os.Symlink(target, path)
}

func noLogin(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var creds map[string]json.RawMessage
	return json.Unmarshal(data, &creds) == nil && len(creds) == 0
}

func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

func writePrivate(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// piGroups are the Pi models settings on pi's page: a heading adding a
// provider, saying where they go, then each provider with its connection
// and models.
func (a *app) piGroups() []ui.SettingsGroup {
	m := a.msgs()
	heading := ui.SettingsGroup{ID: "pi-providers", Title: m.PiProviders(),
		Actions: []core.Node{ui.Button{Text: m.AddProvider(), Icon: lucide.Plus, Variant: ui.ButtonSecondary, TestID: "add-pi-provider", OnPress: func() {
			a.change(func(s *settings) { s.addPiProvider() })
		}}},
		Items: []ui.SettingsItem{{ID: "pi-models-file", Title: m.PiModelsFile(), Description: m.PiModelsFileDetail(),
			Keywords: []string{"pi", "models.json", "provider", "提供商"}}},
	}
	groups := []ui.SettingsGroup{heading}
	for _, p := range a.st.get().Pi {
		groups = append(groups, a.piProviderGroup(p))
	}
	return groups
}

// piProviderGroup is a Pi provider's ID, URL, API and key, then its models,
// each with its ID and name to edit and a remove button.
func (a *app) piProviderGroup(p piProvider) ui.SettingsGroup {
	m := a.msgs()
	edit := func(fn func(*piProvider)) {
		a.change(func(s *settings) { s.editPiProvider(p.ID, fn) })
	}
	title := strings.TrimSpace(p.Name)
	if title == "" {
		title = m.ProviderUnnamed()
	}
	keywords := []string{"pi", title, "provider", "提供商"}
	field := func(id, label, initial, placeholder string, secret bool, set func(*piProvider, string)) ui.SettingsItem {
		return ui.SettingsItem{ID: id, Title: label, Keywords: keywords,
			Control: textInput(initial, label, placeholder, secret, 256, func(v string) { edit(func(p *piProvider) { set(p, v) }) })}
	}
	options := make([]ui.Option[string], len(piAPIs))
	for i, api := range piAPIs {
		options[i] = ui.Option[string]{Value: api, Label: piAPINames[api]}
	}
	api := ui.Select[string]{Options: options, Label: m.PiApi(), TestID: "pi-api-" + p.ID,
		Style: core.Style{Width: core.Pt(256), MaxWidth: core.Pct(100)},
		Value: func() string {
			for _, q := range a.get().Pi {
				if q.ID == p.ID {
					return q.API
				}
			}
			return ""
		},
		OnChange: func(v string) { edit(func(p *piProvider) { p.API = v }) }}
	group := ui.SettingsGroup{ID: "pi-" + p.ID, Title: title,
		Actions: []core.Node{
			ui.Button{Text: m.AddPiModel(), Icon: lucide.Plus, Variant: ui.ButtonSecondary, TestID: "add-pi-model-" + p.ID, OnPress: func() {
				a.change(func(s *settings) { s.addPiModel(p.ID) })
			}},
			ui.IconButton{Icon: lucide.Trash, Size: 28, IconSize: 14, Label: m.RemoveProviderModel(title), TestID: "remove-pi-provider-" + p.ID, OnPress: func() {
				a.change(func(s *settings) { s.removePiProvider(p.ID) })
			}},
		},
		Items: []ui.SettingsItem{
			field("pi-name-"+p.ID, m.PiProviderId(), p.Name, m.PiProviderIdPlaceholder(), false, func(p *piProvider, v string) { p.Name = v }),
			field("pi-url-"+p.ID, m.ProviderBaseUrl(), p.BaseURL, "http://localhost:11434/v1", false, func(p *piProvider, v string) { p.BaseURL = v }),
			{ID: "pi-api-" + p.ID, Title: m.PiApi(), Keywords: keywords, Control: api},
			field("pi-key-"+p.ID, m.ProviderApiKey(), p.APIKey, "sk-…", true, func(p *piProvider, v string) { p.APIKey = v }),
		}}
	for _, pm := range p.Models {
		set := func(fn func(*piModel)) {
			a.change(func(s *settings) { s.editPiModel(p.ID, pm.ID, fn) })
		}
		label := strings.TrimSpace(pm.Model)
		if label == "" {
			label = m.PiModel()
		}
		group.Items = append(group.Items, ui.SettingsItem{ID: "pi-model-" + pm.ID, Title: m.PiModel(), Keywords: append(slices.Clone(keywords), pm.Model, pm.Name),
			Control: core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, MinWidth: core.Pt(0)}, Children: []core.Node{
				textInput(pm.Model, m.CustomModelId(), m.PiModelPlaceholder(), false, 176, func(v string) { set(func(pm *piModel) { pm.Model = v }) }),
				textInput(pm.Name, m.CustomModelName(), m.CustomModelNamePlaceholder(), false, 144, func(v string) { set(func(pm *piModel) { pm.Name = v }) }),
				ui.IconButton{Icon: lucide.Trash, Size: 28, IconSize: 14, Label: m.RemoveProviderModel(label), TestID: "remove-pi-model-" + pm.ID, OnPress: func() {
					a.change(func(s *settings) { s.removePiModel(p.ID, pm.ID) })
				}},
			}}})
	}
	return group
}
