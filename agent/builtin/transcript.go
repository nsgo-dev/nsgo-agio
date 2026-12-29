package builtin

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

const noToolResultNote = "[harness] this tool call has no result: the turn stopped before it returned"

type sessionMeta struct {
	API                   API      `json:"api,omitempty"`
	Dir                   string   `json:"dir,omitempty"`
	Model                 string   `json:"model,omitempty"`
	Provider              string   `json:"provider,omitempty"`
	Turn                  int      `json:"turn"`
	ToolCalls             int      `json:"tool_calls"`
	TranscriptEdits       int      `json:"transcript_edits"`
	Compactions           int      `json:"compactions"`
	InputTokens           int64    `json:"input_tokens"`
	CachedTokens          int64    `json:"cached_tokens"`
	CacheWriteTokens      int64    `json:"cache_write_tokens,omitempty"`
	OutputTokens          int64    `json:"output_tokens"`
	LastContextTokens     int64    `json:"last_context_tokens"`
	CostUSD               float64  `json:"cost_usd,omitempty"`
	HasCost               bool     `json:"has_cost,omitempty"`
	RequestEnds           []int    `json:"request_ends,omitempty"`
	StartTime             int64    `json:"start_time"`
	TranscriptSHA         string   `json:"transcript_sha,omitempty"`
	TranscriptEditPending bool     `json:"transcript_edit_pending,omitempty"`
	MCPWarnings           []string `json:"mcp_warnings,omitempty"`
}

func (s *session) transcriptPath() string { return filepath.Join(s.root, "transcript.json") }
func (s *session) lastGoodPath() string {
	return filepath.Join(s.root, ".state", "transcript.last_good.json")
}
func (s *session) metaPath() string    { return filepath.Join(s.root, ".state", "meta.json") }
func (s *session) journalPath() string { return filepath.Join(s.root, "journal.jsonl") }

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeJSONAtomic(path string, v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return raw, nil
}

func (s *session) currentAPI() API {
	return resolveAPI(s.meta.API, "")
}

func (s *session) activeProvider() apiProvider {
	if s.providers == nil {
		return providerForAPI(s.currentAPI())
	}
	return s.providers.forAPI(s.currentAPI())
}

func (s *session) loadState(targetAPI API) {
	targetAPI = resolveAPI(targetAPI, "")
	var metaOnDisk bool
	if raw, err := os.ReadFile(s.metaPath()); err == nil {
		if json.Unmarshal(raw, &s.meta) == nil {
			metaOnDisk = true
		}
	}
	if s.meta.StartTime == 0 {
		s.meta.StartTime = time.Now().Unix()
	}
	s.editedPending = s.meta.TranscriptEditPending

	storedAPI := targetAPI
	if metaOnDisk {
		storedAPI = resolveAPI(s.meta.API, "")
	}

	loaded := false
	if raw, err := os.ReadFile(s.transcriptPath()); err == nil {
		if items, perr := parseTranscriptBytes(raw); perr == nil {
			s.items = items
			s.transcriptSHA = shaHex(raw)
			s.savedLen = len(s.items)
			loaded = true
		}
	}
	if !loaded {
		if raw, err := os.ReadFile(s.lastGoodPath()); err == nil {
			if items, perr := parseTranscriptBytes(raw); perr == nil {
				s.items = items
				s.savedLen = len(s.items)
				loaded = true
			}
		}
	}

	if loaded && len(s.items) > 0 && storedAPI != targetAPI {
		if converted, err := convertItems(s.items, storedAPI, targetAPI); err == nil {
			s.items = converted
			s.savedLen = len(s.items)
			s.editedPending = false
			s.meta.RequestEnds = nil
		}
	}
	s.meta.API = targetAPI
}

// switchProtocol converts the in-memory and on-disk transcript when the active
// model's resolved API changes, refreshing meta.json and transcript.last_good.json
// without touching journal.jsonl.
func (s *session) switchProtocol(targetAPI API) error {
	targetAPI = resolveAPI(targetAPI, "")
	fromAPI := s.currentAPI()
	if fromAPI == targetAPI {
		return nil
	}
	s.loadTranscriptIfEdited()
	if len(s.items) > 0 {
		converted, err := convertItems(s.items, fromAPI, targetAPI)
		if err != nil {
			return err
		}
		s.items = converted
	}
	s.meta.API = targetAPI
	s.meta.RequestEnds = nil
	s.clearKeepaliveSnapshot()
	s.editedPending = false
	if err := s.saveTranscript(true); err != nil {
		return err
	}
	s.saveMeta()
	return nil
}

func parseTranscriptBytes(raw []byte) ([]map[string]any, error) {
	var wrapped struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Items != nil {
		return wrapped.Items, nil
	}
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err == nil && list != nil {
		return list, nil
	}
	return nil, errors.New(`expected {"items": [ {...}, ... ]}`)
}

func (s *session) saveTranscript(good bool) error {
	s.meta.TranscriptEditPending = s.editedPending
	items := s.items
	if items == nil {
		items = []map[string]any{}
	}
	raw, err := writeJSONAtomic(s.transcriptPath(), map[string]any{"items": items})
	if err != nil {
		return err
	}
	s.transcriptSHA = shaHex(raw)
	s.savedLen = len(s.items)
	s.meta.TranscriptSHA = s.transcriptSHA
	if good && !s.editedPending {
		_ = os.WriteFile(s.lastGoodPath(), raw, 0o644)
	}
	return nil
}

func (s *session) saveMeta() {
	_, _ = writeJSONAtomic(s.metaPath(), s.meta)
}

// loadTranscriptIfEdited adopts manual changes the model (or user) made to
// transcript.json on disk. Any items appended in memory since the last save
// (e.g. mid-turn assistant output and tool results) are preserved after the
// edited prefix.
func (s *session) loadTranscriptIfEdited() bool {
	raw, err := os.ReadFile(s.transcriptPath())
	if err != nil {
		return false
	}
	h := shaHex(raw)
	if h == s.transcriptSHA {
		return false
	}
	before := s.savedLen
	if before > len(s.items) {
		before = len(s.items)
	}
	tail := append([]map[string]any(nil), s.items[before:]...)

	items, err := parseTranscriptBytes(raw)
	if err != nil {
		s.notes = append(s.notes, fmt.Sprintf("[harness] transcript.json was edited but could not be loaded (%v); the previous transcript is used.", err))
		s.transcriptSHA = h
		return false
	}

	old := s.items[:before]
	prefixLen := commonItemPrefix(old, items)
	s.pruneRequestEnds(prefixLen)
	s.clearKeepaliveSnapshot()
	s.items = append(items, tail...)
	s.transcriptSHA = h
	s.editedPending = true
	s.meta.TranscriptEdits++

	kept := ""
	if len(tail) > 0 {
		kept = fmt.Sprintf("; the %d items of the current turn were appended after them", len(tail))
	}
	s.notes = append(s.notes, fmt.Sprintf("[harness] loaded your edited transcript.json (%d -> %d items%s).", before, len(items), kept))
	s.freezeImages()

	if est := estimateEditedTokens(s.contextTokens(), old, items); est > 0 {
		s.contextEst = est
	}
	return true
}

func (s *session) freezeImages() bool {
	changed, warnings := freezeTranscriptImages(s.items, s.dir, s.root)
	if len(warnings) > 0 {
		s.notes = append(s.notes, warnings...)
	}
	return changed
}

// rollbackTranscript restores transcript.last_good.json when the API rejects a
// manually edited transcript.json.
func (s *session) rollbackTranscript(reason string) bool {
	raw, err := os.ReadFile(s.lastGoodPath())
	if err != nil {
		return false
	}
	items, err := parseTranscriptBytes(raw)
	if err != nil {
		return false
	}
	s.items = items
	s.pruneRequestEnds(len(items))
	s.clearKeepaliveSnapshot()
	s.editedPending = false
	s.contextEst = 0
	s.notes = append(s.notes, fmt.Sprintf("[harness] your edited transcript.json was rejected by the API (%s); restored the previous good transcript.", reason))
	s.flushNotes()
	_ = s.saveTranscript(true)
	s.saveMeta()
	return true
}

func (s *session) flushNotes() {
	if len(s.notes) == 0 {
		return
	}
	s.items = append(s.items, s.activeProvider().BuildHarnessItem(strings.Join(s.notes, "\n")))
	s.notes = nil
}

// pairOpenCalls inserts synthetic error tool results for any assistant tool
// calls lacking a matching result (for example after an abort or crash).
func (s *session) pairOpenCalls() int {
	repaired, added := s.activeProvider().PairOpenCalls(s.items)
	if added > 0 {
		s.items = repaired
		s.notes = append(s.notes, fmt.Sprintf("[harness] %d tool call(s) had no result because the turn stopped before they returned; each got an error result. Re-run them if still needed.", added))
	}
	return added
}

func (s *session) contextTokens() int64 {
	if s.contextEst > 0 {
		return s.contextEst
	}
	return s.meta.LastContextTokens
}

func estimateEditedTokens(prev int64, before, after []map[string]any) int64 {
	if prev <= 0 {
		return 0
	}
	bSize, bImg := textSize(before)
	aSize, aImg := textSize(after)
	if bSize == 0 {
		return 0
	}
	const imageTokens = 1500
	textTok := max(prev-int64(bImg)*imageTokens, 0)
	est := int64(float64(textTok)*float64(aSize)/float64(bSize)) + int64(aImg)*imageTokens
	return max(est, 1)
}

func textSize(items []map[string]any) (chars int, images int) {
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			if t, _ := x["type"].(string); t == "image_url" || t == "input_image" || t == "image" {
				images++
				return map[string]any{"type": t}
			}
			cp := make(map[string]any, len(x))
			for k, val := range x {
				cp[k] = walk(val)
			}
			return cp
		case []any:
			cp := make([]any, len(x))
			for i, val := range x {
				cp[i] = walk(val)
			}
			return cp
		}
		return v
	}
	raw, _ := json.Marshal(walk(items))
	return len(raw), images
}

// statusLine formats FreeHand's per-turn runtime meter appended to the model's
// context so it can manage context size and efficiency autonomously.
func (s *session) statusLine(window int64) string {
	ctxTok := s.contextTokens()
	ctxStr := formatTokenCount(ctxTok)
	if window > 0 {
		pct := int(float64(ctxTok) * 100 / float64(window))
		ctxStr = fmt.Sprintf("%s / %s (%d%%)", formatTokenCount(ctxTok), formatTokenCount(window), pct)
	}
	inStr := formatTokenCount(s.meta.InputTokens)
	switch {
	case s.meta.CachedTokens > 0 && s.meta.CacheWriteTokens > 0:
		inStr += fmt.Sprintf(" (cached %s, write %s)", formatTokenCount(s.meta.CachedTokens), formatTokenCount(s.meta.CacheWriteTokens))
	case s.meta.CachedTokens > 0:
		inStr += fmt.Sprintf(" (cached %s)", formatTokenCount(s.meta.CachedTokens))
	case s.meta.CacheWriteTokens > 0:
		inStr += fmt.Sprintf(" (write %s)", formatTokenCount(s.meta.CacheWriteTokens))
	}
	elapsed := max(time.Now().Unix()-s.meta.StartTime, 0)
	if s.meta.HasCost {
		return fmt.Sprintf("[harness] turn %d | context %s | tokens in %s out %s | %s | %ds",
			s.meta.Turn, ctxStr, inStr, formatTokenCount(s.meta.OutputTokens), formatCostUSD(s.meta.CostUSD), elapsed)
	}
	return fmt.Sprintf("[harness] turn %d | context %s | tokens in %s out %s | %ds",
		s.meta.Turn, ctxStr, inStr, formatTokenCount(s.meta.OutputTokens), elapsed)
}

func formatCostUSD(cost float64) string {
	if cost < 0 {
		cost = 0
	}
	if cost > 0 && cost < 0.01 {
		return fmt.Sprintf("$%.4f", cost)
	}
	return fmt.Sprintf("$%.2f", cost)
}

const maxTrackedRequestEnds = 8

// recordRequestEnd records the inclusive end index (sentLen-1) of a successful
// model request in s.meta.RequestEnds, deduplicating consecutive entries and
// keeping the most recent window for rolling Anthropic prompt cache breakpoints.
func (s *session) recordRequestEnd(sentLen int) {
	if sentLen <= 0 {
		return
	}
	endIdx := sentLen - 1
	ends := s.meta.RequestEnds
	// Drop any previously recorded ends at or beyond endIdx (e.g. after rollback).
	for len(ends) > 0 && ends[len(ends)-1] >= endIdx {
		ends = ends[:len(ends)-1]
	}
	ends = append(ends, endIdx)
	if len(ends) > maxTrackedRequestEnds {
		ends = append([]int(nil), ends[len(ends)-maxTrackedRequestEnds:]...)
	}
	s.meta.RequestEnds = ends
}

// pruneRequestEnds keeps only recorded request end indices strictly before
// validPrefixLen (i.e. indices whose transcript prefix is unchanged).
func (s *session) pruneRequestEnds(validPrefixLen int) {
	if len(s.meta.RequestEnds) == 0 {
		return
	}
	if validPrefixLen <= 0 {
		s.meta.RequestEnds = nil
		return
	}
	kept := s.meta.RequestEnds[:0]
	for _, idx := range s.meta.RequestEnds {
		if idx >= 0 && idx < validPrefixLen {
			kept = append(kept, idx)
		}
	}
	if len(kept) == 0 {
		s.meta.RequestEnds = nil
	} else {
		s.meta.RequestEnds = kept
	}
}

// commonItemPrefix returns the number of leading items identical between a and b.
func commonItemPrefix(a, b []map[string]any) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ab, errA := json.Marshal(a[i])
		bb, errB := json.Marshal(b[i])
		if errA != nil || errB != nil || !bytes.Equal(ab, bb) {
			return i
		}
	}
	return n
}

func formatTokenCount(n int64) string {
	switch {
	case n >= 999_500:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// journalEntry is one settled agent.Event persisted in journal.jsonl so Agio
// can replay the full conversation history even if the model trimmed
// transcript.json.
type journalEntry struct {
	Type    agent.EventType `json:"type"`
	Segment string          `json:"segment,omitempty"`
	Text    string          `json:"text,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Preview string          `json:"preview,omitempty"`
	Failed  bool            `json:"failed,omitempty"`
	Aborted bool            `json:"aborted,omitempty"`
	Tokens  int64           `json:"tokens,omitempty"`
	Window  int64           `json:"window,omitempty"`
	// Input, Output and Generating are a model call's tokens and the time it took to write, from its first output; Cached is the part of Input read from a prompt cache.
	Input      int64         `json:"input,omitempty"`
	Cached     int64         `json:"cached,omitempty"`
	Output     int64         `json:"output,omitempty"`
	Generating time.Duration `json:"generating,omitempty"`
	Cost       float64       `json:"cost,omitempty"`
	Unpriced   bool          `json:"unpriced,omitempty"`
	Model      string        `json:"model,omitempty"`
	Provider   string        `json:"provider,omitempty"`
	Time       time.Time     `json:"time,omitzero"`
}

func (s *session) recordJournal(ev agent.Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	entry := journalEntry{
		Type: ev.Type, Segment: ev.Segment, Text: ev.Text, Tool: ev.Tool,
		Preview: ev.Preview, Failed: ev.Failed, Aborted: ev.Aborted,
		Tokens: ev.Tokens, Window: ev.Window, Input: ev.Input, Cached: ev.Cached, Output: ev.Output, Generating: ev.Generating, Cost: ev.Cost, Unpriced: ev.Unpriced, Time: ev.Time,
	}
	if ev.Type == agent.Usage {
		entry.Model = s.meta.Model
		entry.Provider = s.meta.Provider
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.journalPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(append(raw, '\n'))
	_ = f.Close()
}

func readJournal(path string) ([]agent.Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []agent.Event
	br := bufio.NewReaderSize(f, 64*1024)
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
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var e journalEntry
			if json.Unmarshal(line, &e) == nil {
				text := e.Text
				if e.Type == agent.ToolEnd || e.Type == agent.ToolOutput {
					text = transcript.BoundOutput(text)
				}
				events = append(events, agent.Event{
					Type: e.Type, Segment: e.Segment, Text: text, Tool: e.Tool,
					Preview: e.Preview, Failed: e.Failed, Aborted: e.Aborted,
					Tokens: e.Tokens, Window: e.Window, Input: e.Input, Cached: e.Cached, Output: e.Output, Generating: e.Generating, Cost: e.Cost, Unpriced: e.Unpriced, Time: e.Time,
				})
			}
		}
		if overflow.Cap() > 256<<10 {
			overflow = bytes.Buffer{}
		}
		if err != nil {
			break
		}
	}
	return events, nil
}
