package chatview

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo-agio/transcript"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui/chat"
)

// activityKind maps tool names, which drivers align with pi's built-in
// tools, to the kinds activities are grouped and counted by.
func activityKind(s *transcript.Segment) string {
	if s.Kind == transcript.Thinking {
		return "think"
	}
	switch s.Tool {
	case "bash":
		return "run"
	case "read":
		return "read"
	case "edit", "write":
		return "edit"
	case "grep", "find", "web_search":
		return "search"
	case "ls":
		return "list"
	}
	switch {
	case strings.EqualFold(s.Tool, "bash"):
		return "run"
	case strings.EqualFold(s.Tool, "read"):
		return "read"
	case strings.EqualFold(s.Tool, "edit"), strings.EqualFold(s.Tool, "write"):
		return "edit"
	case strings.EqualFold(s.Tool, "grep"), strings.EqualFold(s.Tool, "find"), strings.EqualFold(s.Tool, "web_search"):
		return "search"
	case strings.EqualFold(s.Tool, "ls"):
		return "list"
	}
	return "tool"
}

const (
	kindRun = iota
	kindRead
	kindEdit
	kindSearch
	kindList
	kindTool
	kindCount
)

var kindNames = [kindCount]string{"run", "read", "edit", "search", "list", "tool"}

func activityKindIndex(kind string) int {
	switch kind {
	case "run":
		return kindRun
	case "read":
		return kindRead
	case "edit":
		return kindEdit
	case "search":
		return kindSearch
	case "list":
		return kindList
	default:
		return kindTool
	}
}

func actionName(m locales.Messages, kind string) string {
	switch kind {
	case "think":
		return m.ActionThink()
	case "run":
		return m.ActionRun()
	case "read":
		return m.ActionRead()
	case "edit":
		return m.ActionEdit()
	case "search":
		return m.ActionSearch()
	case "list":
		return m.ActionList()
	}
	return m.ActionTool()
}

func activityCount(m locales.Messages, kind string, count int) string {
	switch kind {
	case "run":
		return m.CountRun(count)
	case "read":
		return m.CountRead(count)
	case "edit":
		return m.CountEdit(count)
	case "search":
		return m.CountSearch(count)
	case "list":
		return m.CountList(count)
	}
	return m.CountTool(count)
}

// groupTitle summarizes a group, such as "Ran 2 commands · 1 file read".
func groupTitle(m locales.Messages, group []*transcript.Segment, running bool) string {
	var counts [kindCount]int
	var order [kindCount]uint8
	nOrder := 0
	pending := false
	for _, s := range group {
		kind := activityKind(s)
		if kind == "think" {
			continue // reasoning is not something the agent ran
		}
		idx := activityKindIndex(kind)
		if counts[idx] == 0 {
			order[nOrder] = uint8(idx)
			nOrder++
		}
		counts[idx]++
		pending = pending || s.Status == transcript.Running
	}
	if nOrder == 0 {
		return m.Thought()
	}
	var activities string
	if nOrder == 1 {
		idx := order[0]
		activities = activityCount(m, kindNames[idx], counts[idx])
	} else {
		var b strings.Builder
		for i := range nOrder {
			if i > 0 {
				b.WriteString(" · ")
			}
			idx := order[i]
			b.WriteString(activityCount(m, kindNames[idx], counts[idx]))
		}
		activities = b.String()
	}
	if running && pending {
		return m.Running(activities)
	}
	return m.Ran(activities)
}

// steps groups consecutive thinking and tool segments into activity
// groups; intermediate assistant text stays prose between them.
func steps(m locales.Messages, t *transcript.Turn, markdown func(text string) chat.View) []chat.Step {
	final := t.Final()
	running := t.Status == transcript.Running
	var out []chat.Step
	var group []*transcript.Segment
	flush := func() {
		if len(group) == 0 {
			return
		}
		acts := make([]chat.Activity, len(group))
		for i, s := range group {
			acts[i] = activity(m, s)
		}
		out = append(out, chat.Step{ID: "g-" + group[0].ID, Title: groupTitle(m, group, running), Activities: acts})
		group = group[:0]
	}
	for _, s := range t.Segments {
		if s == final {
			continue
		}
		if s.Kind == transcript.Text {
			flush()
			out = append(out, chat.Step{ID: s.ID, Message: markdown(s.Text)})
			continue
		}
		group = append(group, s)
	}
	flush()
	if n := len(out); n > 0 && running && len(out[n-1].Activities) > 0 {
		// A live group shows the latest activity as its title.
		if last := t.Segments[len(t.Segments)-1]; last.Kind != transcript.Text {
			out[n-1].Title = liveTitle(m, last)
		}
	}
	return out
}

func activity(m locales.Messages, s *transcript.Segment) chat.Activity {
	kind := activityKind(s)
	act := chat.Activity{ID: s.ID, Action: actionName(m, kind), Status: chatStatus(s.Status)}
	body := s.Text
	switch kind {
	case "think":
		act.Icon, act.Detail = lucide.Brain, agent.FirstLine(s.Text)
		act.Content = func(*core.Scope) core.Node { return segmentBody(body, false) }
		return act
	case "run":
		act.Icon, act.Detail = lucide.Terminal, s.Preview
	case "read":
		act.Icon, act.Detail = lucide.FileText, pathBase(s.Preview)
	case "edit":
		act.Icon, act.Detail = lucide.FilePen, pathBase(s.Preview)
	case "search":
		act.Icon, act.Detail = lucide.Search, s.Preview
	case "list":
		act.Icon, act.Detail = lucide.FolderOpen, s.Preview
	default:
		act.Icon, act.Detail = lucide.Wrench, strings.TrimSpace(s.Tool+" "+s.Preview)
	}
	if strings.TrimSpace(s.Text) != "" {
		act.Mono, act.MaxHeight = true, 320
		act.Content = func(*core.Scope) core.Node { return segmentBody(body, true) }
	}
	return act
}

func liveTitle(m locales.Messages, s *transcript.Segment) string {
	if s.Kind == transcript.Thinking {
		return m.ThinkingStatus()
	}
	act := activity(m, s)
	return strings.TrimSpace(act.Action + " " + act.Detail)
}

// chatStatus is a turn's or segment's status in chat's terms.
func chatStatus(s transcript.Status) chat.Status {
	switch s {
	case transcript.Completed:
		return chat.Completed
	case transcript.Failed:
		return chat.Failed
	case transcript.Cancelled:
		return chat.Cancelled
	}
	return chat.Running
}

func duration(m locales.Messages, d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return m.DurationSeconds(int(d / time.Second))
	case d < time.Hour:
		return m.DurationMinutes(int(d/time.Minute), int(d%time.Minute)/int(time.Second))
	case d < 48*time.Hour:
		return m.DurationHours(int(d/time.Hour), int(d%time.Hour)/int(time.Minute))
	}
	return m.DurationDays(int(d / (24 * time.Hour)))
}

func thinkingLabel(m locales.Messages, level string) string {
	switch level {
	case "":
		return m.Thinking()
	case "minimal":
		return m.ThinkingMinimal()
	case "low":
		return m.ThinkingLow()
	case "medium":
		return m.ThinkingMedium()
	case "high":
		return m.ThinkingHigh()
	case "xhigh":
		return m.ThinkingXhigh()
	case "max":
		return m.ThinkingMax()
	case "ultra":
		return m.ThinkingUltra()
	}
	return level
}

// tierLabel translates the tiers whose meaning is known.
func tierLabel(m locales.Messages, t agent.Tier) string {
	switch t.ID {
	case "priority", "fast":
		return m.TierFast()
	}
	return t.Name
}

// modelGroup heads a model's tool, with the provider for tools that route to
// several, as in "pi · anthropic", and for Claude Code's models served by a
// gateway, as in "Claude Code · everyapi".
func modelGroup(m agent.Model) string {
	routed := m.Tool == agent.Pi || m.Tool == agent.Builtin || m.Tool == agent.Claude && m.Provider != "Anthropic"
	if routed && m.Provider != "" {
		return m.Tool.Name() + " · " + m.Provider
	}
	return m.Tool.Name()
}

// turnStats are a turn's tokens, read and written, and how fast its model writes: while a call streams, that call's pace from the estimate of what it wrote; once the turn settles, over the writing time of the calls that could be timed, never over time spent waiting for a call. None while the agent reports and streams none.
func turnStats(m locales.Messages, t *transcript.Turn, now time.Time) []string {
	in, out := t.Input, t.Output+t.Stream.Tokens()
	if in <= 0 && out <= 0 {
		return nil
	}
	var stats []string
	if in > 0 {
		stats = append(stats, m.TurnInputTokens(formatTokens(in)))
	}
	if out > 0 {
		stats = append(stats, m.TurnOutputTokens(formatTokens(out)))
	}
	var speed float64
	switch {
	case t.Status == transcript.Running:
		// Under half a second is too little text to tell a pace.
		if !t.Stream.Since.IsZero() {
			if took := now.Sub(t.Stream.Since); took >= time.Second/2 {
				speed = float64(t.Stream.Tokens()) / took.Seconds()
			}
		}
	case t.Generating > 0:
		speed = float64(t.Paced) / t.Generating.Seconds()
	}
	if speed > 0 && speed <= transcript.MaxSpeed {
		format := "%.0f"
		if speed < 10 {
			format = "%.1f"
		}
		stats = append(stats, m.TurnSpeed(fmt.Sprintf(format, speed)))
	}
	return stats
}

func formatTokens(n int64) string {
	switch {
	case n >= 999_500:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}

// pathBase is a path's last element, on any system's paths.
func pathBase(p string) string {
	end := len(p)
	for end > 0 && (p[end-1] == '/' || p[end-1] == '\\') {
		end--
	}
	if end == 0 {
		return ""
	}
	start := end
	for start > 0 && p[start-1] != '/' && p[start-1] != '\\' {
		start--
	}
	return p[start:end]
}
