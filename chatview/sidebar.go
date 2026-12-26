package chatview

import (
	"slices"
	"strconv"
	"strings"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo-agio/transcript"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// draft reports whether c is a task not started yet, which New task
// composes and the sidebar leaves out.
func draft(c *agio.Conversation) bool {
	return !c.Bound && len(c.Turns) == 0 && !c.Running && !c.Starting && !c.Loading && c.Cursor == ""
}

// draftID is New task's draft, or "".
func draftID(s agio.State) string {
	for _, c := range s.Conversations {
		if draft(c) {
			return c.ID
		}
	}
	return ""
}

// running reports whether c's agent starts or works.
func running(c *agio.Conversation) bool { return c.Running || c.Starting }

// lastActive is when c was last active.
func lastActive(c *agio.Conversation) time.Time {
	if c.Updated.IsZero() {
		return c.Created
	}
	return c.Updated
}

// period groups the tasks that stopped working by local calendar day: a
// task falls into the first period it is old enough for, the last one
// unbounded.
type period struct {
	key  string
	name func(locales.Messages) string
	days int
}

var periods = []period{
	{"today", locales.Messages.Today, 0},
	{"yesterday", locales.Messages.Yesterday, 1},
	{"week", locales.Messages.PreviousWeek, 7},
	{"month", locales.Messages.PreviousMonth, 30},
	{"older", locales.Messages.Older, -1},
}

func periodCutoffs(now time.Time) [4]time.Time {
	y, mo, d := now.Date()
	midnight := time.Date(y, mo, d, 0, 0, 0, 0, now.Location())
	return [4]time.Time{
		midnight,
		midnight.AddDate(0, 0, -1),
		midnight.AddDate(0, 0, -7),
		midnight.AddDate(0, 0, -30),
	}
}

func periodOfWithCutoffs(cutoffs [4]time.Time, t time.Time) int {
	for i, c := range cutoffs {
		if !t.Before(c) {
			return i
		}
	}
	return len(periods) - 1
}

// periodOf is the index of the period of a task last active at t.
func periodOf(now, t time.Time) int {
	return periodOfWithCutoffs(periodCutoffs(now), t)
}

// taskGroup is a sidebar group's key, title and tasks.
type taskGroup struct {
	key, title string
	tasks      []*agio.Conversation
}

// taskGroups are the running tasks, then the others by period, most
// recently active first; drafts are left out and empty groups too.
func taskGroups(msgs locales.Messages, s agio.State, now time.Time) []taskGroup {
	list := make([]*agio.Conversation, 0, len(s.Conversations))
	for _, c := range s.Conversations {
		if !draft(c) {
			list = append(list, c)
		}
	}
	if len(list) == 0 {
		return nil
	}
	slices.SortStableFunc(list, func(x, y *agio.Conversation) int { return lastActive(y).Compare(lastActive(x)) })
	groups := make([]taskGroup, 1+len(periods))
	groups[0] = taskGroup{key: "running", title: msgs.RunningTasks()}
	for i, p := range periods {
		groups[1+i] = taskGroup{key: p.key, title: p.name(msgs)}
	}
	cutoffs := periodCutoffs(now)
	for _, c := range list {
		i := 0
		if !running(c) {
			i = 1 + periodOfWithCutoffs(cutoffs, lastActive(c))
		}
		groups[i].tasks = append(groups[i].tasks, c)
	}
	return slices.DeleteFunc(groups, func(g taskGroup) bool { return len(g.tasks) == 0 })
}

// sidebar lists the tasks in collapsible groups with their counts, none
// selected while the app's page shows. Its rows are built again only when
// what they show changes.
func (a App) sidebar(cx *core.Scope, selected, page *core.Signal[string]) core.Node {
	m := a.Model
	// closed are the groups folded away; folding bumps folds.
	closed, folds := map[string]bool{}, core.NewSignal(cx, 0)
	key := core.NewMemo(cx, live(m, func() string {
		msgs := locales.For(cx)
		var b strings.Builder
		b.WriteString(i18n.Language(cx))
		b.WriteByte(';')
		for _, g := range taskGroups(msgs, m.State(), time.Now()) {
			b.WriteString(g.key)
			b.WriteByte(':')
			for _, c := range g.tasks {
				b.WriteString(c.ID)
				b.WriteString(c.Title)
				b.WriteString(c.Dir)
				b.WriteByte(',')
			}
		}
		return b.String()
	}))
	sections := func() []ui.SidebarSection {
		key.Get()
		var sections []ui.SidebarSection
		cx.Untrack(func() {
			msgs := locales.For(cx)
			groups := taskGroups(msgs, m.State(), time.Now())
			if len(groups) == 0 {
				note := core.Text{Content: msgs.NoTasks(), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
				sections = []ui.SidebarSection{{Note: note}}
				return
			}
			for _, g := range groups {
				var items []ui.SidebarItem
				for _, c := range g.tasks {
					items = append(items, a.taskItem(msgs, c))
				}
				sections = append(sections, ui.SidebarSection{Title: g.title, Collapsible: true, Items: items, TestID: "tasks-" + g.key,
					Trailing: core.Text{Content: strconv.Itoa(len(g.tasks)), Style: core.Style{FontSize: 11, FontWeight: ui.Regular, Color: core.ColorTextMuted}},
					Open:     func() bool { folds.Get(); return !closed[g.key] },
					OnOpenChange: func(open bool) {
						closed[g.key] = !open
						folds.Update(func(n int) int { return n + 1 })
					}})
			}
		})
		return sections
	}
	// A task shows over the app's page, even the one selected under it.
	return ui.Sidebar{SectionsFunc: sections, TestID: "tasks",
		Selected: func() string {
			if page.Get() != "" {
				return ""
			}
			return selected.Get()
		},
		OnSelect: func(id string) {
			page.Set("")
			selected.Set(id)
		}}
}

// taskItem is a task's row: its title, and below it the name of the folder
// it works in and its working time, with a context menu removing it.
func (a App) taskItem(msgs locales.Messages, c *agio.Conversation) ui.SidebarItem {
	m := a.Model
	id, title := c.ID, c.Title
	if title == "" {
		title = msgs.Untitled()
	}
	return ui.SidebarItem{ID: id, Text: title, TestID: "task-" + id, Content: taskRow{m: m, id: id, title: title, dir: pathBase(c.Dir)},
		Menu: []core.Node{ui.MenuItem{Text: msgs.RemoveConversation(), Icon: lucide.Trash, Variant: ui.MenuItemDanger,
			OnSelect: func() { m.Do(func(b agio.Backend) error { return b.Remove(id) }, nil) }}}}
}

// taskRow is a sidebar row's content. Its time is the running turn's, in
// the accent color, else the turns' together.
type taskRow struct {
	m          *Model
	id         string
	title, dir string
}

// Render implements core.Node.
func (r taskRow) Render(cx *core.Scope) core.Node {
	colors := ui.ColorsOf(cx)
	msgs := locales.For(cx)
	conv := func() *agio.Conversation { return r.m.Conversation(r.id) }
	title := core.Text{Content: r.title, Style: core.Style{FontSize: 13.5, FontWeight: ui.Regular, Color: core.ColorText}}
	title.MaxLines = 1
	title.Style = title.Style.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})
	dir := core.Text{Content: r.dir, Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
	dir.MaxLines = 1
	dir.Style = dir.Style.Merge(core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})
	worked := live(r.m, func() string {
		c := conv()
		var d time.Duration
		for _, t := range c.Turns {
			switch {
			case t.Started.IsZero():
			case t.Status == transcript.Running:
				d += r.m.now().Sub(t.Started)
			case t.Ended.After(t.Started):
				d += t.Ended.Sub(t.Started)
			}
		}
		if d <= 0 {
			return ""
		}
		return duration(msgs, d)
	})
	clock := core.Text{ContentFunc: worked, Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
	clock.Style.FlexShrink = core.NoShrink
	clock.StyleFunc = live(r.m, func() core.Style {
		if running(conv()) {
			return core.Style{Color: colors.Accent()}
		}
		return core.Style{Color: colors.Muted()}
	})
	return core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Padding: core.Symmetric(7, 0), Gap: 3}, Children: []core.Node{
		title,
		core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, MinWidth: core.Pt(0)}, Children: []core.Node{dir, clock}},
	}}
}
