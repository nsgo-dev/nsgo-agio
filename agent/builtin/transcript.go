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

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/transcript"
)

const noToolResultNote = "[harness] this tool call has no result: the turn stopped before it returned"

type sessionMeta struct {
	Turn                  int    `json:"turn"`
	ToolCalls             int    `json:"tool_calls"`
	TranscriptEdits       int    `json:"transcript_edits"`
	Compactions           int    `json:"compactions"`
	InputTokens           int64  `json:"input_tokens"`
	CachedTokens          int64  `json:"cached_tokens"`
	OutputTokens          int64  `json:"output_tokens"`
	LastContextTokens     int64  `json:"last_context_tokens"`
	StartTime             int64  `json:"start_time"`
	TranscriptSHA         string `json:"transcript_sha,omitempty"`
	TranscriptEditPending bool   `json:"transcript_edit_pending,omitempty"`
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

func (s *session) loadState() {
	if raw, err := os.ReadFile(s.metaPath()); err == nil {
		_ = json.Unmarshal(raw, &s.meta)
	}
	if s.meta.StartTime == 0 {
		s.meta.StartTime = time.Now().Unix()
	}
	s.editedPending = s.meta.TranscriptEditPending

	raw, err := os.ReadFile(s.transcriptPath())
	if err == nil {
		if items, perr := parseTranscriptBytes(raw); perr == nil {
			s.items = items
			s.transcriptSHA = shaHex(raw)
			s.savedLen = len(s.items)
			return
		}
	}
	if raw, err := os.ReadFile(s.lastGoodPath()); err == nil {
		if items, perr := parseTranscriptBytes(raw); perr == nil {
			s.items = items
			s.savedLen = len(s.items)
		}
	}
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
	s.items = append(items, tail...)
	s.transcriptSHA = h
	s.editedPending = true
	s.meta.TranscriptEdits++

	kept := ""
	if len(tail) > 0 {
		kept = fmt.Sprintf("; the %d items of the current turn were appended after them", len(tail))
	}
	s.notes = append(s.notes, fmt.Sprintf("[harness] loaded your edited transcript.json (%d -> %d items%s).", before, len(items), kept))

	if est := estimateEditedTokens(s.contextTokens(), old, items); est > 0 {
		s.contextEst = est
	}
	return true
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
	s.items = append(s.items, map[string]any{
		"role":    "user",
		"content": strings.Join(s.notes, "\n"),
	})
	s.notes = nil
}

// pairOpenCalls inserts synthetic error tool results for any assistant
// tool_calls lacking a matching role="tool" message (for example after an
// abort or crash).
func (s *session) pairOpenCalls() int {
	answered := map[string]bool{}
	for _, it := range s.items {
		if it["role"] == "tool" {
			if id, ok := it["tool_call_id"].(string); ok {
				answered[id] = true
			}
		}
	}
	added := 0
	var repaired []map[string]any
	for _, it := range s.items {
		repaired = append(repaired, it)
		if it["role"] != "assistant" {
			continue
		}
		tcs, _ := it["tool_calls"].([]any)
		for _, tcAny := range tcs {
			tc, _ := tcAny.(map[string]any)
			id, _ := tc["id"].(string)
			if id == "" || answered[id] {
				continue
			}
			repaired = append(repaired, map[string]any{
				"role":         "tool",
				"tool_call_id": id,
				"content":      noToolResultNote,
			})
			answered[id] = true
			added++
		}
	}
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
	if s.meta.CachedTokens > 0 {
		inStr += fmt.Sprintf(" (cached %s)", formatTokenCount(s.meta.CachedTokens))
	}
	elapsed := max(time.Now().Unix()-s.meta.StartTime, 0)
	return fmt.Sprintf("[harness] turn %d | context %s | tokens in %s out %s | elapsed %ds",
		s.meta.Turn, ctxStr, inStr, formatTokenCount(s.meta.OutputTokens), elapsed)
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
	// Input, Output and Generating are a model call's tokens and the time it took to write, from its first output.
	Input      int64         `json:"input,omitempty"`
	Output     int64         `json:"output,omitempty"`
	Generating time.Duration `json:"generating,omitempty"`
	Time       time.Time     `json:"time,omitzero"`
}

func (s *session) recordJournal(ev agent.Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	raw, err := json.Marshal(journalEntry{
		Type: ev.Type, Segment: ev.Segment, Text: ev.Text, Tool: ev.Tool,
		Preview: ev.Preview, Failed: ev.Failed, Aborted: ev.Aborted,
		Tokens: ev.Tokens, Window: ev.Window, Input: ev.Input, Output: ev.Output, Generating: ev.Generating, Time: ev.Time,
	})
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
	for {
		line, err := br.ReadBytes('\n')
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
					Tokens: e.Tokens, Window: e.Window, Input: e.Input, Output: e.Output, Generating: e.Generating, Time: e.Time,
				})
			}
		}
		if err != nil {
			break
		}
	}
	return events, nil
}
