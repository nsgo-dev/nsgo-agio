package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oneo-me/nsgo-agio/agent"
)

type session struct {
	driver    *Driver
	cursor    string
	dir       string
	root      string
	env       []string
	system    string
	mcp       *mcpHub
	emit      *agent.Emitter
	onExit    func(error)
	httpCli   *http.Client
	bashLimit time.Duration
	maxOut    int
	// firstOutput is when the model call in progress first wrote, on the run's goroutine.
	firstOutput time.Time

	// Conversation state owned by the active run goroutine.
	chat          chatClient
	items         []map[string]any
	notes         []string
	meta          sessionMeta
	transcriptSHA string
	savedLen      int
	editedPending bool
	contextEst    int64
	seq           int

	mu        sync.Mutex
	settings  agent.Settings
	runCancel context.CancelFunc
	runDone   chan struct{}
	steered   []agent.Prompt
	finishing bool
	closed    bool
	exitOnce  sync.Once
}

var _ agent.Steerer = (*session)(nil)

func (s *session) currentSettings() agent.Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// Configure implements agent.Session.
func (s *session) Configure(_ context.Context, st agent.Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if st.Model != "" {
		if _, ok := s.driver.lookupModel(st.Model); !ok {
			return fmt.Errorf("built-in model %q is not configured", st.Model)
		}
		s.settings.Model = st.Model
	}
	s.settings.Effort = st.Effort
	s.settings.Tier = st.Tier
	return nil
}

// Prompt implements agent.Session.
func (s *session) Prompt(_ context.Context, p agent.Prompt) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return agent.ErrClosed
	}
	if s.runDone != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.runCancel = cancel
	s.runDone = done
	s.steered = nil
	s.finishing = false
	s.mu.Unlock()

	go s.run(runCtx, p, done)
	return nil
}

// Steer implements agent.Steerer. It buffers p so the active run injects it
// right after the current tool batch finishes and before the next model call,
// or continues the loop if the model was about to finish.
func (s *session) Steer(_ context.Context, p agent.Prompt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if s.runDone == nil || s.finishing {
		return agent.ErrSteerUnsupported
	}
	s.steered = append(s.steered, p)
	return nil
}

// takeSteered drains buffered steered prompts. When finishIfEmpty is set and
// no steered prompts are pending, it marks the run as finishing so concurrent
// Steer calls fall back cleanly instead of racing with Settled.
func (s *session) takeSteered(finishIfEmpty bool) []agent.Prompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.steered) == 0 {
		if finishIfEmpty {
			s.finishing = true
		}
		return nil
	}
	out := s.steered
	s.steered = nil
	return out
}

// Abort implements agent.Session. It stops the current run and returns only
// after its Settled event has been reported.
func (s *session) Abort(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.runCancel
	done := s.runDone
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close implements agent.Session.
func (s *session) Close(grace time.Duration) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.runCancel
	done := s.runDone
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		timer := time.NewTimer(grace)
		select {
		case <-done:
		case <-timer.C:
		}
		timer.Stop()
	}
	s.mcp.Close()
	s.exitOnce.Do(func() {
		if s.onExit != nil {
			s.onExit(nil)
		}
	})
}

func (s *session) nextSeg(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s-%d", prefix, s.seq)
}

func (s *session) run(ctx context.Context, p agent.Prompt, done chan struct{}) {
	aborted := false
	defer func() {
		// Ensure transcript stays consistent and saved before settling.
		if s.pairOpenCalls() > 0 {
			s.flushNotes()
		}
		_ = s.saveTranscript(!aborted)
		s.saveMeta()

		if aborted {
			ev := agent.Event{Type: agent.Cancelled, Time: time.Now()}
			s.recordJournal(ev)
			s.emit.Emit(ev)
		}
		settled := agent.Event{Type: agent.Settled, Aborted: aborted, Time: time.Now()}
		s.emit.Emit(settled)

		s.mu.Lock()
		if s.runDone == done {
			s.runCancel = nil
			s.runDone = nil
			s.steered = nil
			s.finishing = false
		}
		s.mu.Unlock()
		close(done)
	}()

	s.chat.httpClient = s.httpCli
	s.emit.Emit(agent.Event{Type: agent.Started, Time: time.Now()})

	// Record user message in UI journal and in editable transcript.json.
	userMsg := p.Message()
	s.recordJournal(agent.Event{Type: agent.UserMessage, Text: p.Text, Time: time.Now()})

	s.loadTranscriptIfEdited()
	s.pairOpenCalls()
	s.items = append(s.items, buildUserItem(userMsg, p.Images))
	s.flushNotes()
	_ = s.saveTranscript(true)
	s.saveMeta()

	tools := append([]toolDef{bashToolSpec(s.dir, s.bashLimit)}, s.mcp.toolDefs()...)
	emptyReplies := 0
	turnSteps := 0

	for {
		if ctx.Err() != nil {
			aborted = true
			return
		}
		if s.driver.MaxTurns > 0 && turnSteps >= s.driver.MaxTurns {
			s.emitError(fmt.Sprintf("reached maximum turns (%d)", s.driver.MaxTurns))
			return
		}
		turnSteps++
		s.meta.Turn++

		st := s.currentSettings()
		mc, ok := s.driver.lookupModel(st.Model)
		if !ok {
			s.emitError(fmt.Sprintf("built-in model %q is no longer configured", st.Model))
			return
		}

		s.loadTranscriptIfEdited()
		s.flushNotes()

		// Proactive context compaction when nearing the configured context window.
		if s.shouldCompact(mc.ContextWindow) {
			if s.compact(ctx, mc, st.Effort, false) {
				s.emitUsage(s.contextTokens(), mc.ContextWindow)
			}
			if ctx.Err() != nil {
				aborted = true
				return
			}
		}

		s.firstOutput = time.Time{}
		resp, ok := s.callModel(ctx, mc, st.Effort, tools)
		// The model's writing time, from its first output; waiting for it to start is not part of it.
		var generating time.Duration
		if !s.firstOutput.IsZero() {
			generating = time.Since(s.firstOutput)
		}
		if ctx.Err() != nil {
			aborted = true
			return
		}
		if !ok {
			return
		}

		if resp.Refusal != "" {
			s.emitError("the model declined this turn (" + resp.Refusal + "); nothing from that response was kept or run")
			return
		}

		// Model accepted our transcript: clear edit-pending and snapshot last_good.
		s.editedPending = false
		s.contextEst = 0

		// Account usage and update Agio's context meter.
		if resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 {
			s.meta.InputTokens += resp.Usage.PromptTokens
			s.meta.CachedTokens += resp.Usage.CachedTokens
			s.meta.OutputTokens += resp.Usage.CompletionTokens
			if resp.Usage.PromptTokens > 0 {
				s.meta.LastContextTokens = resp.Usage.PromptTokens
			}
			ev := agent.Event{Type: agent.Usage, Tokens: s.meta.LastContextTokens, Window: mc.ContextWindow,
				Input: resp.Usage.PromptTokens, Output: resp.Usage.CompletionTokens, Generating: generating, Time: time.Now()}
			s.recordJournal(ev)
			s.emit.Emit(ev)
		}

		// Handle occasional empty replies (no text and no tool calls).
		if strings.TrimSpace(resp.Text) == "" && len(resp.ToolCalls) == 0 {
			emptyReplies++
			if emptyReplies >= 3 {
				s.emitError("the model returned no assistant text or tool calls in 3 consecutive responses")
				return
			}
			if err := sleepContext(ctx, 200*time.Millisecond); err != nil {
				aborted = true
				return
			}
			continue
		}
		emptyReplies = 0

		s.items = append(s.items, resp.Message)
		if resp.FinishReason == "length" {
			s.notes = append(s.notes, "[harness] the model response was cut off (output token limit)")
		}

		// Execute tool calls sequentially.
		for k, tc := range resp.ToolCalls {
			if ctx.Err() != nil {
				aborted = true
				return
			}
			s.meta.ToolCalls++
			result, cancelled := s.executeTool(ctx, tc, k+1)
			if cancelled || ctx.Err() != nil {
				aborted = true
				return
			}
			s.items = append(s.items, map[string]any{
				"role":         "tool",
				"tool_call_id": tc.ID,
				"content":      result,
			})
		}

		// Mid-turn edit check: adopt changes the model made to transcript.json
		// through bash during this turn, preserving the current turn's items.
		s.loadTranscriptIfEdited()
		s.flushNotes()
		s.items = append(s.items, map[string]any{
			"role":    "user",
			"content": s.statusLine(mc.ContextWindow),
		})
		willEnd := len(resp.ToolCalls) == 0 && resp.FinishReason != "length"
		steered := s.takeSteered(willEnd)
		for _, sp := range steered {
			ev := agent.Event{Type: agent.UserMessage, Text: sp.Text, Time: time.Now()}
			s.recordJournal(ev)
			s.emit.Emit(ev)
			s.items = append(s.items, buildUserItem(sp.Message(), sp.Images))
		}
		_ = s.saveTranscript(true)
		s.saveMeta()

		if willEnd && len(steered) == 0 {
			return
		}
	}
}

// wrote notes when the model call in progress first wrote.
func (s *session) wrote() {
	if s.firstOutput.IsZero() {
		s.firstOutput = time.Now()
	}
}

func (s *session) callModel(ctx context.Context, mc ModelConfig, effort string, tools []toolDef) (*chatResponse, bool) {
	compactedOverflow := false
	rolledBack := false

	for {
		thinkSeg := ""
		textSeg := ""
		var thinkBuf, textBuf strings.Builder

		resp, err := s.chat.complete(ctx, chatRequest{
			Model:  mc,
			System: s.system,
			Items:  s.items,
			Tools:  tools,
			Effort: effort,
			OnThink: func(delta string) {
				s.wrote()
				if thinkSeg == "" {
					thinkSeg = s.nextSeg("think")
				}
				thinkBuf.WriteString(delta)
				s.emit.Emit(agent.Event{Type: agent.ThinkingDelta, Segment: thinkSeg, Text: delta})
			},
			OnText: func(delta string) {
				s.wrote()
				if textSeg == "" {
					textSeg = s.nextSeg("text")
				}
				textBuf.WriteString(delta)
				s.emit.Emit(agent.Event{Type: agent.TextDelta, Segment: textSeg, Text: delta})
			},
		})
		if err == nil {
			if thinkSeg != "" {
				ev := agent.Event{Type: agent.ThinkingDone, Segment: thinkSeg, Text: thinkBuf.String(), Time: time.Now()}
				s.recordJournal(ev)
				s.emit.Emit(ev)
			}
			if textSeg != "" && resp.Refusal == "" {
				ev := agent.Event{Type: agent.TextDone, Segment: textSeg, Text: textBuf.String(), Time: time.Now()}
				s.recordJournal(ev)
				s.emit.Emit(ev)
			}
			return resp, true
		}
		if ctx.Err() != nil {
			return nil, false
		}

		var ae *apiError
		if errors.As(err, &ae) {
			// If the model manually edited transcript.json and the API rejected
			// it, roll back to transcript.last_good.json, inform the model, and
			// retry once.
			if s.editedPending && !rolledBack && ae.rejectsTranscriptEdit() {
				if s.rollbackTranscript(ae.Error()) {
					rolledBack = true
					continue
				}
			}
			// Automatic context overflow recovery via rolling compaction.
			if !compactedOverflow && ae.isOverflow() {
				if s.compact(ctx, mc, effort, true) {
					compactedOverflow = true
					s.emitUsage(s.contextTokens(), mc.ContextWindow)
					continue
				}
			}
		}

		s.emitError(err.Error())
		return nil, false
	}
}

func (s *session) executeTool(ctx context.Context, tc chatToolCall, callIdx int) (string, bool) {
	segID := tc.ID
	if segID == "" {
		segID = s.nextSeg("tool")
	}

	var args map[string]any
	parseErr := json.Unmarshal([]byte(tc.Arguments), &args)

	if tc.Name == "bash" {
		if parseErr != nil || args == nil {
			msg := fmt.Sprintf("bash: arguments must be a valid JSON object (%v); nothing was run", parseErr)
			s.emitToolOnce(segID, "bash", "", msg, true)
			return msg, false
		}
		command, ok := args["command"].(string)
		if !ok || strings.TrimSpace(command) == "" {
			msg := "bash: missing required string argument 'command'; nothing was run"
			s.emitToolOnce(segID, "bash", "", msg, true)
			return msg, false
		}
		timeout := s.bashLimit
		if rawT, hasT := args["timeout_s"]; hasT && rawT != nil {
			secs, ok := parseTimeoutSeconds(rawT)
			if !ok || secs < 1 || secs > 86400 {
				msg := fmt.Sprintf("bash: timeout_s must be an integer between 1 and 86400 seconds, got %v; nothing was run", rawT)
				s.emitToolOnce(segID, "bash", agent.FirstLine(command), msg, true)
				return msg, false
			}
			timeout = time.Duration(secs) * time.Second
		}
		preview, _ := args["description"].(string)
		if strings.TrimSpace(preview) == "" {
			preview = agent.FirstLine(command)
		} else {
			preview = agent.FirstLine(preview)
		}

		startEv := agent.Event{Type: agent.ToolStart, Segment: segID, Tool: "bash", Preview: preview, Time: time.Now()}
		s.recordJournal(startEv)
		s.emit.Emit(startEv)

		outPath := filepath.Join(s.root, "log", "outputs", fmt.Sprintf("t%03d_c%d.txt", s.meta.Turn, callIdx))
		output, failed, cancelled := runBash(ctx, command, s.dir, s.env, timeout, outPath, s.maxOut, func(partial string) {
			s.emit.Emit(agent.Event{Type: agent.ToolOutput, Segment: segID, Tool: "bash", Text: partial})
		})
		if cancelled {
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: output, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return output, true
		}
		endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: output, Failed: failed, Time: time.Now()}
		s.recordJournal(endEv)
		s.emit.Emit(endEv)
		return output, false
	}

	// MCP tool call.
	if mt, ok := s.mcp.lookup(tc.Name); ok {
		displayTool := mt.serverName + "/" + mt.toolName
		preview := agent.Preview(json.RawMessage(tc.Arguments))
		startEv := agent.Event{Type: agent.ToolStart, Segment: segID, Tool: displayTool, Preview: preview, Time: time.Now()}
		s.recordJournal(startEv)
		s.emit.Emit(startEv)

		if parseErr != nil {
			msg := fmt.Sprintf("%s: arguments are not valid JSON (%v)", tc.Name, parseErr)
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: msg, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return msg, false
		}
		text, isErr, err := mt.client.call(ctx, mt.toolName, json.RawMessage(tc.Arguments))
		if ctx.Err() != nil {
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: "[cancelled]", Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return "[cancelled]", true
		}
		if err != nil {
			msg := fmt.Sprintf("%s: %v", tc.Name, err)
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: msg, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return msg, false
		}
		if s.maxOut > 0 {
			text = truncateMiddle(text, s.maxOut, "")
		}
		endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: text, Failed: isErr, Time: time.Now()}
		s.recordJournal(endEv)
		s.emit.Emit(endEv)
		return text, false
	}

	msg := fmt.Sprintf("unknown tool %q", tc.Name)
	s.emitToolOnce(segID, tc.Name, "", msg, true)
	return msg, false
}

func (s *session) emitToolOnce(segID, tool, preview, text string, failed bool) {
	now := time.Now()
	startEv := agent.Event{Type: agent.ToolStart, Segment: segID, Tool: tool, Preview: preview, Time: now}
	endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: tool, Text: text, Failed: failed, Time: now}
	s.recordJournal(startEv)
	s.recordJournal(endEv)
	s.emit.Emit(startEv)
	s.emit.Emit(endEv)
}

func (s *session) emitUsage(tokens, window int64) {
	ev := agent.Event{Type: agent.Usage, Tokens: tokens, Window: window, Time: time.Now()}
	s.recordJournal(ev)
	s.emit.Emit(ev)
}

func (s *session) emitError(msg string) {
	ev := agent.Event{Type: agent.Error, Text: msg, Time: time.Now()}
	s.recordJournal(ev)
	s.emit.Emit(ev)
}

func buildUserItem(text string, images []agent.Image) map[string]any {
	if len(images) == 0 {
		return map[string]any{"role": "user", "content": text}
	}
	parts := make([]any, 0, len(images)+1)
	if text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	for _, img := range images {
		mime := img.MimeType
		if mime == "" {
			mime = "image/png"
		}
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:" + mime + ";base64," + img.Data},
		})
	}
	return map[string]any{"role": "user", "content": parts}
}

func parseTimeoutSeconds(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}
