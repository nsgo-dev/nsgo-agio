// Package usage discovers saved coding-agent sessions on disk in read-only mode,
// streams their JSONL logs into normalized non-overlapping token usage buckets,
// and computes or estimates USD costs from an offline model pricing table.
//
// It is headless and product-neutral: it imports no UI, SQLite, or cgo packages
// and never creates, modifies, locks, or deletes any file in scanned directories.
package usage

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// CostSource indicates how a call or session's USD cost was obtained.
type CostSource string

const (
	// CostSourceReported indicates an authoritative cost reported by the agent or gateway.
	CostSourceReported CostSource = "reported"
	// CostSourceEstimated indicates an offline estimate derived from token buckets and LookupPricing.
	CostSourceEstimated CostSource = "estimated"
	// CostSourceUnpriced indicates no reported cost and no matching offline model pricing.
	CostSourceUnpriced CostSource = "unpriced"
)

// DiscoverOptions configures read-only session discovery across coding agents.
type DiscoverOptions struct {
	// Home overrides the user's home directory when non-empty.
	Home string
	// Env provides environment overrides such as CLAUDE_CONFIG_DIR and CODEX_HOME.
	Env []string
	// BuiltinSessionsDir points to the Built-in agent's sessions directory;
	// Built-in sessions are skipped when empty.
	BuiltinSessionsDir string
	// Tools optionally restricts discovery to the listed tools. When empty, all
	// supported tools (Claude, Codex, Antigravity, Built-in) are scanned.
	Tools []agent.Tool
}

// SessionFile identifies one discovered session file and its change fingerprint.
type SessionFile struct {
	Tool            agent.Tool
	SessionID       string
	ParentSessionID string
	Path            string
	MetaPath        string
	Size            int64
	ModTimeUnixNano int64
}

// Call represents one deduplicated model API call with normalized non-overlapping
// input token buckets.
type Call struct {
	// Seq is the 1-based sequential call index within the session.
	Seq        int
	OccurredAt time.Time
	Model      string
	Gateway    string
	// UncachedInput excludes cached reads and cache writes.
	UncachedInput int64
	CacheRead     int64
	CacheWrite    int64
	// Output is total output tokens (including Reasoning when reported).
	Output int64
	// Reasoning is the reasoning-token subset of Output when reported.
	Reasoning  int64
	CostUSD    float64
	CostSource CostSource
}

// Session holds parsed metadata, aggregated normalized token buckets, USD cost,
// and ordered per-call usage events for one saved agent conversation.
type Session struct {
	Tool            agent.Tool
	SessionID       string
	ParentSessionID string
	Path            string
	MetaPath        string
	Title           string
	Workspace       string
	PrimaryModel    string
	Gateway         string
	StartedAt       time.Time
	UpdatedAt       time.Time
	TurnCount       int
	UncachedInput   int64
	CacheRead       int64
	CacheWrite      int64
	Output          int64
	Reasoning       int64
	CostUSD         float64
	CostSource      CostSource
	Calls           []Call
}

// ParseSession opens sf read-only and streams its session log (plus optional
// metadata sidecar for Built-in) into a normalized Session summary and Calls list.
func ParseSession(sf SessionFile) (Session, error) {
	f, err := os.Open(sf.Path)
	if err != nil {
		return Session{}, err
	}
	defer f.Close()

	var sess Session
	switch sf.Tool {
	case agent.Builtin:
		sess, err = parseBuiltin(f, sf.MetaPath)
	default:
		sess, err = Parse(sf.Tool, f)
	}
	if err != nil {
		return Session{}, err
	}

	sess.Tool = sf.Tool
	if sess.SessionID == "" || sf.Tool != agent.Codex {
		if sf.SessionID != "" {
			sess.SessionID = sf.SessionID
		}
	}
	if sf.ParentSessionID != "" {
		sess.ParentSessionID = sf.ParentSessionID
	}
	sess.Path = sf.Path
	sess.MetaPath = sf.MetaPath

	if sess.UpdatedAt.IsZero() && sf.ModTimeUnixNano > 0 {
		sess.UpdatedAt = time.Unix(0, sf.ModTimeUnixNano).UTC()
	}
	if sess.StartedAt.IsZero() && !sess.UpdatedAt.IsZero() {
		sess.StartedAt = sess.UpdatedAt
	}
	return sess, nil
}

// Parse streams a saved JSONL session log for tool from r into a normalized
// Session summary and ordered Calls slice.
func Parse(tool agent.Tool, r io.Reader) (Session, error) {
	switch tool {
	case agent.Claude:
		return parseClaude(r)
	case agent.Codex:
		return parseCodex(r)
	case agent.Antigravity:
		return parseAntigravity(r)
	case agent.Builtin:
		return parseBuiltin(r, "")
	default:
		return Session{}, fmt.Errorf("usage: unsupported tool %q", tool)
	}
}

// streamJSONL reads r line-by-line with bounded steady-state memory, tolerating
// arbitrarily long lines and ignoring an unterminated trailing line if its JSON
// is incomplete. Non-EOF I/O errors are returned.
func streamJSONL(r io.Reader, handle func(line []byte, terminated bool)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var overflow bytes.Buffer
	for {
		frag, err := br.ReadSlice('\n')
		var line []byte
		if err == bufio.ErrBufferFull {
			overflow.Reset()
			overflow.Write(frag)
			for err == bufio.ErrBufferFull {
				frag, err = br.ReadSlice('\n')
				overflow.Write(frag)
			}
			line = overflow.Bytes()
		} else {
			line = frag
		}
		terminated := len(line) > 0 && line[len(line)-1] == '\n'
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			handle(trimmed, terminated)
		}
		if overflow.Cap() > 256<<10 {
			overflow = bytes.Buffer{}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func recordTimestamp(sess *Session, ts time.Time) {
	if ts.IsZero() {
		return
	}
	ts = ts.UTC()
	if sess.StartedAt.IsZero() || ts.Before(sess.StartedAt) {
		sess.StartedAt = ts
	}
	if sess.UpdatedAt.IsZero() || ts.After(sess.UpdatedAt) {
		sess.UpdatedAt = ts
	}
}

func parseTimestamp(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

const maxTitleRunes = 160

// cleanTitle extracts a concise single-line title from a user prompt.
func cleanTitle(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Unwrap Antigravity <USER_REQUEST> wrapper if present.
	if rest, ok := strings.CutPrefix(s, "<USER_REQUEST>"); ok {
		if end := strings.Index(rest, "</USER_REQUEST>"); end >= 0 {
			rest = rest[:end]
		}
		s = strings.TrimSpace(rest)
	}
	var line string
	for _, part := range strings.Split(s, "\n") {
		part = strings.TrimSpace(part)
		if part != "" {
			line = part
			break
		}
	}
	if line == "" {
		return ""
	}
	if utf8.RuneCountInString(line) <= maxTitleRunes {
		return line
	}
	runes := []rune(line)
	return strings.TrimSpace(string(runes[:maxTitleRunes-1])) + "…"
}

// finalizeSession computes aggregated token totals, sequence numbers, primary
// model, gateway, and cost summary from sess.Calls.
func finalizeSession(sess *Session) {
	sess.UncachedInput = 0
	sess.CacheRead = 0
	sess.CacheWrite = 0
	sess.Output = 0
	sess.Reasoning = 0
	sess.CostUSD = 0

	type modelStats struct {
		calls  int
		tokens int64
		last   int
	}
	models := make(map[string]*modelStats)
	var hasReported, hasEstimated bool

	for i := range sess.Calls {
		c := &sess.Calls[i]
		c.Seq = i + 1
		sess.UncachedInput += c.UncachedInput
		sess.CacheRead += c.CacheRead
		sess.CacheWrite += c.CacheWrite
		sess.Output += c.Output
		sess.Reasoning += c.Reasoning
		sess.CostUSD += c.CostUSD
		switch c.CostSource {
		case CostSourceReported:
			hasReported = true
		case CostSourceEstimated:
			hasEstimated = true
		}
		if c.Model != "" {
			st := models[c.Model]
			if st == nil {
				st = &modelStats{}
				models[c.Model] = st
			}
			st.calls++
			st.tokens += c.UncachedInput + c.CacheRead + c.CacheWrite + c.Output
			st.last = i
		}
		if sess.Gateway == "" && c.Gateway != "" {
			sess.Gateway = c.Gateway
		}
	}

	if len(models) > 0 {
		var bestModel string
		var best modelStats
		for m, st := range models {
			if bestModel == "" ||
				st.calls > best.calls ||
				(st.calls == best.calls && st.tokens > best.tokens) ||
				(st.calls == best.calls && st.tokens == best.tokens && st.last > best.last) {
				bestModel = m
				best = *st
			}
		}
		sess.PrimaryModel = bestModel
	}

	switch {
	case hasReported && !hasEstimated:
		sess.CostSource = CostSourceReported
	case hasReported && hasEstimated:
		sess.CostSource = CostSourceEstimated
	case hasEstimated:
		sess.CostSource = CostSourceEstimated
	default:
		sess.CostSource = CostSourceUnpriced
	}
}

// reconcileReportedCost applies an authoritative session-level reported cost
// (for example Claude Code's cost-state totalCostUSD) to sess and reconciles
// per-call costs proportionally so call costs sum cleanly to the session total.
func reconcileReportedCost(sess *Session, reportedTotal float64) {
	if reportedTotal <= 0 {
		return
	}
	sess.CostUSD = reportedTotal
	sess.CostSource = CostSourceReported
	if len(sess.Calls) == 0 {
		return
	}

	var estSum float64
	var tokSum int64
	for _, c := range sess.Calls {
		estSum += c.CostUSD
		tokSum += c.UncachedInput + c.CacheRead + c.CacheWrite + c.Output
	}
	for i := range sess.Calls {
		c := &sess.Calls[i]
		switch {
		case estSum > 0:
			c.CostUSD = reportedTotal * (c.CostUSD / estSum)
		case tokSum > 0:
			toks := c.UncachedInput + c.CacheRead + c.CacheWrite + c.Output
			c.CostUSD = reportedTotal * (float64(toks) / float64(tokSum))
		default:
			c.CostUSD = reportedTotal / float64(len(sess.Calls))
		}
		c.CostSource = CostSourceReported
	}
}
