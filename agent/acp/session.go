package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// abortTimeout bounds the wait for a cancelled prompt's response.
const abortTimeout = 30 * time.Second

// Start opens a new session in o.Dir, or reopens o.Cursor: resumed when the
// agent supports it, else loaded with its replayed history discarded.
func (d *Driver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	s := &session{emitter: agent.NewEmitter(onEvent), loading: o.Cursor != ""}
	exited := make(chan error, 1)
	o.SystemPrompt = joinPrompt(o.SystemPrompt, d.SystemPrompt)
	if len(o.Skills) > 0 && d.PluginDir == "" {
		// An agent with no way to load skills is told where they are instead.
		if index := agent.SkillIndex(o.Skills); index != "" {
			o.SystemPrompt = joinPrompt(o.SystemPrompt, index)
		}
	}
	var args []string
	if o.SystemPrompt != "" && d.AppendSystemPrompt != "" {
		args = []string{d.AppendSystemPrompt, o.SystemPrompt}
	}
	plugin := ""
	if len(o.Skills) > 0 && d.PluginDir != "" {
		dir, err := agent.PluginDir(o.Skills)
		if err != nil {
			return nil, agent.Info{}, err
		}
		// Joined, as such options may take several values.
		plugin, args = dir, append(args, d.PluginDir+"="+dir)
	}
	c, err := d.dial(o.Dir, args, o.Env, func(c *conn) {
		c.onUpdate, c.onRequest = s.update, s.request
	}, func(err error) {
		s.exited()
		os.RemoveAll(plugin)
		exited <- err
	})
	if err != nil {
		os.RemoveAll(plugin)
		return nil, agent.Info{}, err
	}
	s.conn = c
	ctx := context.Background()
	if d.AppendSystemPrompt != "" {
		o.SystemPrompt = "" // given on the command line
	}
	if err := s.open(ctx, d, o); err != nil {
		go c.proc.Close(3 * time.Second)
		return nil, agent.Info{}, d.explain(err)
	}
	settings, err := s.state.configure(ctx, c, o.Settings)
	if err != nil {
		go c.proc.Close(3 * time.Second)
		return nil, agent.Info{}, err
	}
	s.emitter.Open()
	go func() {
		err := <-exited
		if onExit != nil {
			onExit(err)
		}
	}()
	return s, agent.Info{Cursor: s.id, Settings: settings}, nil
}

// open creates or reopens the session, then selects a mode that skips
// permission prompts and the Spec's options.
func (s *session) open(ctx context.Context, d *Driver, o agent.StartOptions) error {
	c := s.conn
	servers, err := mcpServers(o.MCPServers, c.caps, d.HTTPMCP)
	params := d.withMeta(newSession(o.Dir, servers), o.SystemPrompt)
	st := state{fast: d.FastSuffix}
	switch {
	case err != nil:
	case o.Cursor == "":
		err = c.callInto(ctx, "session/new", params, &st)
	case c.caps.canResume():
		params["sessionId"] = o.Cursor
		err = c.callInto(ctx, "session/resume", params, &st)
	case c.caps.LoadSession:
		params["sessionId"] = o.Cursor
		err = c.callInto(ctx, "session/load", params, &st)
	default:
		err = errNoSession
	}
	s.mu.Lock()
	s.loading = false
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if st.SessionID == "" {
		st.SessionID = o.Cursor
	}
	if st.SessionID == "" {
		return errors.New("the agent opened no session")
	}
	if err := st.selectMode(ctx, c, d.Modes); err != nil {
		return err
	}
	if err := st.selectOptions(ctx, c, d.Options); err != nil {
		return err
	}
	s.id, s.state = st.SessionID, st
	return nil
}

// session is one ACP conversation; each run is one session/prompt request.
type session struct {
	conn    *conn
	emitter *agent.Emitter
	id      string

	// config guards state across configuration requests, which the reader
	// answers, so it is never held with mu.
	config sync.Mutex
	state  state

	mu sync.Mutex
	// loading discards the history session/load replays.
	loading  bool
	running  bool
	aborting bool
	settled  chan struct{}
	stream   stream
}

func (s *session) exited() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end()
}

// end closes the current run; the caller holds mu.
func (s *session) end() {
	s.stream.resetRun()
	if s.running {
		s.running, s.aborting = false, false
		close(s.settled)
	}
}

func (s *session) Prompt(ctx context.Context, p agent.Prompt) error {
	s.mu.Lock()
	if !s.running {
		s.running, s.settled = true, make(chan struct{})
	}
	s.stream.resetRun()
	settled := s.settled
	s.mu.Unlock()
	blocks := []map[string]any{{"type": "text", "text": p.Message()}}
	for _, img := range p.Images {
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": img.MimeType, "data": img.Data})
	}
	s.emitter.Emit(agent.Event{Type: agent.Started})
	ch, _, err := s.conn.request("session/prompt", map[string]any{"sessionId": s.id, "prompt": blocks})
	if err != nil {
		s.mu.Lock()
		s.end()
		s.mu.Unlock()
		return err
	}
	go s.await(ch, settled)
	return nil
}

// await settles the run once its prompt request returns. The reader
// delivered the run's updates before the response.
func (s *session) await(ch <-chan result, settled chan struct{}) {
	r := <-ch
	if errors.Is(r.err, agent.ErrClosed) {
		return // the exit ends the run
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	json.Unmarshal(r.data, &res)
	s.mu.Lock()
	if !s.running || s.settled != settled {
		s.mu.Unlock()
		return
	}
	aborted := s.aborting || res.StopReason == "cancelled"
	var finalUsage *agent.Event
	if !aborted && r.err == nil {
		finalUsage = s.stream.finishStep(s.stream.clock())
	}
	s.mu.Unlock()
	switch {
	case aborted:
	case r.err != nil:
		s.emitter.Emit(agent.Event{Type: agent.Error, Text: r.err.Error()})
	case res.StopReason == "max_tokens":
		s.emitter.Emit(agent.Event{Type: agent.Error, Text: "The response reached the maximum token limit"})
	case res.StopReason == "max_turn_requests":
		s.emitter.Emit(agent.Event{Type: agent.Error, Text: "The run reached the maximum number of model requests"})
	case res.StopReason == "refusal":
		s.emitter.Emit(agent.Event{Type: agent.Error, Text: "The agent refused to continue"})
	}
	if finalUsage != nil {
		s.emitter.Emit(*finalUsage)
	}
	s.emitter.Emit(agent.Event{Type: agent.Settled, Aborted: aborted})
	s.mu.Lock()
	if s.settled == settled {
		s.end()
	}
	s.mu.Unlock()
}

// Abort cancels the run and waits for its prompt request to return.
func (s *session) Abort(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	s.aborting = true
	settled := s.settled
	s.mu.Unlock()
	if err := s.conn.notify("session/cancel", map[string]any{"sessionId": s.id}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, abortTimeout)
	defer cancel()
	select {
	case <-settled:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Configure applies a model, its tier and reasoning level to later runs.
func (s *session) Configure(ctx context.Context, settings agent.Settings) error {
	s.config.Lock()
	defer s.config.Unlock()
	_, err := s.state.configure(ctx, s.conn, settings)
	return err
}

func (s *session) Close(grace time.Duration) { s.conn.proc.Close(grace) }

// request answers the agent's requests. Form elicitations and interactive
// question tool permissions are declined because Agio has no UI to answer
// them. Other permission requests are approved once, as approving always can
// save a rule in the user's configuration; the client offers no file system
// or terminal methods.
func (s *session) request(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "elicitation/create":
		return map[string]any{"action": "decline"}, nil
	case "session/request_permission":
		s.mu.Lock()
		s.stream.notePermission(s.stream.clock())
		s.mu.Unlock()
	default:
		return nil, errMethodNotFound
	}
	var p struct {
		ToolCall struct {
			Title string `json:"title"`
			Name  string `json:"name"`
			Kind  string `json:"kind"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	json.Unmarshal(params, &p)
	kinds := []string{"allow_once", "allow", "allow_always"}
	if isQuestionTool(p.ToolCall.Title, p.ToolCall.Name, p.ToolCall.Kind) {
		kinds = []string{"reject_once", "reject", "reject_always"}
	}
	chosen := ""
	for _, kind := range kinds {
		for _, o := range p.Options {
			if chosen == "" && o.Kind == kind {
				chosen = o.OptionID
			}
		}
	}
	if chosen == "" {
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": chosen}}, nil
}

func joinPrompt(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

// isQuestionTool reports whether a permission request's tool call names an
// interactive question tool that Agio cannot answer.
func isQuestionTool(title, name, kind string) bool {
	return isQuestionName(name) || isQuestionName(kind) || isQuestionTitle(title)
}

func isQuestionName(s string) bool {
	switch normalizeToolName(s) {
	case "askquestion", "askuserquestion", "askuser", "requestuserinput", "question", "askfollowupquestion", "elicitation":
		return true
	}
	return false
}

func isQuestionTitle(title string) bool {
	title = strings.TrimSpace(title)
	if title == "" {
		return false
	}
	if isQuestionName(title) {
		return true
	}
	lower := strings.ToLower(title)
	for _, prefix := range []string{"run ", "call ", "use ", "invoke ", "execute "} {
		if rest, ok := strings.CutPrefix(lower, prefix); ok {
			lower = strings.TrimSpace(rest)
			break
		}
	}
	if isQuestionName(lower) {
		return true
	}
	var first, after string
	if i := strings.IndexAny(lower, " \t:("); i >= 0 {
		first, after = lower[:i], lower[i:]
	} else {
		first = lower
	}
	firstClean := strings.Trim(first, "`\"'(),.")
	if firstClean == "" {
		return false
	}
	if normalizeToolName(firstClean) == "question" {
		trimmed := strings.TrimSpace(after)
		return trimmed == "" || strings.HasPrefix(trimmed, ":") || strings.HasPrefix(trimmed, "(")
	}
	return isQuestionName(firstClean)
}

func normalizeToolName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case c == '_' || c == '-' || c == ' ':
			continue
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// update reports a session/update notification. Content outside a run, such
// as a loaded session's replay, belongs to no turn.
func (s *session) update(params json.RawMessage) {
	var n notification
	if json.Unmarshal(params, &n) != nil {
		return
	}
	s.mu.Lock()
	loading, running := s.loading, s.running
	var events []agent.Event
	if !loading {
		events = s.stream.events(n.Update, false)
		if !running {
			s.stream.resetRun()
		}
	}
	s.mu.Unlock()
	if loading {
		return
	}
	for _, e := range events {
		switch e.Type {
		case agent.Usage:
			if e.Output > 0 && !running {
				continue
			}
		case agent.Title:
		default:
			if !running {
				continue
			}
		}
		s.emitter.Emit(e)
	}
}

// notification is a session/update's parameters.
type notification struct {
	SessionID string `json:"sessionId"`
	Update    update `json:"update"`
}

// updateContent decodes either a single message content block or a tool call's
// content array in a single pass without intermediate json.RawMessage copies.
type updateContent struct {
	block string
	tool  string
}

func (c *updateContent) UnmarshalJSON(data []byte) error {
	for _, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			var blk struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(data, &blk) == nil && blk.Type == "text" {
				c.block = blk.Text
			}
			return nil
		case '[':
			var items []struct {
				Type    string `json:"type"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if json.Unmarshal(data, &items) == nil {
				var first string
				var buf strings.Builder
				count := 0
				for _, item := range items {
					if item.Type == "content" && item.Content.Type == "text" && item.Content.Text != "" {
						switch count {
						case 0:
							first = item.Content.Text
						case 1:
							buf.WriteString(first)
							buf.WriteByte('\n')
							buf.WriteString(item.Content.Text)
						default:
							buf.WriteByte('\n')
							buf.WriteString(item.Content.Text)
						}
						count++
					}
				}
				if count == 1 {
					c.tool = first
				} else if count > 1 {
					c.tool = buf.String()
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// update is one session update; fields depend on SessionUpdate.
type update struct {
	SessionUpdate string `json:"sessionUpdate"`
	// Content may be populated directly by tests; JSON decoding uses decoded
	// to avoid intermediate json.RawMessage copies and extra unmarshal passes.
	Content    json.RawMessage `json:"-"`
	Decoded    updateContent   `json:"content"`
	MessageID  string          `json:"messageId"`
	ToolCallID string          `json:"toolCallId"`
	Title      *string         `json:"title"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	RawInput   json.RawMessage `json:"rawInput"`
	RawOutput  json.RawMessage `json:"rawOutput"`
	Locations  []struct {
		Path string `json:"path"`
	} `json:"locations"`
	Used *int64 `json:"used"`
	Size *int64 `json:"size"`
}

func (u *update) blockText() string {
	if len(u.Content) > 0 {
		return blockText(u.Content)
	}
	return u.Decoded.block
}

func (u *update) toolText() string {
	if len(u.Content) > 0 {
		return toolText(u.Content)
	}
	return u.Decoded.tool
}

// stream gives text and thinking chunks segments: a chunk continues the
// segment of the previous update when that was a chunk of its kind and
// message.
type stream struct {
	kind, message, segment string
	n                      int
	// kinds holds each tool call's kind.
	kinds      map[string]string
	stepStart  time.Time
	stepEnd    time.Time
	stepStream transcript.Stream
	rawTokens  map[string]int64
	now        func() time.Time
}

func (st *stream) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

func (st *stream) resetRun() {
	st.kind, st.message, st.segment = "", "", ""
	st.stepStart, st.stepEnd = time.Time{}, time.Time{}
	st.stepStream = transcript.Stream{}
	clear(st.rawTokens)
}

func (st *stream) notePermission(at time.Time) {
	if !st.stepStart.IsZero() && st.stepEnd.IsZero() && !at.Before(st.stepStart) {
		st.stepEnd = at
	}
}

func addStreamText(s *transcript.Stream, text string) {
	var ascii, nonASCII int64
	for i := 0; i < len(text); {
		if text[i] < utf8.RuneSelf {
			ascii++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		nonASCII++
		i += size
	}
	s.Bytes += ascii
	s.Runes += nonASCII
}

func estimateRawTokens(raw json.RawMessage) int64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	var s transcript.Stream
	for i := 0; i < len(trimmed); {
		if trimmed[i] < utf8.RuneSelf {
			s.Bytes++
			i++
			continue
		}
		_, size := utf8.DecodeRune(trimmed[i:])
		s.Runes++
		i += size
	}
	return s.Tokens()
}

func (st *stream) rawDelta(toolCallID string, raw json.RawMessage) int64 {
	est := estimateRawTokens(raw)
	if est <= 0 {
		return 0
	}
	if st.rawTokens == nil {
		st.rawTokens = map[string]int64{}
	}
	prev := st.rawTokens[toolCallID]
	if est <= prev {
		return 0
	}
	st.rawTokens[toolCallID] = est
	return est - prev
}

func (st *stream) stepDuration(now time.Time) time.Duration {
	end := now
	if !st.stepEnd.IsZero() && !st.stepEnd.Before(st.stepStart) {
		end = st.stepEnd
	}
	return max(0, end.Sub(st.stepStart))
}

func (st *stream) finishStep(now time.Time) *agent.Event {
	tokens := st.stepStream.Tokens()
	if st.stepStart.IsZero() || tokens <= 0 {
		st.stepStart, st.stepEnd = time.Time{}, time.Time{}
		st.stepStream = transcript.Stream{}
		return nil
	}
	gen := st.stepDuration(now)
	st.stepStart, st.stepEnd = time.Time{}, time.Time{}
	st.stepStream = transcript.Stream{}
	return &agent.Event{Type: agent.Usage, Output: tokens, Generating: gen}
}

func (st *stream) chunk(kind, message string) string {
	if st.kind != kind || message != "" && message != st.message {
		st.n++
		st.segment = fmt.Sprintf("%s-%d", kind, st.n)
	}
	st.kind, st.message = kind, message
	return st.segment
}

// events converts an update. User messages are reported only from history,
// as live ones are Agio's own prompts.
func (st *stream) events(u update, history bool) []agent.Event {
	switch u.SessionUpdate {
	case "user_message_chunk":
		if text := u.blockText(); history && text != "" {
			return []agent.Event{{Type: agent.UserMessage, Segment: st.chunk("user", u.MessageID), Text: text}}
		}
	case "agent_message_chunk":
		if text := u.blockText(); text != "" {
			if !history {
				if st.stepStart.IsZero() {
					st.stepStart = st.clock()
				}
				st.stepEnd = time.Time{}
				addStreamText(&st.stepStream, text)
			}
			return []agent.Event{{Type: agent.TextDelta, Segment: st.chunk("text", u.MessageID), Text: text}}
		}
	case "agent_thought_chunk":
		if text := u.blockText(); text != "" {
			if !history {
				if st.stepStart.IsZero() {
					st.stepStart = st.clock()
				}
				st.stepEnd = time.Time{}
				addStreamText(&st.stepStream, text)
			}
			return []agent.Event{{Type: agent.ThinkingDelta, Segment: st.chunk("thinking", u.MessageID), Text: text}}
		}
	case "tool_call", "tool_call_update":
		st.kind = ""
		if u.ToolCallID == "" {
			return nil
		}
		var events []agent.Event
		if !history {
			now := st.clock()
			rawDelta := st.rawDelta(u.ToolCallID, u.RawInput)
			if !st.stepStart.IsZero() {
				gen := st.stepDuration(now)
				out := st.stepStream.Tokens() + rawDelta
				st.stepStart, st.stepEnd = time.Time{}, time.Time{}
				st.stepStream = transcript.Stream{}
				if out > 0 {
					events = append(events, agent.Event{Type: agent.Usage, Output: out, Generating: gen})
				}
			} else if rawDelta > 0 {
				events = append(events, agent.Event{Type: agent.Usage, Output: rawDelta})
			}
		}
		title := ""
		if u.Title != nil {
			title = *u.Title
		}
		// Updates repeat only changed fields; the call's kind names it.
		if st.kinds == nil {
			st.kinds = map[string]string{}
		}
		kind, known := st.kinds[u.ToolCallID]
		if u.Kind != "" {
			kind = u.Kind
		}
		st.kinds[u.ToolCallID] = kind
		ev := agent.Event{Type: agent.ToolStart, Segment: u.ToolCallID, Preview: agent.Preview(u.RawInput)}
		if !known || u.Kind != "" || toolName(kind, "") == "" {
			ev.Tool = toolName(kind, title)
		}
		if ev.Preview == "" && len(u.Locations) > 0 {
			ev.Preview = u.Locations[0].Path
		}
		if ev.Preview == "" && !known && ev.Tool != agent.FirstLine(title) {
			ev.Preview = agent.FirstLine(title)
		}
		if !known || ev.Tool != "" || ev.Preview != "" {
			events = append(events, ev)
		}
		// Content beside input in an unfinished call is its arguments or
		// description as they stream, not its output; a result may come as
		// raw output only.
		finished := u.Status == "completed" || u.Status == "failed"
		output := ""
		if len(u.RawInput) == 0 || finished {
			output = u.toolText()
		}
		if output == "" && finished {
			output = rawText(u.RawOutput)
		}
		switch {
		case finished:
			events = append(events, agent.Event{Type: agent.ToolEnd, Segment: u.ToolCallID, Text: transcript.BoundOutput(output), Failed: u.Status == "failed"})
		default:
			if output != "" {
				events = append(events, agent.Event{Type: agent.ToolOutput, Segment: u.ToolCallID, Text: transcript.BoundOutput(output)})
			}
		}
		return events
	case "usage_update":
		var e agent.Event
		if u.Used != nil {
			e.Tokens = *u.Used
		}
		if u.Size != nil {
			e.Window = *u.Size
		}
		if e.Tokens > 0 || e.Window > 0 {
			e.Type = agent.Usage
			return []agent.Event{e}
		}
	case "session_info_update":
		if u.Title != nil && strings.TrimSpace(*u.Title) != "" {
			return []agent.Event{{Type: agent.Title, Text: strings.TrimSpace(*u.Title)}}
		}
	}
	return nil
}

// toolName maps ACP's tool kinds to the names Agio groups activities by;
// other kinds keep the agent's title.
func toolName(kind, title string) string {
	switch kind {
	case "read":
		return "read"
	case "edit", "delete", "move":
		return "edit"
	case "search":
		return "grep"
	case "execute":
		return "bash"
	case "fetch":
		return "web_search"
	}
	return agent.FirstLine(title)
}

// blockText is a content block's text; other blocks have none.
func blockText(raw json.RawMessage) string {
	var b struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// rawText is a tool's raw output when it is a string or a text block.
func rawText(raw json.RawMessage) string {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			var text string
			if json.Unmarshal(raw, &text) == nil {
				return text
			}
			return ""
		case '{':
			return blockText(raw)
		default:
			return ""
		}
	}
	return ""
}

// toolText joins the text of a tool call's content, which replaces earlier
// content when reported.
func toolText(raw json.RawMessage) string {
	var items []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	var parts []string
	for _, item := range items {
		if item.Type == "content" {
			if text := blockText(item.Content); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// historyIdleTimeout bounds how long a pooled history process stays warm
// after inactivity.
const historyIdleTimeout = time.Minute

// historyCloseGrace bounds the wait for a history process to exit after its
// stdin closes.
const historyCloseGrace = time.Second

var _ io.Closer = (*Driver)(nil)

// SetPoolHistory enables or disables keeping a warm history process across
// History calls.
func (d *Driver) SetPoolHistory(on bool) {
	d.historyMu.Lock()
	d.PoolHistory = on
	d.historyMu.Unlock()
}

// Close stops the idle timer and terminates any warm history process.
func (d *Driver) Close() error {
	d.historyMu.Lock()
	d.historyClosed = true
	d.historyGen++
	if d.historyTimer != nil {
		d.historyTimer.Stop()
		d.historyTimer = nil
	}
	hc := d.historyConn
	d.historyConn = nil
	d.historyMu.Unlock()
	if hc != nil {
		hc.close()
	}
	d.historyRunMu.Lock()
	d.historyRunMu.Unlock()
	return nil
}

func (d *Driver) poolHistory() bool {
	d.historyMu.Lock()
	defer d.historyMu.Unlock()
	return d.PoolHistory && !d.historyClosed
}

func (d *Driver) idleTimeout() time.Duration {
	if d.historyIdle > 0 {
		return d.historyIdle
	}
	return historyIdleTimeout
}

func (d *Driver) expireHistory(gen uint64) {
	d.historyMu.Lock()
	if d.historyGen != gen || d.historyInUse || d.historyConn == nil {
		d.historyMu.Unlock()
		return
	}
	hc := d.historyConn
	d.historyConn = nil
	d.historyTimer = nil
	d.historyMu.Unlock()
	hc.close()
}

type historyConn struct {
	conn      *conn
	authed    bool
	closeOnce sync.Once

	updateMu sync.Mutex
	onUpdate func(json.RawMessage)
}

func (d *Driver) dialHistory(dir string) (*historyConn, error) {
	hc := &historyConn{}
	c, err := d.connect(dir, nil, nil, func(c *conn) {
		c.onUpdate = hc.handleUpdate
	}, nil)
	if err != nil {
		return nil, err
	}
	hc.conn = c
	return hc, nil
}

func (h *historyConn) setOnUpdate(fn func(json.RawMessage)) {
	h.updateMu.Lock()
	h.onUpdate = fn
	h.updateMu.Unlock()
}

func (h *historyConn) handleUpdate(params json.RawMessage) {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	if h.onUpdate != nil {
		h.onUpdate(params)
	}
}

func (h *historyConn) dead() bool {
	select {
	case <-h.conn.proc.Done():
		return true
	default:
	}
	h.conn.mu.Lock()
	defer h.conn.mu.Unlock()
	return h.conn.closed
}

func (h *historyConn) close() {
	h.closeOnce.Do(func() {
		h.conn.proc.Close(historyCloseGrace)
	})
}

func historyWorkDir() string {
	dir := os.TempDir()
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir
	}
	return ""
}

// History reads a saved session by loading it in an ACP process, which
// replays it as updates before the load returns. Replayed chunks are joined
// into settled messages.
func (d *Driver) History(cursor, dir string) ([]agent.Event, error) {
	if cursor == "" {
		return nil, fmt.Errorf("%s session is unknown", d.name())
	}
	if !d.poolHistory() {
		hc, err := d.dialHistory(dir)
		if err != nil {
			return nil, err
		}
		defer hc.close()
		events, _, err := d.loadHistoryOn(hc, cursor, dir)
		return events, err
	}
	return d.pooledHistory(cursor, dir)
}

func (d *Driver) pooledHistory(cursor, dir string) ([]agent.Event, error) {
	d.historyRunMu.Lock()
	defer d.historyRunMu.Unlock()

	d.historyMu.Lock()
	if !d.PoolHistory || d.historyClosed {
		d.historyMu.Unlock()
		hc, err := d.dialHistory(dir)
		if err != nil {
			return nil, err
		}
		defer hc.close()
		events, _, err := d.loadHistoryOn(hc, cursor, dir)
		return events, err
	}
	d.historyGen++
	if d.historyTimer != nil {
		d.historyTimer.Stop()
		d.historyTimer = nil
	}
	hc := d.historyConn
	var stale *historyConn
	if hc != nil && hc.dead() {
		stale, hc, d.historyConn = hc, nil, nil
	}
	reused := hc != nil
	if reused {
		d.historyInUse = true
	}
	d.historyMu.Unlock()

	if stale != nil {
		stale.close()
	}

	acquireFresh := func() (*historyConn, error) {
		fresh, err := d.dialHistory(historyWorkDir())
		if err != nil {
			return nil, err
		}
		d.historyMu.Lock()
		if !d.PoolHistory || d.historyClosed {
			d.historyMu.Unlock()
			fresh.close()
			return nil, agent.ErrClosed
		}
		d.historyConn = fresh
		d.historyInUse = true
		d.historyMu.Unlock()
		return fresh, nil
	}

	if hc == nil {
		var err error
		hc, err = acquireFresh()
		if err != nil {
			return nil, err
		}
	}

	events, keep, err := d.loadHistoryOn(hc, cursor, dir)
	if err != nil && reused && (errors.Is(err, agent.ErrClosed) || hc.dead()) {
		d.historyMu.Lock()
		if d.historyConn == hc {
			d.historyConn = nil
		}
		d.historyInUse = false
		closed := !d.PoolHistory || d.historyClosed
		d.historyMu.Unlock()
		hc.close()
		if closed {
			return nil, err
		}
		hc, err = acquireFresh()
		if err != nil {
			return nil, err
		}
		events, keep, err = d.loadHistoryOn(hc, cursor, dir)
	}

	var toClose *historyConn
	d.historyMu.Lock()
	d.historyInUse = false
	if !keep || !d.PoolHistory || d.historyClosed || hc.dead() {
		if d.historyConn == hc {
			d.historyConn = nil
		}
		toClose = hc
	} else if d.historyConn == hc {
		d.historyGen++
		gen := d.historyGen
		d.historyTimer = time.AfterFunc(d.idleTimeout(), func() {
			d.expireHistory(gen)
		})
	}
	d.historyMu.Unlock()
	if toClose != nil {
		toClose.close()
	}
	return events, err
}

func (d *Driver) loadHistoryOn(hc *historyConn, cursor, dir string) ([]agent.Event, bool, error) {
	if !hc.conn.caps.LoadSession {
		return nil, false, errNoSession
	}
	var (
		st     stream
		events []agent.Event
	)
	reset := func() {
		hc.updateMu.Lock()
		st = stream{}
		events = nil
		hc.updateMu.Unlock()
	}
	hc.setOnUpdate(func(params json.RawMessage) {
		var n notification
		if json.Unmarshal(params, &n) != nil {
			return
		}
		for _, ev := range st.events(n.Update, true) {
			events = appendSettled(events, ev)
		}
	})
	defer hc.setOnUpdate(nil)

	params := d.withMeta(map[string]any{"sessionId": cursor, "cwd": dir, "mcpServers": []any{}}, "")
	err := hc.conn.callInto(context.Background(), "session/load", params, nil)
	if err != nil && !hc.authed && !hc.dead() && !errors.Is(err, agent.ErrClosed) && d.canAuth(hc.conn) {
		if authErr := d.authenticate(hc.conn); authErr != nil {
			return nil, false, authErr
		}
		hc.authed = true
		reset()
		err = hc.conn.callInto(context.Background(), "session/load", params, nil)
	}
	if err != nil {
		return nil, !hc.dead() && !errors.Is(err, agent.ErrClosed), d.explain(err)
	}
	hc.setOnUpdate(nil)
	// A user message's segment only joined its chunks.
	for i := range events {
		if events[i].Type == agent.UserMessage {
			events[i].Segment = ""
		}
	}
	return events, true, nil
}

// appendSettled coalesces consecutive chunks of a segment as they arrive.
func appendSettled(out []agent.Event, e agent.Event) []agent.Event {
	if n := len(out); n > 0 && e.Segment != "" && out[n-1].Segment == e.Segment {
		switch last := &out[n-1]; {
		case e.Type == agent.UserMessage && last.Type == agent.UserMessage,
			e.Type == agent.TextDelta && last.Type == agent.TextDone,
			e.Type == agent.ThinkingDelta && last.Type == agent.ThinkingDone:
			last.Text += e.Text
			return out
		case e.Type == agent.ToolOutput && last.Type == agent.ToolOutput:
			last.Text = e.Text
			return out
		}
	}
	switch e.Type {
	case agent.TextDelta:
		e.Type = agent.TextDone
	case agent.ThinkingDelta:
		e.Type = agent.ThinkingDone
	}
	return append(out, e)
}
