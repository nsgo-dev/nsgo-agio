package chatview

import (
	"cmp"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/chatview/locales"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
	"github.com/nsgo-dev/nsgo/ui"
	"github.com/nsgo-dev/nsgo/ui/chat"
)

func quotaWindowRow(msgs locales.Messages, w quota.Window, now time.Time) chat.QuotaRow {
	left := min(max(100-w.Percent, 0), 100)
	row := chat.QuotaRow{Label: quotaWindowLabel(msgs, w), Value: msgs.QuotaLeft(strconv.Itoa(int(math.RoundToEven(left)))), Fraction: left / 100, Pace: quotaPace(w, now)}
	if !w.ResetsAt.IsZero() {
		row.Detail = quotaReset(msgs, w.ResetsAt, now)
	}
	return row
}

func quotaBalanceRow(msgs locales.Messages, b quota.Balance) chat.QuotaRow {
	label := msgs.QuotaBalance()
	if b.Spent {
		label = msgs.QuotaSpent()
	}
	return chat.QuotaRow{Label: label, Value: formatBalance(b), Fraction: -1}
}

// quotaRows are an account's limits as rows: a bar of what is left for
// each window, marked with its pace, and an amount for each balance.
func quotaRows(msgs locales.Messages, q *agio.Quota, now time.Time) []chat.QuotaRow {
	if q.Usage == nil {
		return nil
	}
	total := len(q.Usage.Windows) + len(q.Usage.Balances)
	if total == 0 {
		return nil
	}
	rows := make([]chat.QuotaRow, 0, total)
	for _, w := range q.Usage.Windows {
		rows = append(rows, quotaWindowRow(msgs, w, now))
	}
	for _, b := range q.Usage.Balances {
		rows = append(rows, quotaBalanceRow(msgs, b))
	}
	return rows
}

// QuotaInfo describes how an account appears in quota rings and panels.
// Empty fields fall back to the provider's defaults.
type QuotaInfo struct {
	Name      string
	Icon      func() *core.SVG
	UsagePage string
}

func resolveQuotaInfo(info func(quota.Provider) QuotaInfo, p quota.Provider) (name string, icon func() *core.SVG, page string) {
	name, icon, page = p.Name(), quotaIcon(p), p.UsagePage()
	if info != nil {
		q := info(p)
		if q.Name != "" {
			name = q.Name
		}
		if q.Icon != nil {
			icon = q.Icon
		}
		if q.UsagePage != "" {
			page = q.UsagePage
		}
	}
	return name, icon, page
}

// quotaPanel is an account's limits with the time to its next read, a
// refresh and a link to its usage page. It rebuilds when the note or
// plan changes so a cleared error disappears without closing its popover.
func quotaPanel(m *Model, msgs locales.Messages, p quota.Provider, info func(quota.Provider) QuotaInfo) core.Node {
	find := func() *agio.Quota { return providerQuota(m.State(), p) }
	key := func() string {
		q := find()
		name, _, page := resolveQuotaInfo(info, p)
		plan := ""
		if q.Usage != nil {
			plan = q.Usage.Plan
		}
		return name + "\x00" + page + "\x00" + plan + "\x00" + quotaNote(msgs, q)
	}
	return region(m, key, func(*core.Scope) core.Node {
		q := find()
		name, icon, page := resolveQuotaInfo(info, p)
		o := chat.Quota{ID: string(p), Title: name, Leading: leading(icon), Note: quotaNote(msgs, q),
			RefreshLabel: msgs.QuotaRefresh(name),
			Loading:      live(m, func() bool { q := find(); return q.Usage == nil && q.Err == "" && !q.NoCredentials && !q.Expired }),
			Refreshing:   live(m, func() bool { return find().Checking }),
			Rows:         live(m, func() []chat.QuotaRow { return quotaRows(msgs, find(), m.now()) }),
			Countdown:    live(m, func() string { return quotaCountdown(msgs, find(), m.now()) }),
			OnRefresh:    func() { m.Do(func(b agio.Backend) error { b.RefreshQuota(p); return nil }, nil) }}
		if q.Usage != nil && q.Usage.Plan != "" {
			o.Title += " · " + q.Usage.Plan
		}
		if page != "" {
			o.OpenLabel = msgs.QuotaOpenPage(name)
			o.OnOpen = func() { m.cx.OpenURL(page, nil) }
		}
		return o
	})
}

// providerQuota is an account's limits, empty before they are read.
func providerQuota(s agio.State, p quota.Provider) *agio.Quota {
	for _, q := range s.Quotas {
		if q.Provider == p {
			return &q
		}
	}
	return &agio.Quota{Provider: p}
}

// quotaFailed reports whether an account has no limits to show because
// reading them failed.
func quotaFailed(q *agio.Quota) int {
	if q.Usage == nil && (q.Err != "" || q.NoCredentials || q.Expired) {
		return 1
	}
	return 0
}

// quotaStatus is why an account has no limit to show, in a word or two;
// its panel's note explains.
func quotaStatus(msgs locales.Messages, q *agio.Quota) string {
	switch {
	case q.Expired:
		return msgs.QuotaExpiredShort()
	case q.NoCredentials, q.Err != "":
		return msgs.QuotaUnavailable()
	}
	return msgs.QuotaRefreshing()
}

// quotaNote explains a failed read. Earlier limits stay meaningful while
// the provider rate-limits reads, so that says nothing.
func quotaNote(msgs locales.Messages, q *agio.Quota) string {
	switch {
	case q.NoCredentials:
		return msgs.QuotaSignin()
	case q.Err == "", q.Usage != nil && q.Status == http.StatusTooManyRequests:
		return ""
	case q.Expired:
		return msgs.QuotaExpired()
	case q.Status == http.StatusTooManyRequests:
		return msgs.QuotaRateLimited()
	case q.Status == http.StatusUnauthorized || q.Status == http.StatusForbidden:
		if q.Message != "" {
			return q.Message
		}
		return msgs.QuotaSignin()
	}
	return msgs.QuotaFailed(q.Err)
}

// quotaPace is the share of a window that would be left had it been used
// evenly: the time to its reset as a share of its length, zero when either
// is unknown or the reset is past.
func quotaPace(w quota.Window, now time.Time) float64 {
	if w.Minutes <= 0 || w.ResetsAt.IsZero() {
		return 0
	}
	return min(max(float64(w.ResetsAt.Sub(now))/float64(time.Duration(w.Minutes)*time.Minute), 0), 1)
}

func quotaWindowLabel(msgs locales.Messages, w quota.Window) string {
	var label string
	switch {
	case w.Minutes <= 0:
		label = msgs.QuotaLimit()
	case w.Minutes == 7*24*60:
		label = msgs.QuotaWeekly()
	case w.Minutes < 24*60:
		label = msgs.QuotaHours((w.Minutes + 59) / 60)
	default:
		label = msgs.QuotaDays((w.Minutes + 24*60 - 1) / (24 * 60))
	}
	if w.Scope != "" {
		label += " · " + w.Scope
	}
	return label
}

// quotaReset uses the two largest whole units remaining, dropping a zero
// second unit, with seconds rounded up.
func quotaReset(msgs locales.Messages, at, now time.Time) string {
	d := at.Sub(now)
	switch {
	case d <= 0:
		return msgs.QuotaResetsSoon()
	case d < time.Minute:
		return msgs.QuotaResetsSeconds(int((d + time.Second - 1) / time.Second))
	case d < time.Hour:
		return msgs.QuotaResetsMinutes(int(d / time.Minute))
	case d < 24*time.Hour:
		hours, minutes := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if minutes == 0 {
			return msgs.QuotaResetsHours(hours)
		}
		return msgs.QuotaResetsHoursMinutes(hours, minutes)
	}
	days, hours := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour)
	if hours == 0 {
		return msgs.QuotaResetsDays(days)
	}
	return msgs.QuotaResetsDaysHours(days, hours)
}

// quotaCountdown is the time to the next read as MM:SS, with hours for
// longer backoffs, rounded up so it never shows zero early.
func quotaCountdown(msgs locales.Messages, q *agio.Quota, now time.Time) string {
	if q.Checking || q.Next.IsZero() {
		return msgs.QuotaRefreshing()
	}
	d := max(q.Next.Sub(now), 0)
	seconds := int64((d + time.Second - 1) / time.Second)
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

func formatBalance(b quota.Balance) string {
	switch b.Currency {
	case "CNY":
		return "¥" + b.Amount
	case "USD":
		return "$" + b.Amount
	}
	return b.Amount + " " + b.Currency
}

// quotaSummary is the one limit the sidebar shows for an account: the
// shortest window limiting all of its models, unless one is exhausted,
// then the one that blocks longest, else a balance. Windows scoped to some
// models count only when no other applies. It uses the latest limits read,
// never assuming a window refilled once its reset passed.
func quotaSummaryWindowBefore(a, b quota.Window) bool {
	if (a.Scope == "") != (b.Scope == "") {
		return a.Scope == ""
	}
	return quotaWindowBefore(a, b)
}

func quotaSummary(msgs locales.Messages, q *agio.Quota, now time.Time) (chat.QuotaRow, bool) {
	if q == nil || q.Usage == nil {
		return chat.QuotaRow{}, false
	}
	u := q.Usage
	index := -1
	for i, w := range u.Windows {
		if index < 0 || quotaSummaryWindowBefore(w, u.Windows[index]) {
			index = i
		}
	}
	if index < 0 {
		if len(u.Balances) == 0 {
			return chat.QuotaRow{}, false
		}
		r := quotaBalanceRow(msgs, u.Balances[0])
		if u.Balances[0].Spent {
			// Alone, a sum spent would read as a balance.
			r.Value = msgs.QuotaSpentAmount(r.Value)
		}
		return r, true
	}
	return quotaWindowRow(msgs, u.Windows[index], now), true
}

func quotaWindowBefore(a, b quota.Window) bool {
	if aOut, bOut := a.Percent >= 100, b.Percent >= 100; aOut != bOut {
		return aOut
	} else if aOut {
		return quotaResetsLater(a, b)
	}
	if a.Minutes != b.Minutes {
		return a.Minutes > 0 && (b.Minutes <= 0 || a.Minutes < b.Minutes)
	}
	return quotaResetsLater(b, a)
}

// quotaResetsLater orders unknown reset times last.
func quotaResetsLater(a, b quota.Window) bool {
	if a.ResetsAt.IsZero() || b.ResetsAt.IsZero() {
		return a.ResetsAt.IsZero() && !b.ResetsAt.IsZero()
	}
	return a.ResetsAt.After(b.ResetsAt)
}

// Quotas list each enabled account on two lines: its mark, name and
// what is left of its limit, then a bar of it, opening all of its limits.
// A balance has no bar, nor an account whose limits could not be read,
// which says why instead. Enabled, when set, filters the accounts shown.
// An app with a window of its own places them itself; App shows QuotaRings
// in its sidebar's footer instead.
type Quotas struct {
	Model   *Model
	Enabled func(quota.Provider) bool
	Info    func(quota.Provider) QuotaInfo
}

// Render implements core.Node.
func (q Quotas) Render(cx *core.Scope) core.Node { return quotas(cx, q.Model, q.Enabled, q.Info) }

func quotas(cx *core.Scope, m *Model, enabled func(quota.Provider) bool, info func(quota.Provider) QuotaInfo) core.Node {
	visible := func(item *agio.Quota) bool {
		return enabled == nil || enabled(item.Provider)
	}
	// The panels' titles and notes are fixed, so they rebuild the lines.
	key := func() string {
		msgs := locales.For(cx)
		var b strings.Builder
		b.WriteString(i18n.Language(cx))
		for _, q := range m.State().Quotas {
			if !visible(&q) {
				continue
			}
			name, _, _ := resolveQuotaInfo(info, q.Provider)
			r, ok := quotaSummary(msgs, &q, time.Time{})
			b.WriteByte('\x01')
			if quotaFailed(&q) != 0 {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
			b.WriteByte('\x00')
			b.WriteString(string(q.Provider))
			b.WriteByte('\x01')
			b.WriteString(name)
			b.WriteByte('\x01')
			b.WriteString(quotaNote(msgs, &q))
			b.WriteByte('\x01')
			if ok && r.Fraction >= 0 {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
			if q.Usage != nil {
				b.WriteByte('\x01')
				b.WriteString(q.Usage.Plan)
			}
		}
		return b.String()
	}
	return region(m, key, func(cx *core.Scope) core.Node {
		msgs := locales.For(cx)
		var lines []core.Node
		// Accounts whose limits cannot be read, such as an expired
		// sign-in, go last.
		var items []agio.Quota
		for _, q := range m.State().Quotas {
			if visible(&q) {
				items = append(items, q)
			}
		}
		slices.SortStableFunc(items, func(a, b agio.Quota) int {
			return cmp.Compare(quotaFailed(&a), quotaFailed(&b))
		})
		for _, q := range items {
			lines = append(lines, quotaLine(cx, m, msgs, q.Provider, info))
		}
		if len(lines) == 0 {
			return core.Group(nil)
		}
		return core.View{TestID: "quotas", Style: core.Style{Padding: core.Edges{Top: 8, Right: 12, Left: 12}, Gap: 2, FlexShrink: core.NoShrink, MinWidth: core.Pt(0)}, Children: lines}
	})
}

// quotaLine is an account's line in the sidebar. Its bar warns from 20%
// left and alerts from 5%, as the limits' panel does.
func quotaLine(cx *core.Scope, m *Model, msgs locales.Messages, p quota.Provider, info func(quota.Provider) QuotaInfo) core.Node {
	colors := ui.ColorsOf(cx)
	name, icon, _ := resolveQuotaInfo(info, p)
	summary := live(m, func() chat.QuotaRow { r, _ := quotaSummary(msgs, providerQuota(m.State(), p), m.now()); return r })
	value := core.Text{ContentFunc: live(m, func() string {
		q := providerQuota(m.State(), p)
		if r, ok := quotaSummary(msgs, q, m.now()); ok {
			return r.Value
		}
		return quotaStatus(msgs, q)
	}), Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorTextMuted}}
	value.Style.FlexShrink = core.NoShrink
	children := []core.Node{row(6, mark(icon, 13), fillLine(name, 12.5, core.ColorText), value)}
	if r, ok := quotaSummary(msgs, providerQuota(m.State(), p), time.Time{}); ok && r.Fraction >= 0 {
		children = append(children, core.View{Style: core.Style{Height: core.Pt(4), CornerRadius: 2, Overflow: core.Hidden, Background: ui.ColorTrack},
			Children: []core.Node{core.View{Style: core.Style{Height: core.Pct(100), CornerRadius: 2}, StyleFunc: func() core.Style {
				f := summary().Fraction
				fill := colors.Accent()
				switch {
				case f <= 0.05:
					fill = colors.Danger()
				case f <= 0.2:
					fill = colors.Warn()
				}
				return core.Style{Width: core.Pct(float32(100 * min(max(f, 0), 1))), Background: fill}
			}}}})
	}
	open := core.NewSignal(cx, false)
	return base.Popover{Open: open.Get, OnOpenChange: func(v bool, _ base.Reason) { open.Set(v) }, Placement: core.PlaceTop, Align: core.AlignStart, Offset: 4, Margin: 8,
		Label: msgs.QuotaDetails(name), TestID: "quota-" + string(p),
		Style: core.Style{Padding: core.Symmetric(6, 8), CornerRadius: 6, Gap: 6, MinWidth: core.Pt(0)},
		StyleFunc: func() core.Style {
			s := core.Style{Hover: &core.Style{Background: ui.Alpha(colors.Text(), .05)}, Focus: ui.FocusRing(-2)}
			if open.Get() {
				s.Background = ui.Alpha(colors.Text(), .05)
			}
			return s
		},
		Trigger:    column(6, children...),
		PopupStyle: core.Style{Width: core.Pt(340), MaxWidth: core.Pct(100), Padding: core.All(14), Gap: 14},
		PopupStyleFunc: func() core.Style {
			return ui.FinOf(cx).Menu().Over(core.Style{CornerRadius: ui.RadiusCard, BorderWidth: 1, Color: colors.Text()})
		},
		Children: []core.Node{quotaPanel(m, msgs, p, info)}}
}

// fullBalance is the balance a ring draws full: balances are amounts, not
// shares, so a ring shows them against it, a full one above it.
const fullBalance = 500

// ringFraction is the share of an account's ring drawn: what is left of
// its tightest window, or its balance against fullBalance; -1 while
// nothing is read. pace is the tightest window's, zero for a balance.
func ringFraction(msgs locales.Messages, q *agio.Quota, now time.Time) (fraction, pace float64) {
	r, ok := quotaSummary(msgs, q, now)
	if !ok {
		return -1, 0
	}
	if r.Fraction >= 0 {
		return r.Fraction, r.Pace
	}
	for _, b := range q.Usage.Balances {
		var amount float64
		if _, err := fmt.Sscan(strings.ReplaceAll(b.Amount, ",", ""), &amount); err == nil {
			return min(max(amount/fullBalance, 0), 1), 0
		}
	}
	return -1, 0
}

// QuotaRings end the sidebar's footer with a ring for each enabled account:
// what is left of its limit around its mark, opening all of its limits.
// Enabled, when set, filters the accounts shown.
type QuotaRings struct {
	Model   *Model
	Enabled func(quota.Provider) bool
	Info    func(quota.Provider) QuotaInfo
}

// Render implements core.Node.
func (q QuotaRings) Render(cx *core.Scope) core.Node {
	return quotaRings(cx, q.Model, q.Enabled, q.Info)
}

func quotaRings(cx *core.Scope, m *Model, enabled func(quota.Provider) bool, info func(quota.Provider) QuotaInfo) core.Node {
	visible := func(item *agio.Quota) bool {
		return enabled == nil || enabled(item.Provider)
	}
	// The rings follow which accounts show; each draws its own share.
	key := func() string {
		var b strings.Builder
		b.WriteString(i18n.Language(cx))
		for _, item := range m.State().Quotas {
			if visible(&item) {
				name, _, _ := resolveQuotaInfo(info, item.Provider)
				b.WriteByte('\x00')
				b.WriteString(string(item.Provider))
				b.WriteByte('\x01')
				b.WriteString(name)
			}
		}
		return b.String()
	}
	return region(m, key, func(cx *core.Scope) core.Node {
		msgs := locales.For(cx)
		var rings []core.Node
		for _, item := range m.State().Quotas {
			if visible(&item) {
				rings = append(rings, quotaRing(cx, m, msgs, item.Provider, info))
			}
		}
		if len(rings) == 0 {
			return core.Group(nil)
		}
		return core.View{TestID: "quotas", Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 2, FlexShrink: core.NoShrink}, Children: rings}
	})
}

// quotaRing is an account's ring, warning from 20% left and alerting from
// 5%, and marked across at its pace, as its limits' panel does.
func quotaRing(cx *core.Scope, m *Model, msgs locales.Messages, p quota.Provider, info func(quota.Provider) QuotaInfo) core.Node {
	colors := ui.ColorsOf(cx)
	name, icon, _ := resolveQuotaInfo(info, p)
	type share struct{ fraction, pace float64 }
	ringShare := live(m, func() share {
		f, pace := ringFraction(msgs, providerQuota(m.State(), p), m.now())
		return share{f, pace}
	})
	ring := core.Canvas{Style: core.Style{Position: core.Absolute, Top: core.Pt(4), Left: core.Pt(4), Width: core.Pt(24), Height: core.Pt(24)},
		Draw: func(d *core.Drawing, s core.Size) {
			const stroke = 2.5
			r := (float32(s.Width) - stroke) / 2
			x, y := float32(s.Width)/2, float32(s.Height)/2
			d.SetLineWidth(stroke)
			d.BeginPath().Arc(x, y, r, 0, 2*math.Pi, false).SetStrokeColor(colors.Track()).Stroke()
			ring := ringShare()
			if f := ring.fraction; f > 0 {
				fill := colors.Accent()
				switch {
				case f <= 0.05:
					fill = colors.Danger()
				case f <= 0.2:
					fill = colors.Warn()
				}
				d.BeginPath().Arc(x, y, r, -math.Pi/2, -math.Pi/2+float32(min(f, 1))*2*math.Pi, false).SetStrokeColor(fill).Stroke()
			}
			if ring.pace > 0 {
				a := -math.Pi/2 + ring.pace*2*math.Pi
				cos, sin := float32(math.Cos(a)), float32(math.Sin(a))
				inner, outer := r-stroke/2-1, r+stroke/2
				d.SetLineWidth(1.5).BeginPath().MoveTo(x+inner*cos, y+inner*sin).LineTo(x+outer*cos, y+outer*sin).SetStrokeColor(colors.Text()).Stroke()
			}
		}}
	open := core.NewSignal(cx, false)
	return base.Popover{Open: open.Get, OnOpenChange: func(v bool, _ base.Reason) { open.Set(v) }, Placement: core.PlaceTop, Align: core.AlignEnd, Offset: 4, Margin: 8,
		Label: msgs.QuotaDetails(name), TestID: "quota-" + string(p),
		Style: core.Style{Width: core.Pt(32), Height: core.Pt(32), CornerRadius: 8, AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter, FlexShrink: core.NoShrink},
		StyleFunc: func() core.Style {
			s := core.Style{Hover: &core.Style{Background: ui.Alpha(colors.Text(), .05)}, Focus: ui.FocusRing(-2)}
			if open.Get() {
				s.Background = ui.Alpha(colors.Text(), .05)
			}
			return s
		},
		Trigger:    core.View{Style: core.Style{Width: core.Pt(32), Height: core.Pt(32), AlignItems: core.AlignCenter, JustifyContent: core.JustifyCenter}, Children: []core.Node{ring, mark(icon, 10)}},
		PopupStyle: core.Style{Width: core.Pt(320), MaxWidth: core.Pct(100), Padding: core.All(14), Gap: 14},
		PopupStyleFunc: func() core.Style {
			return ui.FinOf(cx).Menu().Over(core.Style{CornerRadius: ui.RadiusCard, BorderWidth: 1, Color: colors.Text()})
		},
		Children: []core.Node{quotaPanel(m, msgs, p, info)}}
}
