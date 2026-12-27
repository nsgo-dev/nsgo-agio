package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

type session struct {
	driver      *Driver
	cursor      string
	dir         string
	root        string
	env         []string
	bashEnv     []string
	extraSystem string
	skills      []string
	mcp         *mcpHub
	mcpLazy     bool
	hooks       *HooksConfig
	callTrace   *callTracer
	emit        *agent.Emitter
	onExit      func(error)
	httpCli     *http.Client
	bashLimit   time.Duration
	maxOut      int
	// firstOutput is when the model call in progress first wrote, on the run's goroutine.
	firstOutput time.Time
	progress    *progressTracker

	// Conversation state owned by the active run goroutine (and by mu when idle).
	providers        *providerSet
	items            []map[string]any
	notes            []string
	meta             sessionMeta
	transcriptSHA    string
	savedLen         int
	editedPending    bool
	contextEst       int64
	seq              int
	lastWireBody     []byte
	lastCacheTokens  int64
	lastPromptTokens int64
	lastWireModel    ModelConfig
	// untoldCost and unpriced are what model calls cost since the last Usage event, and whether the price of one is not known.
	untoldCost float64
	unpriced   bool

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
	var targetMC ModelConfig
	var hasMC bool
	if st.Model != "" {
		mc, ok := s.driver.lookupModel(st.Model)
		if !ok {
			return fmt.Errorf("built-in model %q is not configured", st.Model)
		}
		targetMC = mc
		hasMC = true
		s.settings.Model = st.Model
	}
	s.settings.Effort = st.Effort
	s.settings.Tier = st.Tier
	// When idle, convert transcript.json immediately so disk state matches the
	// newly selected model's protocol; during an active run, the run goroutine
	// converts at the next turn boundary.
	if hasMC && s.runDone == nil {
		if err := s.switchProtocol(targetMC.resolvedAPI()); err != nil {
			return err
		}
	}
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

// Steer implements agent.Steerer. When an OpenAI Responses WebSocket stream is
// active, p is pure text (no images), and no earlier steered prompts are queued
// ahead of it, Steer attempts live mid-stream response.steer injection first;
// otherwise (or on failure/rejection) it buffers p for the next loop boundary.
func (s *session) Steer(_ context.Context, p agent.Prompt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if s.runDone == nil || s.finishing {
		return agent.ErrSteerUnsupported
	}
	if len(p.Images) == 0 && len(s.steered) == 0 && s.providers != nil && s.providers.responses != nil {
		if err := s.providers.responses.SendSteer(p); err == nil {
			return nil
		}
	}
	s.steered = append(s.steered, p)
	return nil
}

func (s *session) requeueSteer(p agent.Prompt) {
	s.mu.Lock()
	if !s.closed {
		s.steered = append(s.steered, p)
	}
	s.mu.Unlock()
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
		if s.untoldCost > 0 || s.unpriced {
			// No model call came after the last summary or cache ping to tell its cost.
			s.emitUsage(s.contextTokens(), s.lastWireModel.ContextWindow)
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

	if s.providers == nil {
		s.providers = newProviderSet(s.httpCli, s.driver.streamIdleTimeout())
	} else {
		s.providers.configure(s.httpCli, s.driver.streamIdleTimeout())
	}
	s.emit.Emit(agent.Event{Type: agent.Started, Time: time.Now()})

	// Record user message in UI journal and in editable transcript.json.
	userMsg := p.Message()
	s.recordJournal(agent.Event{Type: agent.UserMessage, Text: p.Text, Time: time.Now()})

	st0 := s.currentSettings()
	if mc0, ok := s.driver.lookupModel(st0.Model); ok {
		if err := s.switchProtocol(mc0.resolvedAPI()); err != nil {
			s.emitError(fmt.Sprintf("failed to convert transcript to %s: %v", mc0.resolvedAPI(), err))
			return
		}
	}

	s.loadTranscriptIfEdited()
	s.pairOpenCalls()
	s.items = append(s.items, s.activeProvider().BuildUserItem(userMsg, p.Images))
	s.freezeImages()
	s.flushNotes()
	_ = s.saveTranscript(true)
	s.saveMeta()

	tools := []toolDef{bashToolSpec(s.dir, s.bashLimit)}
	if s.mcpLazy {
		if s.mcp.hasServers() {
			tools = append(tools, mcpMetaToolSpec())
		}
	} else {
		tools = append(tools, s.mcp.toolDefs()...)
	}
	s.progress = newProgressTracker(s.driver.ProgressUpdates, s.driver.progressSilentTurns, s.driver.progressSilentDur, time.Now())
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
		if s.driver.MaxCostUSD > 0 && s.meta.HasCost && s.meta.CostUSD >= s.driver.MaxCostUSD {
			s.emitError(fmt.Sprintf("reached maximum session cost (%s / %s)", formatCostUSD(s.meta.CostUSD), formatCostUSD(s.driver.MaxCostUSD)))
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
		if err := s.switchProtocol(mc.resolvedAPI()); err != nil {
			s.emitError(fmt.Sprintf("failed to convert transcript to %s: %v", mc.resolvedAPI(), err))
			return
		}
		prov := s.activeProvider()

		s.loadTranscriptIfEdited()
		if s.freezeImages() {
			s.flushNotes()
			_ = s.saveTranscript(false)
		} else {
			s.flushNotes()
		}

		// Proactive context compaction when nearing the configured context window.
		if s.shouldCompact(mc.ContextWindow) {
			if s.compact(ctx, prov, mc, st.Effort, st.Tier, false) {
				s.emitUsage(s.contextTokens(), mc.ContextWindow)
			}
			if ctx.Err() != nil {
				aborted = true
				return
			}
			if s.driver.MaxCostUSD > 0 && s.meta.HasCost && s.meta.CostUSD >= s.driver.MaxCostUSD {
				s.emitError(fmt.Sprintf("reached maximum session cost (%s / %s)", formatCostUSD(s.meta.CostUSD), formatCostUSD(s.driver.MaxCostUSD)))
				return
			}
		}

		s.firstOutput = time.Time{}
		resp, ok := s.callModel(ctx, prov, mc, st.Effort, st.Tier, tools)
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

		s.chargeCall(mc, resp.Usage)
		if resp.Refusal != "" {
			s.emitError("the model declined this turn (" + resp.Refusal + "); nothing from that response was kept or run")
			return
		}

		// Model accepted our transcript: clear edit-pending, record out-of-session
		// call trace and request end for rolling Anthropic cache breakpoints, and
		// snapshot keepalive state.
		s.editedPending = false
		s.contextEst = 0
		initialLen := len(s.items)
		reqCost, _ := CalculateCost(mc, resp.Usage)
		s.callTrace.record(s.meta.Turn, s.currentAPI(), mc.Model, s.items, resp.WireBody, resp.Usage, reqCost)
		s.recordRequestEnd(initialLen)
		if s.currentAPI() == APIAnthropic && len(resp.WireBody) > 0 {
			if cached := resp.Usage.CachedTokens + resp.Usage.CacheWriteTokens; cached > 0 {
				s.lastWireBody = resp.WireBody
				s.lastCacheTokens = cached
				s.lastPromptTokens = resp.Usage.PromptTokens
				s.lastWireModel = mc
			} else {
				s.clearKeepaliveSnapshot()
			}
		} else {
			s.clearKeepaliveSnapshot()
		}

		// Account usage, cost, and update Agio's context meter.
		if resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.HasCost {
			s.meta.InputTokens += resp.Usage.PromptTokens
			s.meta.CachedTokens += resp.Usage.CachedTokens
			s.meta.CacheWriteTokens += resp.Usage.CacheWriteTokens
			s.meta.OutputTokens += resp.Usage.CompletionTokens
			if resp.Usage.PromptTokens > 0 {
				s.meta.LastContextTokens = resp.Usage.PromptTokens
			}
			if resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 {
				s.emitUsageEvent(agent.Event{Tokens: s.meta.LastContextTokens, Window: mc.ContextWindow,
					Input: resp.Usage.PromptTokens, Cached: resp.Usage.CachedTokens, Output: resp.Usage.CompletionTokens, Generating: generating})
			}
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

		if len(resp.Items) > 0 {
			s.items = append(s.items, resp.Items...)
			for _, off := range resp.SteerEnds {
				s.recordRequestEnd(initialLen + off)
			}
		} else if resp.Message != nil {
			s.items = append(s.items, resp.Message)
		}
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
			s.items = prov.AppendToolResult(s.items, tc.ID, result)
		}

		if note := s.progress.observe(resp.Text, len(resp.ToolCalls), time.Now()); note != "" {
			s.notes = append(s.notes, note)
		}

		if s.hooks != nil && len(s.hooks.PostTurn) > 0 {
			warnings := runAdvisoryHooks(ctx, s.hooks, s.hooks.PostTurn, s.dir, s.env, hookPayload{
				Event:   "post_turn",
				Session: s.cursor,
				WorkDir: s.dir,
				Turn:    s.meta.Turn,
			})
			s.notes = append(s.notes, warnings...)
		}

		// Mid-turn edit check: adopt changes the model made to transcript.json
		// through bash during this turn, preserving the current turn's items.
		s.loadTranscriptIfEdited()
		s.freezeImages()
		s.flushNotes()
		s.items = append(s.items, prov.BuildHarnessItem(s.statusLine(mc.ContextWindow)))
		willEnd := len(resp.ToolCalls) == 0 && resp.FinishReason != "length"
		steered := s.takeSteered(willEnd)
		for _, sp := range steered {
			ev := agent.Event{Type: agent.UserMessage, Text: sp.Text, Time: time.Now()}
			s.recordJournal(ev)
			s.emit.Emit(ev)
			s.progress.resetUserTurn(time.Now())
			s.items = append(s.items, prov.BuildUserItem(sp.Message(), sp.Images))
		}
		if len(steered) > 0 {
			s.freezeImages()
			s.flushNotes()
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

func (s *session) systemPrompt(prov apiProvider) string {
	identity, progress := "", false
	if s.driver != nil {
		identity, progress = s.driver.Identity, s.driver.ProgressUpdates
	}
	return buildSystemPrompt(identity, s.root, s.dir, s.extraSystem, s.skills, s.mcp, prov, s.mcpLazy, progress)
}

func (s *session) clearKeepaliveSnapshot() {
	s.lastWireBody = nil
	s.lastCacheTokens = 0
	s.lastPromptTokens = 0
	s.lastWireModel = ModelConfig{}
}

func (s *session) accountAuxiliaryUsage(mc ModelConfig, u chatUsage) {
	if u.PromptTokens > 0 || u.CompletionTokens > 0 || u.CachedTokens > 0 || u.CacheWriteTokens > 0 {
		s.meta.InputTokens += u.PromptTokens
		s.meta.CachedTokens += u.CachedTokens
		s.meta.CacheWriteTokens += u.CacheWriteTokens
		s.meta.OutputTokens += u.CompletionTokens
	}
	s.chargeCall(mc, u)
}

// chargeCall counts what a model call cost. An endpoint that tells neither tokens nor a cost leaves the cost of a model that is not free unknown.
func (s *session) chargeCall(mc ModelConfig, u chatUsage) {
	cost, known := CalculateCost(mc, u)
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && !u.HasCost {
		price, _ := mc.pricing()
		known = known && price == ModelPricing{}
	}
	s.charge(cost, known)
}

// charge counts what a model call cost, or that nobody knows. The next Usage event tells it.
func (s *session) charge(cost float64, known bool) {
	if !known {
		s.unpriced = true
		return
	}
	s.meta.CostUSD += cost
	s.meta.HasCost = true
	s.untoldCost += cost
}

func (s *session) callModel(ctx context.Context, prov apiProvider, mc ModelConfig, effort, tier string, tools []toolDef) (*chatResponse, bool) {
	compactedOverflow := false
	rolledBack := false
	repairedToolPairs := false
	strippedImages := false
	strippedReasoning := false

	for {
		thinkSeg := ""
		textSeg := ""
		var thinkBuf, textBuf strings.Builder

		resp, err := prov.Complete(ctx, chatRequest{
			Model:       mc,
			System:      s.systemPrompt(prov),
			Items:       s.items,
			Tools:       tools,
			Effort:      effort,
			Tier:        tier,
			SessionID:   s.cursor,
			WorkDir:     s.dir,
			SessionDir:  s.root,
			RequestEnds: s.meta.RequestEnds,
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
			OnSteerAccepted: func(p agent.Prompt) {
				if thinkSeg != "" {
					ev := agent.Event{Type: agent.ThinkingDone, Segment: thinkSeg, Text: thinkBuf.String(), Time: time.Now()}
					s.recordJournal(ev)
					s.emit.Emit(ev)
					thinkSeg = ""
					thinkBuf.Reset()
				}
				if textSeg != "" {
					ev := agent.Event{Type: agent.TextDone, Segment: textSeg, Text: textBuf.String(), Time: time.Now()}
					s.recordJournal(ev)
					s.emit.Emit(ev)
					textSeg = ""
					textBuf.Reset()
				}
				ev := agent.Event{Type: agent.UserMessage, Text: p.Text, Time: time.Now()}
				s.recordJournal(ev)
				s.emit.Emit(ev)
				if s.progress != nil {
					s.progress.resetUserTurn(time.Now())
				}
			},
			OnSteerRejected: func(p agent.Prompt) {
				s.requeueSteer(p)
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
			// Stage 1: Automatic context overflow recovery via rolling compaction.
			if !compactedOverflow && ae.isOverflow() {
				compactedOverflow = true
				if s.compact(ctx, prov, mc, effort, tier, true) {
					s.emitUsage(s.contextTokens(), mc.ContextWindow)
					continue
				}
			}
			// Stage 2: Roll back a rejected manual edit to transcript.last_good.json.
			if s.editedPending && !rolledBack && ae.rejectsTranscriptEdit() {
				rolledBack = true
				if s.rollbackTranscript(ae.Error()) {
					continue
				}
			}
			// Stage 3: Repair unpaired tool calls or dangling tool results.
			if !repairedToolPairs && ae.isToolPairError() {
				repairedToolPairs = true
				if repaired, changed := prov.RepairToolPairs(s.items); changed > 0 {
					prefixLen := commonItemPrefix(s.items, repaired)
					s.items = repaired
					s.pruneRequestEnds(prefixLen)
					s.clearKeepaliveSnapshot()
					s.notes = append(s.notes, fmt.Sprintf("[harness] repaired %d unpaired tool call(s)/result(s) after the model API rejected the transcript.", changed))
					s.flushNotes()
					_ = s.saveTranscript(false)
					s.saveMeta()
					continue
				}
			}
			// Stage 4: Strip rejected image blocks with plain-text placeholders.
			if !strippedImages && ae.isImageError() {
				strippedImages = true
				if cleaned, count := prov.StripImages(s.items); count > 0 {
					prefixLen := commonItemPrefix(s.items, cleaned)
					s.items = cleaned
					s.pruneRequestEnds(prefixLen)
					s.clearKeepaliveSnapshot()
					s.notes = append(s.notes, fmt.Sprintf("[harness] omitted %d image(s) from the transcript because the model API rejected them.", count))
					s.flushNotes()
					_ = s.saveTranscript(false)
					s.saveMeta()
					continue
				}
			}
			// Stage 5: Strip rejected reasoning/thinking blocks and signatures.
			if !strippedReasoning && ae.isReasoningError() {
				strippedReasoning = true
				if cleaned, count := prov.StripReasoning(s.items); count > 0 {
					prefixLen := commonItemPrefix(s.items, cleaned)
					s.items = cleaned
					s.pruneRequestEnds(prefixLen)
					s.clearKeepaliveSnapshot()
					s.notes = append(s.notes, fmt.Sprintf("[harness] stripped %d reasoning/thinking block(s) from the transcript because the model API rejected them.", count))
					s.flushNotes()
					_ = s.saveTranscript(false)
					s.saveMeta()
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

		if refusal, cancelled := s.approve(ctx, ToolCall{ID: segID, Tool: "bash", Input: json.RawMessage(tc.Arguments)}); refusal != "" {
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: refusal, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return refusal, cancelled
		}

		if blocked, reason := runPreBashHooks(ctx, s.hooks, s.dir, s.env, hookPayload{
			Event:       "pre_bash",
			Session:     s.cursor,
			WorkDir:     s.dir,
			Turn:        s.meta.Turn,
			Command:     command,
			Description: preview,
		}); blocked {
			msg := "bash: blocked by hook: " + reason
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: msg, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return msg, false
		}

		outPath := filepath.Join(s.root, "log", "outputs", fmt.Sprintf("t%03d_c%d.txt", s.meta.Turn, callIdx))
		stopKeepalive := s.startBashKeepalive(ctx)
		bashEnv := s.bashEnv
		if bashEnv == nil {
			bashEnv = s.env
		}
		output, exitCode, failed, cancelled := runBashExec(ctx, command, s.dir, bashEnv, timeout, outPath, s.maxOut, func(partial string) {
			s.emit.Emit(agent.Event{Type: agent.ToolOutput, Segment: segID, Tool: "bash", Text: partial})
		})
		stopKeepalive()
		if cancelled {
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: output, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return output, true
		}
		if s.hooks != nil && len(s.hooks.PostBash) > 0 {
			code := exitCode
			warnings := runAdvisoryHooks(ctx, s.hooks, s.hooks.PostBash, s.dir, s.env, hookPayload{
				Event:       "post_bash",
				Session:     s.cursor,
				WorkDir:     s.dir,
				Turn:        s.meta.Turn,
				Command:     command,
				Description: preview,
				ExitCode:    &code,
			})
			s.notes = append(s.notes, warnings...)
		}
		endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: output, Failed: failed, Time: time.Now()}
		s.recordJournal(endEv)
		s.emit.Emit(endEv)
		return output, false
	}

	// Lazy MCP discovery/invocation meta-tool.
	if tc.Name == "mcp" && s.mcpLazy && s.mcp.hasServers() {
		if parseErr != nil || args == nil {
			msg := fmt.Sprintf("mcp: arguments must be a valid JSON object (%v)", parseErr)
			s.emitToolOnce(segID, "mcp", "", msg, true)
			return msg, false
		}
		action, _ := args["action"].(string)
		srvName, _ := args["server"].(string)
		toolName, _ := args["tool"].(string)
		preview := strings.TrimSpace(action)
		if srvName != "" && toolName != "" {
			preview += " " + srvName + "/" + toolName
		} else if srvName != "" {
			preview += " " + srvName
		} else if toolName != "" {
			preview += " " + toolName
		}
		startEv := agent.Event{Type: agent.ToolStart, Segment: segID, Tool: "mcp", Preview: preview, Time: time.Now()}
		s.recordJournal(startEv)
		s.emit.Emit(startEv)

		outDir := filepath.Join(s.root, "log", "outputs")
		baseName := fmt.Sprintf("t%03d_c%d", s.meta.Turn, callIdx)
		text, failed, cancelled := s.mcp.executeLazy(ctx, args, outDir, baseName, s.maxOut, func(tool string, input json.RawMessage) (string, bool) {
			return s.approve(ctx, ToolCall{ID: segID, Tool: tool, Input: input})
		})
		endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "mcp", Text: text, Failed: failed, Time: time.Now()}
		s.recordJournal(endEv)
		s.emit.Emit(endEv)
		return text, cancelled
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
		if refusal, cancelled := s.approve(ctx, ToolCall{ID: segID, Tool: displayTool, Input: json.RawMessage(tc.Arguments)}); refusal != "" {
			endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: refusal, Failed: true, Time: time.Now()}
			s.recordJournal(endEv)
			s.emit.Emit(endEv)
			return refusal, cancelled
		}
		res, err := mt.client.call(ctx, mt.toolName, json.RawMessage(tc.Arguments))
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
		outDir := filepath.Join(s.root, "log", "outputs")
		baseName := fmt.Sprintf("t%03d_c%d", s.meta.Turn, callIdx)
		text := formatMCPResult(res, outDir, baseName)
		if s.maxOut > 0 && utf8.RuneCountInString(text) > s.maxOut {
			outPath := filepath.Join(outDir, baseName+".txt")
			fullPath := ""
			if os.MkdirAll(outDir, 0o755) == nil && os.WriteFile(outPath, []byte(text), 0o644) == nil {
				fullPath = outPath
			}
			text = truncateMiddle(text, s.maxOut, fullPath)
		}
		endEv := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: displayTool, Text: text, Failed: res.IsError, Time: time.Now()}
		s.recordJournal(endEv)
		s.emit.Emit(endEv)
		return text, false
	}

	msg := fmt.Sprintf("unknown tool %q", tc.Name)
	s.emitToolOnce(segID, tc.Name, "", msg, true)
	return msg, false
}

// startBashKeepalive runs a background Anthropic prompt-cache keepalive loop
// during a bash command execution. Calling the returned stop function cancels
// any in-flight keepalive HTTP request, waits for the goroutine to exit, and
// folds accumulated keepalive usage/cost into s.meta.
func (s *session) startBashKeepalive(ctx context.Context) func() {
	if s.currentAPI() != APIAnthropic || len(s.lastWireBody) == 0 || s.lastCacheTokens <= 0 {
		return func() {}
	}
	interval := s.driver.cacheKeepalive()
	if interval <= 0 {
		return func() {}
	}
	ac, ok := s.activeProvider().(*anthropicClient)
	if !ok || ac.capFor(anthropicModelKey(s.lastWireModel)).noCacheControl {
		return func() {}
	}

	mc := s.lastWireModel
	wireBody := append([]byte(nil), s.lastWireBody...)
	cacheTokens := s.lastCacheTokens
	promptTokens := s.lastPromptTokens
	baseCost := s.meta.CostUSD
	maxCostUSD := s.driver.MaxCostUSD

	var (
		hasSavingsCap bool
		savingsCap    float64
		estPingCost   float64
	)
	if price, ok := mc.pricing(); ok {
		_, readRate, writeRate, _ := resolvePricingRates(price, promptTokens)
		if writeRate <= readRate {
			return func() {}
		}
		hasSavingsCap = true
		savingsCap = (writeRate - readRate) * float64(cacheTokens) / 1e6
		estPingCost = readRate * float64(cacheTokens) / 1e6
	}

	keepCtx, keepCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var result struct {
		usage chatUsage
		cost  float64
		hasC  bool
	}

	go func() {
		defer close(done)
		const maxUnknownPings = 11
		pings := 0
		var spent float64

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-keepCtx.Done():
				return
			case <-ticker.C:
			}

			if hasSavingsCap {
				if spent+estPingCost > savingsCap {
					return
				}
				if maxCostUSD > 0 && (baseCost+spent >= maxCostUSD || baseCost+spent+estPingCost > maxCostUSD) {
					return
				}
			} else {
				if pings >= maxUnknownPings {
					return
				}
				if maxCostUSD > 0 && baseCost+spent >= maxCostUSD {
					return
				}
			}

			resp, err := ac.sendKeepalive(keepCtx, mc, wireBody)
			if err != nil {
				if keepCtx.Err() != nil {
					return
				}
				var ae *apiError
				if errors.As(err, &ae) {
					if ae.Status == http.StatusBadRequest || ae.Status == http.StatusNotFound || ae.Status == http.StatusUnprocessableEntity {
						return
					}
				}
				continue
			}
			pings++
			result.usage.PromptTokens += resp.Usage.PromptTokens
			result.usage.CachedTokens += resp.Usage.CachedTokens
			result.usage.CacheWriteTokens += resp.Usage.CacheWriteTokens
			result.usage.CompletionTokens += resp.Usage.CompletionTokens
			if cost, ok := CalculateCost(mc, resp.Usage); ok {
				spent += cost
				result.cost += cost
				result.hasC = true
			}
			// Stop keepalive if the ping missed cache or triggered a cache rewrite.
			if resp.Usage.CachedTokens == 0 || resp.Usage.CacheWriteTokens > 0 {
				return
			}
			if hasSavingsCap && spent >= savingsCap {
				return
			}
			if maxCostUSD > 0 && baseCost+spent >= maxCostUSD {
				return
			}
		}
	}()

	return func() {
		keepCancel()
		<-done
		used := result.usage.PromptTokens > 0 || result.usage.CompletionTokens > 0 || result.usage.CachedTokens > 0 || result.usage.CacheWriteTokens > 0
		if used {
			s.meta.InputTokens += result.usage.PromptTokens
			s.meta.CachedTokens += result.usage.CachedTokens
			s.meta.CacheWriteTokens += result.usage.CacheWriteTokens
			s.meta.OutputTokens += result.usage.CompletionTokens
		}
		if used || result.hasC {
			s.charge(result.cost, result.hasC)
		}
	}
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
	s.emitUsageEvent(agent.Event{Tokens: tokens, Window: window})
}

// emitUsageEvent emits ev as a Usage event with the cost that no event told yet.
func (s *session) emitUsageEvent(ev agent.Event) {
	ev.Type, ev.Time, ev.Cost, ev.Unpriced = agent.Usage, time.Now(), s.untoldCost, s.unpriced
	s.untoldCost, s.unpriced = 0, false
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
		if img.Data == "" && strings.TrimSpace(img.Path) != "" {
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": strings.TrimSpace(img.Path)},
			})
			continue
		}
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
