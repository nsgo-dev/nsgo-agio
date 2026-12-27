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

const (
	kindRun uint8 = iota
	kindRead
	kindEdit
	kindSearch
	kindList
	kindTool
	kindCount
	kindThink = kindCount
	kindTotal = kindThink + 1
)

// activityKindID maps tool names, which drivers align with pi's built-in
// tools, to the compact kind IDs activities are grouped and counted by.
func activityKindID(s *transcript.Segment) uint8 {
	if s.Kind == transcript.Thinking {
		return kindThink
	}
	switch s.Tool {
	case "bash":
		return kindRun
	case "read":
		return kindRead
	case "edit", "write":
		return kindEdit
	case "grep", "find", "web_search":
		return kindSearch
	case "ls":
		return kindList
	}
	switch len(s.Tool) {
	case 2:
		if strings.EqualFold(s.Tool, "ls") {
			return kindList
		}
	case 4:
		switch {
		case strings.EqualFold(s.Tool, "bash"):
			return kindRun
		case strings.EqualFold(s.Tool, "read"):
			return kindRead
		case strings.EqualFold(s.Tool, "edit"):
			return kindEdit
		case strings.EqualFold(s.Tool, "grep"), strings.EqualFold(s.Tool, "find"):
			return kindSearch
		}
	case 5:
		if strings.EqualFold(s.Tool, "write") {
			return kindEdit
		}
	case 10:
		if strings.EqualFold(s.Tool, "web_search") {
			return kindSearch
		}
	}
	return kindTool
}

func actionNameByID(m locales.Messages, kind uint8) string {
	switch kind {
	case kindThink:
		return m.ActionThink()
	case kindRun:
		return m.ActionRun()
	case kindRead:
		return m.ActionRead()
	case kindEdit:
		return m.ActionEdit()
	case kindSearch:
		return m.ActionSearch()
	case kindList:
		return m.ActionList()
	default:
		return m.ActionTool()
	}
}

func activityCountByID(m locales.Messages, kind uint8, count int) string {
	switch kind {
	case kindRun:
		return m.CountRun(count)
	case kindRead:
		return m.CountRead(count)
	case kindEdit:
		return m.CountEdit(count)
	case kindSearch:
		return m.CountSearch(count)
	case kindList:
		return m.CountList(count)
	default:
		return m.CountTool(count)
	}
}

// steps groups consecutive thinking and tool segments into activity
// groups; intermediate assistant text stays prose between them.
func steps(m locales.Messages, t *transcript.Turn, markdown func(text string) chat.View) []chat.Step {
	segs := t.Segments
	if len(segs) == 0 {
		return nil
	}
	final := t.Final()
	running := t.Status == transcript.Running

	totalSteps := 0
	totalActs := 0
	inGroup := false
	for _, s := range segs {
		if s == final {
			continue
		}
		if s.Kind == transcript.Text {
			if inGroup {
				totalSteps++
				inGroup = false
			}
			totalSteps++
		} else {
			inGroup = true
			totalActs++
		}
	}
	if inGroup {
		totalSteps++
	}
	if totalSteps == 0 {
		return nil
	}

	out := make([]chat.Step, 0, totalSteps)
	var actsBuf []chat.Activity
	if totalActs > 0 {
		actsBuf = make([]chat.Activity, totalActs)
	}
	actOff := 0

	// Cache per-kind action labels and singular count labels for this call.
	var actionNames [kindTotal]string
	var actionSet [kindTotal]bool
	getAction := func(kind uint8) string {
		if !actionSet[kind] {
			actionNames[kind] = actionNameByID(m, kind)
			actionSet[kind] = true
		}
		return actionNames[kind]
	}
	var countCache [kindCount][3]string
	var countCacheSet [kindCount][3]bool
	getCount := func(kind uint8, n int) string {
		if n >= 1 && n <= 3 {
			if !countCacheSet[kind][n-1] {
				countCache[kind][n-1] = activityCountByID(m, kind, n)
				countCacheSet[kind][n-1] = true
			}
			return countCache[kind][n-1]
		}
		return activityCountByID(m, kind, n)
	}

	var titleBuf strings.Builder
	var counts [kindCount]int
	var order [kindCount]uint8
	nOrder := 0
	pending := false
	groupStart := -1
	groupLen := 0

	flush := func(isLast bool) {
		if groupLen == 0 {
			return
		}
		acts := actsBuf[actOff-groupLen : actOff : actOff]
		var title string
		if isLast && running && segs[len(segs)-1].Kind != transcript.Text {
			last := segs[len(segs)-1]
			if last.Kind == transcript.Thinking {
				title = m.ThinkingStatus()
			} else {
				lastAct := acts[len(acts)-1]
				title = strings.TrimSpace(lastAct.Action + " " + lastAct.Detail)
			}
		} else if nOrder == 0 {
			title = m.Thought()
		} else {
			var activities string
			if nOrder == 1 {
				idx := order[0]
				activities = getCount(idx, counts[idx])
			} else {
				titleBuf.Reset()
				for i := range nOrder {
					if i > 0 {
						titleBuf.WriteString(" · ")
					}
					idx := order[i]
					titleBuf.WriteString(getCount(idx, counts[idx]))
				}
				activities = titleBuf.String()
			}
			if running && pending {
				title = m.Running(activities)
			} else {
				title = m.Ran(activities)
			}
		}
		out = append(out, chat.Step{ID: "g-" + segs[groupStart].ID, Title: title, Activities: acts})
		counts = [kindCount]int{}
		nOrder = 0
		pending = false
		groupStart = -1
		groupLen = 0
	}

	for i, s := range segs {
		if s == final {
			continue
		}
		if s.Kind == transcript.Text {
			flush(false)
			out = append(out, chat.Step{ID: s.ID, Message: markdown(s.Text)})
			continue
		}
		if groupStart < 0 {
			groupStart = i
		}
		kind := activityKindID(s)
		if kind != kindThink {
			if counts[kind] == 0 {
				order[nOrder] = kind
				nOrder++
			}
			counts[kind]++
			pending = pending || s.Status == transcript.Running
		}
		actsBuf[actOff] = buildActivity(s, kind, getAction(kind))
		actOff++
		groupLen++
	}
	flush(true)
	return out
}

func buildActivity(s *transcript.Segment, kind uint8, action string) chat.Activity {
	act := chat.Activity{ID: s.ID, Action: action, Status: chatStatus(s.Status)}
	body := s.Text
	switch kind {
	case kindThink:
		act.Icon, act.Detail = lucide.Brain, agent.FirstLine(s.Text)
		act.Content = func(*core.Scope) core.Node { return segmentBody(body, false) }
		return act
	case kindRun:
		act.Icon, act.Detail = lucide.Terminal, s.Preview
	case kindRead:
		act.Icon, act.Detail = lucide.FileText, pathBase(s.Preview)
	case kindEdit:
		act.Icon, act.Detail = lucide.FilePen, pathBase(s.Preview)
	case kindSearch:
		act.Icon, act.Detail = lucide.Search, s.Preview
	case kindList:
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

func activity(m locales.Messages, s *transcript.Segment) chat.Activity {
	kind := activityKindID(s)
	return buildActivity(s, kind, actionNameByID(m, kind))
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
