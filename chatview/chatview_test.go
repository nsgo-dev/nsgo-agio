package chatview

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo-agio/host"
	"github.com/nsgo-dev/nsgo-agio/internal/fakeagent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"
	menus "github.com/nsgo-dev/nsgo/desktop/locales"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/nsgotest"
	"github.com/nsgo-dev/nsgo/ui"
	"github.com/nsgo-dev/nsgo/ui/chat"
)

// TestMain hands the main thread to the platform under nsgo test -target.
func TestMain(m *testing.M) { nsgotest.Main(m) }

func startApp(t *testing.T) (*nsgotest.App, *host.Host) {
	t.Helper()
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return App{Model: Bind(cx, h), Dir: dir}
	}, nsgotest.Size(900, 640))
	return app, h
}

// hasText reports whether any shown text contains s.
func hasText(app *nsgotest.App, s string) bool {
	for _, text := range app.Texts() {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

func TestAppSendsAndShowsTheReply(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	app.WaitFor("role:button Opus", 5*time.Second)
	app.Type("id:composer", "hello agent")
	app.Press("id:composer >> role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello agent") })
	if !hasText(app, "hello agent") {
		t.Fatalf("title missing: %q", app.Texts())
	}
	if c := h.State().Conversations[0]; !c.Bound || len(c.Turns) != 1 {
		t.Fatalf("conversation = %+v", c)
	}
}

func TestNewTaskStartsTasksInTheirGroups(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	// New task asks for the project in its hero, and the draft it composes
	// is no task yet.
	app.WaitFor("id:new-task-project", 5*time.Second)
	app.WaitFor("text:No tasks yet.", 5*time.Second)
	app.WaitFor("role:button Opus", 5*time.Second)
	app.Type("id:composer", "hello")
	app.Press("role:button Send")
	// Sending shows the task, listed by when it was last active.
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello") && hasText(app, "Today") })
	task := h.State().Conversations[0].ID
	app.Press("id:new-task")
	app.WaitFor("id:new-task-project", 5*time.Second)
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 2 })
	// Its row shows it again.
	app.Press("id:task-" + task)
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello") && !app.Exists("id:new-task-page") })
	h.Remove(task)
	app.WaitFor("text:No tasks yet.", 5*time.Second)
}

func TestNewTaskStartsInTheFirstProject(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	last, other := t.TempDir(), t.TempDir()
	if _, err := h.Create(agio.Create{Dir: other, Cursor: "saved", Model: "claude:opus"}); err != nil {
		t.Fatal(err)
	}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return App{Model: Bind(cx, h), Dir: t.TempDir(), Projects: func() []string { return []string{last} }}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return draftID(h.State()) != "" })
	if d := h.State().Conversation(draftID(h.State())).Dir; d != last {
		t.Fatalf("draft works in %q, want %q", d, last)
	}
	app.Press("id:new-task-project")
	app.WaitFor("id:project-"+filepath.Base(other), 5*time.Second)
}

func TestAppChoosesTheModel(t *testing.T) {
	app, h := startApp(t)
	app.WaitFor("role:button Opus", 5*time.Second)
	app.Press("role:button Opus")
	app.Press("role:button Haiku")
	app.WaitUntil(5*time.Second, func() bool {
		s := h.State()
		return len(s.Conversations) == 1 && s.Conversations[0].Model == "claude:haiku"
	})
	app.WaitFor("role:button Haiku", 5*time.Second)
}

func TestAStartedTaskSwitchesToAnotherAgent(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude, agent.Codex},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}, agent.Codex: &fakeagent.Driver{As: agent.Codex}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node { return App{Model: Bind(cx, h), Dir: dir} }, nsgotest.Size(900, 640))
	app.WaitFor("role:button Opus", 5*time.Second)
	app.Type("id:composer", "hello")
	app.Press("id:composer >> role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello") && !h.State().Conversations[0].Running })
	app.Press("role:button Opus")
	app.Press("id:model-codex:haiku")
	app.WaitUntil(5*time.Second, func() bool {
		c := h.State().Conversations[0]
		return c.Model == "codex:haiku" && len(c.Earlier) == 1 && len(c.Turns) == 1
	})
}

func TestSettingsTurnAgentsOffAndOn(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return h.State().Ready() })
	app.Press("id:open-settings")
	app.WaitFor("id:agent-claude", 5*time.Second)
	app.Press("id:agent-claude")
	app.WaitUntil(5*time.Second, func() bool { return h.State().Tools[0].Disabled })
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "Off") })
	app.Press("id:agent-claude")
	app.WaitUntil(5*time.Second, func() bool { return h.State().Ready() })
}

func TestSettingsShowTheAppsCategories(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return App{Model: Bind(cx, h), Settings: func(own []ui.SettingsCategory) []ui.SettingsCategory {
			return append(own, ui.SettingsCategory{ID: "own", Title: "Own",
				Groups: []ui.SettingsGroup{{ID: "own", Items: []ui.SettingsItem{{ID: "item", Title: "Own item"}}}}})
		}}
	}, nsgotest.Size(900, 640))
	app.Press("id:open-settings")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "Own") })
	app.Press("text:Own")
	app.WaitFor("text:Own item", 5*time.Second)
}

func TestNewTaskWorksWhereTheShownTaskDid(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	first := h.State().Conversations[0]
	other := t.TempDir()
	if err := h.Choose(first.ID, agio.Choice{Dir: &other}); err != nil {
		t.Fatal(err)
	}
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, filepath.Base(other)) })
	// New task's picker offers the projects in use and a folder; the
	// composer only names the project.
	app.Press("id:new-task-project")
	app.WaitFor("id:choose-folder", 5*time.Second)
	app.Press("id:project-" + filepath.Base(other))
	if app.Exists("id:choose-folder") {
		t.Fatal("the picker stayed open")
	}
	app.Type("id:composer", "hello")
	app.Press("role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return h.State().Conversation(first.ID).Bound })
	dir := t.TempDir()
	if err := h.Choose(first.ID, agio.Choice{Dir: &dir}); err == nil {
		t.Fatal("moved a started conversation")
	}
	// New task's next draft works where the task shown did.
	app.Press("id:new-task")
	app.WaitUntil(5*time.Second, func() bool {
		s := h.State()
		return len(s.Conversations) == 2 && s.Conversations[0].ID != first.ID && s.Conversations[0].Dir == other
	})
}

func TestAppPagesShowFromTheSidebar(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return App{Model: Bind(cx, h), Dir: dir, Pages: []Page{{ID: "board", Title: func() string { return "Board" }, Icon: lucide.Layers,
			Content: func(cx *core.Scope) core.Node { return core.Text{Content: "board content"} }}}}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	// The view follows the host once the UI loop has refreshed the model.
	app.WaitFor("id:composer", 5*time.Second)
	app.Type("id:composer", "hello")
	app.Press("role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello") })
	task := h.State().Conversations[0].ID
	// The page shows over the task, and pressing the task again shows it.
	app.Press("id:page-board")
	app.WaitFor("text:board content", 5*time.Second)
	if app.Exists("id:conversation") {
		t.Fatal("the task still shows")
	}
	app.Press("id:task-" + task)
	app.WaitFor("id:conversation", 5*time.Second)
	app.Press("id:page-board")
	app.WaitFor("text:board content", 5*time.Second)
	// New task leaves it too.
	app.Press("id:new-task")
	app.WaitFor("id:new-task-project", 5*time.Second)
	if app.Exists("text:board content") {
		t.Fatal("the page still shows")
	}
}

func TestSettingsTurnModelsOffAndOn(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return h.State().Ready() })
	app.Press("id:open-settings")
	app.WaitFor("id:models-claude", 5*time.Second)
	if !hasText(app, "2/2 models") {
		t.Fatalf("the models' count is missing: %q", app.Texts())
	}
	app.Press("id:models-claude")
	app.Press("id:model-claude:haiku")
	app.WaitUntil(5*time.Second, func() bool {
		t := h.State().Tools[0]
		return len(t.DisabledModels) == 1 && t.DisabledModels[0] == "haiku"
	})
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "1/2 models") })
	app.Press("id:select-no-models")
	app.WaitUntil(5*time.Second, func() bool { return !h.State().Ready() })
	app.Press("id:select-all-models")
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Tools[0].DisabledModels) == 0 })
}

func TestSidebarShowsTheAccountsLimits(t *testing.T) {
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		switch p {
		case quota.PiXAI:
			return quota.Usage{}, quota.ErrExpired
		case quota.DeepSeek:
			return quota.Usage{Balances: []quota.Balance{{Currency: "CNY", Amount: "12.00"}}}, nil
		case quota.Claude:
		default:
			return quota.Usage{}, quota.ErrNoCredentials
		}
		return quota.Usage{Plan: "Max", Windows: []quota.Window{
			{Minutes: 7 * 24 * 60, Percent: 60},
			{Minutes: 7 * 24 * 60, Scope: "Opus", Percent: 100, ResetsAt: time.Now().Add(48 * time.Hour)},
			{Minutes: 300, Percent: 25, ResetsAt: time.Now().Add(2 * time.Hour)},
		}}, nil
	}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir(),
		ReadQuota: read, Quotas: []quota.Provider{quota.Claude, quota.Codex, quota.PiXAI, quota.DeepSeek}})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node { return App{Model: Bind(cx, h), Dir: dir} }, nsgotest.Size(900, 640))
	app.WaitFor("id:quota-claude", 5*time.Second)
	app.WaitFor("id:quota-codex", 5*time.Second)
	app.WaitFor("id:quota-pi-xai", 5*time.Second)
	app.WaitFor("id:quota-deepseek", 5*time.Second)
	// The sidebar footer no longer shows an appearance menu.
	if app.Exists("id:appearance") {
		t.Fatal("appearance menu still shows in sidebar footer")
	}
	// Accounts without credentials still show a ring and a sign-in note in their popover.
	app.Press("id:quota-codex")
	app.WaitFor("text:Sign in again to read limits.", 5*time.Second)
	app.Press("id:quota-codex")
	app.Press("id:quota-claude")
	app.WaitUntil(5*time.Second, func() bool {
		return hasText(app, "Claude · Max") && hasText(app, "75% left") && hasText(app, "Weekly limit") &&
			(hasText(app, "Resets in 1h 59m") || hasText(app, "Resets in 2h"))
	})
	app.Press("id:quota-claude")
	// The composer and the model picker leave the limits to the sidebar.
	app.Press("id:model-picker")
	app.WaitFor("id:model-claude:opus", 5*time.Second)
	for _, text := range app.Texts() {
		if strings.HasSuffix(text, "% left") {
			t.Fatalf("limits showed outside the quota popover: %q", app.Texts())
		}
	}
}

func TestQuotasListOrdersFailedAccountsLast(t *testing.T) {
	read := func(_ context.Context, _ []string, p quota.Provider) (quota.Usage, error) {
		switch p {
		case quota.PiXAI:
			return quota.Usage{}, quota.ErrExpired
		case quota.DeepSeek:
			return quota.Usage{Balances: []quota.Balance{{Currency: "CNY", Amount: "12.00"}}}, nil
		default:
			return quota.Usage{}, quota.ErrNoCredentials
		}
	}
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir(),
		ReadQuota: read, Quotas: []quota.Provider{quota.PiXAI, quota.DeepSeek}})
	t.Cleanup(func() { h.Close() })
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node { return Quotas{Model: Bind(cx, h)} }, nsgotest.Size(360, 480))
	app.WaitFor("id:quota-pi-xai", 5*time.Second)
	app.WaitFor("id:quota-deepseek", 5*time.Second)
	app.WaitUntil(5*time.Second, func() bool {
		return hasText(app, "Refreshes on next use") && hasText(app, "¥12.00")
	})
	if app.Find("id:quota-pi-xai").Frame.Origin.Y < app.Find("id:quota-deepseek").Frame.Origin.Y {
		t.Fatal("the expired sign-in is listed before an account read")
	}
}

func TestRingsShowBalancesUpTo500AndNotes(t *testing.T) {
	m := locales.In("en")
	now := time.Now()
	window := &agio.Quota{Provider: quota.Claude, Usage: &quota.Usage{Windows: []quota.Window{{Minutes: 300, Percent: 18}, {Minutes: 7 * 24 * 60, Percent: 60}}}}
	if f, _ := ringFraction(m, window, now); f < 0.81 || f > 0.83 {
		t.Fatalf("window ring = %v, want the 5-hour window's 82%% left", f)
	}
	for amount, want := range map[string]float64{"320": 0.64, "1,250.50": 1, "0": 0} {
		q := &agio.Quota{Provider: quota.PiXAI, Usage: &quota.Usage{Balances: []quota.Balance{{Currency: "USD", Amount: amount}}}}
		if f, pace := ringFraction(m, q, now); f != want || pace != 0 {
			t.Fatalf("balance %s ring = %v paced at %v, want %v unpaced", amount, f, pace, want)
		}
	}
	if f, _ := ringFraction(m, &agio.Quota{Provider: quota.Codex}, now); f != -1 {
		t.Fatalf("unread ring = %v, want none drawn", f)
	}
	if got := quotaNote(m, &agio.Quota{Provider: quota.Codex, NoCredentials: true, Err: quota.ErrNoCredentials.Error()}); got != m.QuotaSignin() {
		t.Fatalf("NoCredentials note = %q, want %q", got, m.QuotaSignin())
	}
}

func TestQuotaPace(t *testing.T) {
	m := locales.In("en")
	now := time.Now()
	q := &agio.Quota{Provider: quota.Claude, Usage: &quota.Usage{Windows: []quota.Window{
		{Minutes: 300, Percent: 60, ResetsAt: now.Add(3 * time.Hour)},
		{Minutes: 7 * 24 * 60, Percent: 10},
		{Percent: 10, ResetsAt: now.Add(time.Hour)},
		{Minutes: 300, Percent: 10, ResetsAt: now.Add(-time.Minute)},
	}}}
	rows := quotaRows(m, q, now)
	for i, want := range []float64{0.6, 0, 0, 0} {
		if got := rows[i].Pace; got < want-1e-9 || got > want+1e-9 {
			t.Errorf("window %d paced at %v, want %v", i, got, want)
		}
	}
	q.Usage.Windows = q.Usage.Windows[:2]
	if _, pace := ringFraction(m, q, now); pace < 0.6-1e-9 || pace > 0.6+1e-9 {
		t.Errorf("ring paced at %v, want the 5-hour window's 0.6", pace)
	}
}

type stubQuotaBackend struct {
	agio.Backend
	mu    sync.Mutex
	state agio.State
	watch func()
}

func (b *stubQuotaBackend) State() agio.State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *stubQuotaBackend) Watch(fn func()) func() {
	b.mu.Lock()
	b.watch = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.watch = nil
		b.mu.Unlock()
	}
}

func (b *stubQuotaBackend) set(s agio.State) {
	b.mu.Lock()
	b.state = s
	w := b.watch
	b.mu.Unlock()
	if w != nil {
		w()
	}
}

func TestQuotaPanelClearsErrorAfterSuccess(t *testing.T) {
	b := &stubQuotaBackend{state: agio.State{Quotas: []agio.Quota{
		{Provider: quota.Antigravity, Err: "EOF"},
	}}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return quotaPanel(Bind(cx, b), locales.In("en"), quota.Antigravity, nil)
	})
	app.WaitFor("text:Couldn't read limits: EOF", 5*time.Second)

	b.set(agio.State{Quotas: []agio.Quota{
		{Provider: quota.Antigravity, Usage: &quota.Usage{Plan: "Pro", Windows: []quota.Window{{Minutes: 300, Percent: 10}}}},
	}})
	app.WaitFor("text:Antigravity · Pro", 5*time.Second)
	app.WaitFor("text:90% left", 5*time.Second)
	if app.Exists("text:Couldn't read limits: EOF") {
		t.Fatal("error note remained visible after a successful quota read")
	}
}

func TestQuotaRingsFilterEnabledAccounts(t *testing.T) {
	b := &stubQuotaBackend{state: agio.State{Quotas: []agio.Quota{
		{Provider: quota.Claude, Usage: &quota.Usage{Windows: []quota.Window{{Minutes: 300, Percent: 20}}}},
		{Provider: quota.Antigravity, Usage: &quota.Usage{Windows: []quota.Window{{Minutes: 300, Percent: 30}}}},
	}}}
	var allowed *core.Signal[quota.Provider]
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		allowed = core.NewSignal(cx, quota.Claude)
		return QuotaRings{Model: Bind(cx, b), Enabled: func(p quota.Provider) bool { return allowed.Get() == p }}
	})
	app.WaitFor("id:quota-claude", 5*time.Second)
	if app.Exists("id:quota-antigravity") {
		t.Fatal("disabled Antigravity quota ring should not show")
	}

	app.Post(func() { allowed.Set(quota.Antigravity) })
	app.WaitFor("id:quota-antigravity", 5*time.Second)
	if app.Exists("id:quota-claude") {
		t.Fatal("removed Claude quota ring should hide")
	}
}

func TestQuotaRingsAlwaysShowLoadingAndErrorEntries(t *testing.T) {
	const customSvc quota.Provider = "service:gw1"
	b := &stubQuotaBackend{state: agio.State{Quotas: []agio.Quota{
		{Provider: quota.Claude, Checking: true},
		{Provider: quota.Codex, NoCredentials: true, Err: quota.ErrNoCredentials.Error()},
		{Provider: quota.Grok, Expired: true, Err: quota.ErrExpired.Error()},
		{Provider: customSvc, Status: 401, Err: "HTTP 401"},
	}}}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return QuotaRings{Model: Bind(cx, b), Info: func(p quota.Provider) QuotaInfo {
			if p == customSvc {
				return QuotaInfo{Name: "My Gateway"}
			}
			return QuotaInfo{}
		}}
	}, nsgotest.Size(400, 300))
	for _, id := range []string{"id:quota-claude", "id:quota-codex", "id:quota-grok", "id:quota-service:gw1"} {
		app.WaitFor(id, 5*time.Second)
	}
	app.Press("id:quota-service:gw1")
	app.WaitFor("text:My Gateway", 5*time.Second)
	app.WaitFor("text:Sign in again to read limits.", 5*time.Second)
}

func TestAppMenuChecksForUpdatesOnlyWhenAsked(t *testing.T) {
	has := func(items []desktop.MenuItem) bool {
		for _, item := range items[0].Items {
			if item.Label == "Check for Updates…" {
				return true
			}
		}
		return false
	}
	msgs, words := locales.In("en"), menus.In("en")
	if has(appMenu("Agio", msgs, words, func() {}, func() {}, nil)) {
		t.Error("the menu checks for updates without updates")
	}
	if !has(appMenu("Agio", msgs, words, func() {}, func() {}, func() {})) {
		t.Error("the menu lacks Check for Updates…")
	}
}

func TestSettingsCheckForUpdatesOnlyWhenAsked(t *testing.T) {
	for _, updates := range []bool{false, true} {
		h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
			Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
		t.Cleanup(func() { h.Close() })
		app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
			return App{Model: Bind(cx, h), Updates: updates}
		}, nsgotest.Size(900, 640))
		app.Press("id:open-settings")
		app.WaitFor("id:settings", 5*time.Second)
		if hasText(app, "Updates") != updates {
			t.Errorf("with Updates %v, the settings show updates: %v", updates, !updates)
		}
		if updates {
			app.Press("text:Updates")
			app.WaitFor("id:check-for-updates", 5*time.Second)
		}
	}
}

func TestConversationShowsTheAppsEntriesAmongTheTurns(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	id, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ref := &ConversationRef{}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		text := func(s string) func(*core.Scope) core.Node {
			return func(cx *core.Scope) core.Node { return core.Text{Content: s, TestID: s} }
		}
		return Conversation{Model: Bind(cx, h), ID: id, Ref: ref, Entries: func() []Entry {
			return []Entry{{Key: "first", Before: 0, Render: text("step one")}, {Key: "last", Before: -1, Render: text("decide")}}
		}}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return h.State().Ready() })
	app.WaitFor("id:decide", 5*time.Second)
	if err := h.Send(id, agio.Message{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: hello") })
	// The entry before the first turn comes first, the one at the end last.
	texts := strings.Join(app.Texts(), "\n")
	one, reply, decide := strings.Index(texts, "step one"), strings.Index(texts, "echo: hello"), strings.Index(texts, "decide")
	if one < 0 || one > reply || reply > decide {
		t.Fatalf("order: %q", app.Texts())
	}
	if !ref.ScrollTo("first", false) || !ref.ScrollTo(TurnKey(0), false) || ref.ScrollTo("none", false) {
		t.Fatal("ScrollTo")
	}
}

func TestEveryToolsMarkParses(t *testing.T) {
	for _, tool := range agent.Tools {
		if toolIcon(tool)() == nil {
			t.Fatal(tool)
		}
	}
	if DeepSeekIcon()() == nil {
		t.Fatal("DeepSeekIcon")
	}
	nsgotest.Start(t, func(cx *core.Scope) core.Node {
		for _, tool := range agent.Tools {
			if ToolIcon(cx, tool)() == nil {
				t.Errorf("ToolIcon(%s) = nil", tool)
			}
		}
		return core.Group(nil)
	})
}

func TestSortedToolModelsPutsEnabledFirstThenByID(t *testing.T) {
	tool := agio.Tool{Tool: agent.Claude, DisabledModels: []string{"a", "d"},
		Catalog: agent.Catalog{Models: []agent.Model{{ID: "d"}, {ID: "c"}, {ID: "a"}, {ID: "b"}}}}
	var ids []string
	for _, mo := range sortedToolModels(tool) {
		ids = append(ids, mo.ID)
	}
	if want := []string{"b", "c", "a", "d"}; !slices.Equal(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
	if tool.Catalog.Models[0].ID != "d" {
		t.Fatal("sorting changed the catalog")
	}
}

func TestAgentGroupsAndHeaderActions(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	pressed := false
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, h)
		return App{Model: m, Dir: t.TempDir(),
			Settings: func([]ui.SettingsCategory) []ui.SettingsCategory {
				return []ui.SettingsCategory{{ID: "claude", Title: agent.Claude.Name(), Icon: ToolIcon(cx, agent.Claude), Groups: AgentGroups(cx, m, agent.Claude)}}
			},
			SettingsHeaderActions: func(*core.Scope) core.Node {
				return ui.Button{Text: "Remove", TestID: "custom-header-action", OnPress: func() { pressed = true }}
			}}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return h.State().Ready() })
	app.Press("id:open-settings")
	app.WaitFor("id:custom-header-action", 5*time.Second)
	app.WaitFor("id:model-claude:opus", 5*time.Second)
	app.Press("id:model-claude:opus")
	app.WaitUntil(5*time.Second, func() bool { return slices.Contains(h.State().Tools[0].DisabledModels, "opus") })
	app.Press("id:custom-header-action")
	if !pressed {
		t.Fatal("HeaderActions button did not run")
	}
}

func TestASpentSumSaysSo(t *testing.T) {
	msgs := locales.In("zh-Hans")
	q := &agio.Quota{Provider: quota.EveryAPI, Usage: &quota.Usage{Balances: []quota.Balance{{Currency: "USD", Amount: "9123.91", Spent: true}}}}
	if rows := quotaRows(msgs, q, time.Now()); len(rows) != 1 || rows[0].Label != "已用" || rows[0].Value != "$9123.91" {
		t.Fatalf("rows %+v", rows)
	}
	if r, ok := quotaSummary(msgs, q, time.Now()); !ok || r.Value != "已用 $9123.91" {
		t.Fatalf("summary %+v, %v", r, ok)
	}
	q.Usage.Balances[0].Spent = false
	if r, _ := quotaSummary(msgs, q, time.Now()); r.Value != "$9123.91" {
		t.Fatalf("balance summary %+v", r)
	}
	if quotaIcon(quota.EveryAPI)() == nil {
		t.Fatal("EveryAPI's mark did not parse")
	}
}

func TestNewTaskRemembersTheLastUsedModel(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude, agent.Codex},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}, agent.Codex: &fakeagent.Driver{As: agent.Codex}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node { return App{Model: Bind(cx, h), Dir: dir} }, nsgotest.Size(900, 640))
	app.WaitFor("role:button Opus", 5*time.Second)
	app.Press("id:model-picker")
	app.Press("id:model-codex:haiku")
	app.WaitUntil(5*time.Second, func() bool {
		id := draftID(h.State())
		return id != "" && h.State().Conversation(id).Model == "codex:haiku"
	})
	app.Type("id:composer", "first")
	app.Press("id:composer >> role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: first") && !h.State().Conversations[0].Running })
	task := h.State().Conversations[0].ID

	// New task starts with the last used model, regardless of project.
	app.Press("id:new-task")
	app.WaitUntil(5*time.Second, func() bool {
		id := draftID(h.State())
		return id != "" && h.State().Conversation(id).Model == "codex:haiku"
	})
	other := t.TempDir()
	if err := h.Choose(draftID(h.State()), agio.Choice{Dir: &other}); err != nil {
		t.Fatal(err)
	}
	if got := h.State().Conversation(draftID(h.State())).Model; got != "codex:haiku" {
		t.Fatalf("draft model after changing project = %q, want codex:haiku", got)
	}

	// Picking another model in the draft, then sending in an earlier task,
	// updates the kept draft when returning to New task.
	app.Press("id:model-picker")
	app.Press("id:model-claude:haiku")
	app.WaitUntil(5*time.Second, func() bool { return h.State().Conversation(draftID(h.State())).Model == "claude:haiku" })
	app.Press("id:task-" + task)
	app.WaitFor("id:conversation", 5*time.Second)
	app.Type("id:composer", "again")
	app.Press("id:composer >> role:button Send")
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "echo: again") })
	app.Press("id:new-task")
	app.WaitUntil(5*time.Second, func() bool {
		id := draftID(h.State())
		return id != "" && h.State().Conversation(id).Model == "codex:haiku"
	})
}

func TestModelsAreGroupedByProvider(t *testing.T) {
	models := []agent.Model{
		{Tool: agent.Claude, ID: "opus", Name: "Claude Opus 5.5", Provider: "Anthropic"},
		{Tool: agent.Claude, ID: "a", Name: "everyapi/gpt-6.2-astra", Provider: "everyapi"},
		{Tool: agent.Claude, ID: "haiku", Name: "Claude Haiku 5.5", Provider: "Anthropic"},
		{Tool: agent.Claude, ID: "b", Name: "everyapi/kimi-k3", Provider: "everyapi"},
		{Tool: agent.Codex, ID: "gpt", Name: "GPT"},
	}
	var got []string
	for _, m := range byGroup(models) {
		got = append(got, modelGroup(m)+" "+m.ID)
	}
	want := []string{"Claude Code opus", "Claude Code haiku", "Claude Code · everyapi a", "Claude Code · everyapi b", "Codex gpt"}
	if !slices.Equal(got, want) {
		t.Fatalf("grouped %q, want %q", got, want)
	}
	if reflect.ValueOf(modelIcon(agent.Model{Tool: agent.Claude, Provider: "everyapi"})).Pointer() != reflect.ValueOf(everyAPIIcon).Pointer() {
		t.Fatal("a model served by EveryAPI does not wear its mark")
	}
}

func TestATurnSaysItsTokensAndSpeed(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node { return App{Model: Bind(cx, h), Dir: dir} }, nsgotest.Size(900, 640))
	app.WaitFor("id:composer", 5*time.Second)
	app.Type("id:composer", "hello")
	app.Press("role:button Send")
	// The fake agent read 1200 tokens and wrote 60 in 2s.
	app.WaitUntil(5*time.Second, func() bool { return hasText(app, "1.2k in · 60 out · 30 tok/s") })

	// A running turn counts what its call has read and is writing, and how fast, as it goes.
	app.Type("id:composer", "stream")
	app.Press("role:button Send")
	app.WaitUntil(5*time.Second, func() bool {
		return slices.ContainsFunc(app.Texts(), func(s string) bool {
			return strings.HasPrefix(s, "500 in · 100 out · ") && strings.HasSuffix(s, " tok/s")
		})
	})

	msgs := locales.In("en")
	turn := &transcript.Turn{Status: transcript.Completed, Started: time.Unix(0, 0), Ended: time.Unix(20, 0), Input: 900, Output: 50}
	// Time spent waiting for calls is no writing speed.
	if got := turnStats(msgs, turn, time.Unix(30, 0)); !slices.Equal(got, []string{"900 in", "50 out"}) {
		t.Fatalf("stats without timed writing: %q", got)
	}
	running := &transcript.Turn{Status: transcript.Running, Started: time.Unix(0, 0), Input: 1000, Output: 30, Paced: 30, Generating: time.Second, Stream: transcript.Stream{Bytes: 160, Since: time.Unix(8, 0)}}
	if got := turnStats(msgs, running, time.Unix(10, 0)); !slices.Equal(got, []string{"1.0k in", "70 out", "20 tok/s"}) {
		t.Fatalf("stats while a call streams: %q", got)
	}
	// Between calls, during tool execution or compaction, a running turn hides stale tok/s.
	running.Stream = transcript.Stream{}
	if got := turnStats(msgs, running, time.Unix(10, 0)); !slices.Equal(got, []string{"1.0k in", "30 out"}) {
		t.Fatalf("stats between calls: %q", got)
	}
	running.Status = transcript.Completed
	if got := turnStats(msgs, running, time.Unix(10, 0)); !slices.Equal(got, []string{"1.0k in", "30 out", "30 tok/s"}) {
		t.Fatalf("stats once settled: %q", got)
	}
	// Agents like ACP that report output alone omit input tokens; Simplified Chinese formats both cleanly.
	outOnly := &transcript.Turn{Status: transcript.Completed, Output: 60, Paced: 60, Generating: 2 * time.Second}
	if got := turnStats(msgs, outOnly, time.Unix(10, 0)); !slices.Equal(got, []string{"60 out", "30 tok/s"}) {
		t.Fatalf("output-only stats (en): %q", got)
	}
	zh := locales.In("zh-Hans")
	if got := turnStats(zh, outOnly, time.Unix(10, 0)); !slices.Equal(got, []string{"输出 60", "30 tok/s"}) {
		t.Fatalf("output-only stats (zh-Hans): %q", got)
	}
	fullZh := &transcript.Turn{Status: transcript.Completed, Input: 1200, Output: 60, Paced: 60, Generating: 2 * time.Second}
	if got := turnStats(zh, fullZh, time.Unix(10, 0)); !slices.Equal(got, []string{"输入 1.2k", "输出 60", "30 tok/s"}) {
		t.Fatalf("full stats (zh-Hans): %q", got)
	}
	if turnStats(msgs, &transcript.Turn{}, time.Unix(0, 0)) != nil {
		t.Fatal("a turn without tokens has stats")
	}
}

func TestPastedAndDroppedFilesGoWithTheMessage(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir, keep := t.TempDir(), t.TempDir()
	// Keep copies what has no file of its own, as an app whose agents run on this computer does.
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, h)
		m.Keep = func(f core.File) (string, error) {
			if f.Path != "" {
				return f.Path, nil
			}
			in, err := f.Open()
			if err != nil {
				return "", err
			}
			defer in.Close()
			data, err := io.ReadAll(in)
			if err != nil {
				return "", err
			}
			path := filepath.Join(keep, f.Name)
			return path, os.WriteFile(path, data, 0o600)
		}
		return App{Model: m, Dir: dir}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	app.WaitFor("id:composer", 5*time.Second)

	var screenshot bytes.Buffer
	if err := png.Encode(&screenshot, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	notes, extra := filepath.Join(dir, "notes.txt"), filepath.Join(dir, "extra.txt")
	for _, f := range []string{notes, extra} {
		if err := os.WriteFile(f, []byte("notes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A screenshot has no name, so it is called after its type.
	app.Paste("id:composer-input", core.PasteEvent{Files: []core.PastedFile{{MIME: "image/png", Data: screenshot.Bytes()}}})
	app.WaitFor("role:button Remove image.png", 5*time.Second)
	// A file copied in a file manager, or by a clipboard history, pastes as its URL.
	app.Paste("id:composer-input", core.PasteEvent{URIs: []string{"file://" + notes}})
	app.WaitFor("role:button Remove notes.txt", 5*time.Second)
	app.DropFiles("id:composer-input", "file://"+extra)
	app.WaitFor("role:button Remove extra.txt", 5*time.Second)
	app.Press("role:button Remove extra.txt")
	app.WaitUntil(5*time.Second, func() bool { return !app.Exists("role:button Remove extra.txt") })

	app.Type("id:composer", "what is wrong here?")
	app.Press("id:composer >> role:button Send")
	app.WaitUntil(5*time.Second, func() bool {
		turns := h.State().Conversations[0].Turns
		return len(turns) == 1 && turns[0].Status == transcript.Completed
	})
	if got, want := h.State().Conversations[0].Turns[0].Files, []string{filepath.Join(keep, "image.png"), notes}; !slices.Equal(got, want) {
		t.Fatalf("the message's files are %q, want %q", got, want)
	}
	if kept, err := os.ReadFile(filepath.Join(keep, "image.png")); err != nil || !bytes.Equal(kept, screenshot.Bytes()) {
		t.Fatalf("the screenshot was kept as %d bytes (%v), want %d", len(kept), err, screenshot.Len())
	}
	// Sending empties the composer of its files too.
	if app.Exists("role:button Remove image.png") || app.Exists("role:button Remove notes.txt") {
		t.Fatal("the composer still holds the files it sent")
	}
}

func TestAComposerWithoutKeepTakesNoFiles(t *testing.T) {
	app, h := startApp(t)
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	app.WaitFor("id:composer", 5*time.Second)
	app.Paste("id:composer-input", core.PasteEvent{Files: []core.PastedFile{{MIME: "image/png", Data: []byte("png")}}})
	app.Settle()
	if app.Exists("role:button Remove image.png") {
		t.Fatal("a composer whose model keeps no files took a pasted one")
	}
}

func TestRemovingAnAttachmentLeavesTheSameFileAttachedAgain(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, h)
		m.Keep = func(f core.File) (string, error) { return f.Path, nil }
		return App{Model: m, Dir: dir}
	}, nsgotest.Size(900, 640))
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	app.WaitFor("id:composer", 5*time.Second)

	notes := filepath.Join(dir, "notes-of-a-long-afternoon.txt")
	if err := os.WriteFile(notes, []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	const remove = "role:button Remove notes-of-a-long-afternoon.txt"
	for range 6 {
		app.DropFiles("id:composer-input", "file://"+notes)
	}
	app.WaitUntil(5*time.Second, func() bool { return len(app.Query(remove)) == 6 })

	editor := app.Find("id:composer-input").Bounds()
	rows := map[float64]bool{}
	for _, b := range app.Query(remove) {
		r := b.Bounds()
		if right := r.Origin.X + r.Size.Width; right > editor.Origin.X+editor.Size.Width+1 {
			t.Fatalf("an attachment ends at %v, past the composer's %v", right, editor.Origin.X+editor.Size.Width)
		}
		rows[float64(r.Origin.Y)] = true
	}
	if len(rows) < 2 {
		t.Fatalf("six attachments sit in %d row, want them wrapped", len(rows))
	}

	app.Press(remove + " >> nth=2")
	app.WaitUntil(5*time.Second, func() bool { return len(app.Query(remove)) == 5 })
	app.Settle()
	if n := len(app.Query(remove)); n != 5 {
		t.Fatalf("removing one of six attachments of the same file left %d", n)
	}
}

// Enter pressed again after it removed an attachment leaves the next one, even one of the same file.
func TestASecondEnterLeavesTheNextAttachment(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	dir := t.TempDir()
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, h)
		m.Keep = func(f core.File) (string, error) { return f.Path, nil }
		return App{Model: m, Dir: dir}
	}, nsgotest.Size(900, 640), nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}))
	app.WaitUntil(5*time.Second, func() bool { return len(h.State().Conversations) == 1 && h.State().Ready() })
	app.WaitFor("id:composer", 5*time.Second)

	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	const remove = "role:button Remove notes.txt"
	for range 4 {
		app.DropFiles("id:composer-input", "file://"+notes)
	}
	app.WaitUntil(5*time.Second, func() bool { return len(app.Query(remove)) == 4 })
	app.Focus(remove + " >> nth=1")
	app.Key("Enter")
	app.Settle()
	if n := len(app.Query(remove)); n != 3 {
		t.Fatalf("Enter on one of four attachments left %d, want 3", n)
	}
	app.Key("Enter")
	app.Settle()
	if n := len(app.Query(remove)); n != 3 {
		t.Fatalf("a second Enter left %d attachments, want 3", n)
	}
}

func TestPathBase(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"/", ""},
		{"///", ""},
		{`\\\`, ""},
		{"plain.go", "plain.go"},
		{"/a/b/c.go", "c.go"},
		{"/a/b/c/", "c"},
		{`C:\Users\dev\main.go`, "main.go"},
		{`C:\Users\dev\`, "dev"},
		{`a\b/c\`, "c"},
	} {
		if got := pathBase(tc.in); got != tc.want {
			t.Errorf("pathBase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

type countingStateReader struct {
	*host.Host
	mu          sync.Mutex
	stateCalls  int
	turnsByConv map[string]int
}

func (c *countingStateReader) State() agio.State {
	c.mu.Lock()
	c.stateCalls++
	c.mu.Unlock()
	return c.Host.State()
}

func (c *countingStateReader) ConversationTurns(id string, sinceRev uint64) (string, uint64, []*transcript.Turn, bool, bool) {
	c.mu.Lock()
	if c.turnsByConv == nil {
		c.turnsByConv = map[string]int{}
	}
	c.turnsByConv[id]++
	c.mu.Unlock()
	return c.Host.ConversationTurns(id, sinceRev)
}

func TestModelRefreshUsesStateReaderAndCachesUnchangedTurns(t *testing.T) {
	h := host.New(host.Options{Env: []string{}, Tools: []agent.Tool{agent.Claude},
		Drivers: map[agent.Tool]agent.Driver{agent.Claude: &fakeagent.Driver{}}, Home: t.TempDir()})
	t.Cleanup(func() { h.Close() })
	obs := &countingStateReader{Host: h}

	id1, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := h.Create(agio.Create{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		m := Bind(cx, obs)
		return core.View{Children: []core.Node{
			core.Text{ContentFunc: live(m, func() string {
				c1, c2 := m.Conversation(id1), m.Conversation(id2)
				s1, s2 := "", ""
				if len(c1.Turns) > 0 && c1.Turns[len(c1.Turns)-1].Final() != nil {
					s1 = c1.Turns[len(c1.Turns)-1].Final().Text
				}
				if len(c2.Turns) > 0 && c2.Turns[len(c2.Turns)-1].Final() != nil {
					s2 = c2.Turns[len(c2.Turns)-1].Final().Text
				}
				return s1 + "|" + s2
			})},
		}}
	}, nsgotest.Size(400, 300))
	app.WaitUntil(5*time.Second, func() bool { return h.StateSummary().Ready() })

	if err := h.Send(id1, agio.Message{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Send(id2, agio.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	app.WaitUntil(5*time.Second, func() bool {
		return hasText(app, "echo: first|echo: second")
	})

	obs.mu.Lock()
	stateCalls := obs.stateCalls
	id2Before := obs.turnsByConv[id2]
	obs.mu.Unlock()
	if stateCalls != 0 {
		t.Fatalf("Model called full State() %d times instead of StateReader", stateCalls)
	}

	// Sending another turn to id1 must not re-fetch turns for id2.
	if err := h.Send(id1, agio.Message{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	app.WaitUntil(5*time.Second, func() bool {
		return hasText(app, "echo: third|echo: second")
	})

	obs.mu.Lock()
	id2After := obs.turnsByConv[id2]
	obs.mu.Unlock()
	if id2After != id2Before {
		t.Fatalf("unchanged conversation %s had ConversationTurns called %d extra times", id2, id2After-id2Before)
	}
}

func TestStepsAndTaskGroupsParity(t *testing.T) {
	msgs := locales.In("en")
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	turn := transcript.New("t1", "check", nil, now)
	turn.Apply(agent.Event{Type: agent.ThinkingDone, Segment: "th1", Text: "Plan\nMore"})
	turn.Apply(agent.Event{Type: agent.ToolStart, Segment: "b1", Tool: "Bash", Preview: "go test"})
	turn.Apply(agent.Event{Type: agent.ToolEnd, Segment: "b1", Tool: "Bash", Text: "ok"})
	turn.Apply(agent.Event{Type: agent.ToolStart, Segment: "r1", Tool: "READ", Preview: "/a/b/main.go"})
	turn.Apply(agent.Event{Type: agent.ToolEnd, Segment: "r1", Tool: "READ", Text: "pkg"})
	turn.Apply(agent.Event{Type: agent.TextDone, Segment: "mid", Text: "Intermediate"})
	turn.Apply(agent.Event{Type: agent.ToolStart, Segment: "e1", Tool: "Write", Preview: "/a/b/out.go"})
	turn.Apply(agent.Event{Type: agent.TextDone, Segment: "fin", Text: "Final reply"})

	md := func(text string) chat.View { return nil }
	got := steps(msgs, turn, md)
	if len(got) != 3 {
		t.Fatalf("len(steps) = %d, want 3: %+v", len(got), got)
	}
	if got[0].ID != "g-th1" || len(got[0].Activities) != 3 || !strings.Contains(got[0].Title, "1 command") || !strings.Contains(got[0].Title, "1 file read") {
		t.Fatalf("step 0 = %+v", got[0])
	}
	if got[0].Activities[2].Detail != "main.go" {
		t.Fatalf("read detail = %q, want main.go", got[0].Activities[2].Detail)
	}
	if got[1].ID != "mid" || len(got[1].Activities) != 0 {
		t.Fatalf("step 1 = %+v", got[1])
	}
	if got[2].ID != "g-e1" || len(got[2].Activities) != 1 || !strings.Contains(got[2].Title, "Running") {
		t.Fatalf("step 2 = %+v", got[2])
	}

	// Out-of-order conversations must still be sorted newest-first inside each group.
	convs := []*agio.Conversation{
		{ID: "draft", Bound: false},
		{ID: "today-old", Bound: true, Updated: now.Add(-2 * time.Hour)},
		{ID: "today-new", Bound: true, Updated: now.Add(-10 * time.Minute)},
		{ID: "run-old", Bound: true, Running: true, Updated: now.Add(-5 * time.Minute)},
		{ID: "run-new", Bound: true, Running: true, Updated: now.Add(-1 * time.Minute)},
		{ID: "older", Bound: true, Updated: now.Add(-40 * 24 * time.Hour)},
	}
	groups := taskGroups(msgs, agio.State{Conversations: convs}, now)
	if len(groups) != 3 || groups[0].key != "running" || groups[1].key != "today" || groups[2].key != "older" {
		t.Fatalf("groups = %+v", groups)
	}
	if groups[0].tasks[0].ID != "run-new" || groups[0].tasks[1].ID != "run-old" {
		t.Fatalf("running order = %v, %v", groups[0].tasks[0].ID, groups[0].tasks[1].ID)
	}
	if groups[1].tasks[0].ID != "today-new" || groups[1].tasks[1].ID != "today-old" {
		t.Fatalf("today order = %v, %v", groups[1].tasks[0].ID, groups[1].tasks[1].ID)
	}
}
