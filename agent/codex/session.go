package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// maxOutput bounds the command output kept while it streams.
const maxOutput = 16 << 10

// Start opens or resumes a thread in o.Dir.
func (d *Driver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	// A new thread counts tokens from nothing; a resumed one from its first report.
	s := &session{emitter: agent.NewEmitter(onEvent), settings: o.Settings, outputs: map[string]string{}, ready: make(chan struct{}), countedTokens: o.Cursor == ""}
	exited := make(chan error, 1)
	cmd := d.command(o.Dir)
	cmd.Env = agent.MergeEnv(cmd.Environ(), o.Env)
	c, err := start(cmd, s.handle, func(err error) { exited <- err })
	if err != nil {
		return nil, agent.Info{}, err
	}
	s.client = c
	close(s.ready)
	ctx := context.Background()
	if len(o.Skills) > 0 {
		// Each session runs its own app server, so its extra skill roots
		// reach this thread alone. A root is searched for SKILL.md files,
		// so a skill directory is one.
		if _, err := c.call(ctx, "skills/extraRoots/set", map[string]any{"extraRoots": o.Skills}); err != nil {
			go c.proc.Close(3 * time.Second)
			return nil, agent.Info{}, fmt.Errorf("codex could not add skills, it may need updating: %w", err)
		}
	}
	params := map[string]any{"cwd": o.Dir, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if o.Settings.Model != "" {
		params["model"] = o.Settings.Model
	}
	if o.SystemPrompt != "" {
		// Developer instructions follow Codex's own base instructions.
		params["developerInstructions"] = o.SystemPrompt
	}
	if config := threadConfig(o); len(config) > 0 {
		params["config"] = config
	}
	method := "thread/start"
	if o.Cursor != "" {
		method = "thread/resume"
		params["threadId"], params["excludeTurns"] = o.Cursor, true
	} else {
		params["serviceName"] = agent.Client.Name
	}
	var opened struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	}
	if err := c.callInto(ctx, method, params, &opened); err != nil {
		go c.proc.Close(3 * time.Second)
		return nil, agent.Info{}, err
	}
	s.thread = opened.Thread.ID
	if o.Cursor == "" && o.Title != "" {
		c.call(ctx, "thread/name/set", map[string]any{"threadId": s.thread, "name": o.Title})
	}
	info := agent.Info{Cursor: s.thread, Settings: o.Settings}
	if opened.Model != "" {
		info.Settings.Model = opened.Model
	}
	if info.Settings.Effort == "" {
		info.Settings.Effort = opened.ReasoningEffort
	}
	s.settings = info.Settings
	s.emitter.Open()
	go func() {
		err := <-exited
		if onExit != nil {
			onExit(err)
		}
	}()
	return s, info, nil
}

type session struct {
	client  *client
	emitter *agent.Emitter
	thread  string
	// ready is closed once client is set; the reader may run first.
	ready chan struct{}

	mu       sync.Mutex
	settings agent.Settings
	// tokensIn, tokensCached and tokensOut are the thread's totals last reported, counted once countedTokens is set.
	tokensIn, tokensCached, tokensOut int64
	countedTokens                     bool
	running                           bool
	turn                              string
	settled                           chan struct{}
	// outputs accumulate streamed command output by item.
	outputs map[string]string
	// reasoning is the last reasoning part, to separate parts.
	reasoning   string
	callStarted time.Time
	// retrying is set while a reported connection error is being retried;
	// it is only used on the reader goroutine.
	retrying bool
}

var _ agent.Steerer = (*session)(nil)

func promptInput(p agent.Prompt) []map[string]any {
	input := []map[string]any{{"type": "text", "text": p.Message(), "text_elements": []any{}}}
	for _, img := range p.Images {
		if img.Path != "" {
			input = append(input, map[string]any{"type": "localImage", "path": img.Path})
		}
	}
	return input
}

// begin marks a run as active and returns the channel closed when it settles.
func (s *session) begin() chan struct{} {
	if !s.running {
		s.running, s.settled = true, make(chan struct{})
	}
	return s.settled
}

func (s *session) end() {
	if s.running {
		s.running, s.turn = false, ""
		close(s.settled)
	}
}

func (s *session) Prompt(ctx context.Context, p agent.Prompt) error {
	input := promptInput(p)
	s.mu.Lock()
	params := map[string]any{"threadId": s.thread, "input": input, "summary": "auto"}
	if s.settings.Model != "" {
		params["model"] = s.settings.Model
	}
	if s.settings.Effort != "" {
		params["effort"] = s.settings.Effort
	}
	params["serviceTierForTurn"] = firstNonEmpty(s.settings.Tier, "default")
	s.begin()
	s.mu.Unlock()
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	err := s.client.callInto(ctx, "turn/start", params, &started)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.end()
		return err
	}
	if s.running && s.turn == "" {
		s.turn = started.Turn.ID
	}
	return nil
}

// Steer implements agent.Steerer using Codex's turn/steer request when an
// active turn ID is known, returning ErrSteerUnsupported when no active turn
// can be steered or the app server rejects turn/steer.
func (s *session) Steer(ctx context.Context, p agent.Prompt) error {
	s.mu.Lock()
	running, turn := s.running, s.turn
	s.mu.Unlock()
	if !running || turn == "" {
		return agent.ErrSteerUnsupported
	}
	params := map[string]any{
		"threadId":       s.thread,
		"expectedTurnId": turn,
		"input":          promptInput(p),
	}
	if _, err := s.client.call(ctx, "turn/steer", params); err != nil {
		if errors.Is(err, agent.ErrClosed) || ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("%w: %v", agent.ErrSteerUnsupported, err)
	}
	return nil
}

// Abort interrupts the active turn and waits for its completion.
func (s *session) Abort(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	for {
		s.mu.Lock()
		running, turn, settled := s.running, s.turn, s.settled
		s.mu.Unlock()
		if !running {
			return nil
		}
		if turn != "" {
			if _, err := s.client.call(ctx, "turn/interrupt", map[string]any{"threadId": s.thread, "turnId": turn}); err != nil {
				return err
			}
			select {
			case <-settled:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// The turn was requested but its ID has not arrived yet.
		select {
		case <-settled:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Configure takes effect with the next turn, which carries its own model,
// effort and service tier.
func (s *session) Configure(ctx context.Context, settings agent.Settings) error {
	s.mu.Lock()
	s.settings = settings
	s.mu.Unlock()
	return nil
}

func (s *session) Close(grace time.Duration) { s.client.proc.Close(grace) }

func (s *session) handle(m message) {
	if len(m.ID) > 0 {
		go func() {
			<-s.ready
			s.client.reply(m)
		}()
		return
	}
	emit := s.emitter.Emit
	switch m.Method {
	case "turn/started":
		var p struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		json.Unmarshal(m.Params, &p)
		s.mu.Lock()
		s.begin()
		s.turn, s.reasoning, s.callStarted = p.Turn.ID, "", time.Time{}
		s.mu.Unlock()
		s.retrying = false
		emit(agent.Event{Type: agent.Started})
	case "item/started", "item/completed":
		var p struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return
		}
		var it item
		if json.Unmarshal(p.Item, &it) != nil {
			return
		}
		done := m.Method == "item/completed"
		if it.Type == "userMessage" && done {
			return
		}
		if it.Type != "userMessage" {
			if !done {
				s.noteCallStarted()
			}
			s.recovered()
		}
		if done {
			s.mu.Lock()
			delete(s.outputs, it.ID)
			s.mu.Unlock()
		}
		for _, ev := range itemEventsFrom(&it, done, time.Time{}) {
			emit(ev)
		}
	case "item/agentMessage/delta":
		var p delta
		if json.Unmarshal(m.Params, &p) == nil && p.Delta != "" {
			s.noteCallStarted()
			s.recovered()
			emit(agent.Event{Type: agent.TextDelta, Segment: p.ItemID, Text: p.Delta})
		}
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p delta
		if json.Unmarshal(m.Params, &p) != nil || p.Delta == "" {
			return
		}
		s.noteCallStarted()
		s.recovered()
		// Parts arrive without separators of their own.
		part := p.ItemID + "/" + string(p.SummaryIndex) + string(p.ContentIndex)
		s.mu.Lock()
		separate := s.reasoning != "" && s.reasoning != part && strings.HasPrefix(s.reasoning, p.ItemID+"/")
		s.reasoning = part
		s.mu.Unlock()
		if separate {
			emit(agent.Event{Type: agent.ThinkingDelta, Segment: p.ItemID, Text: "\n\n"})
		}
		emit(agent.Event{Type: agent.ThinkingDelta, Segment: p.ItemID, Text: p.Delta})
	case "item/commandExecution/outputDelta":
		var p delta
		if json.Unmarshal(m.Params, &p) != nil || p.Delta == "" {
			return
		}
		s.mu.Lock()
		out := s.outputs[p.ItemID] + p.Delta
		if len(out) > maxOutput {
			out = out[len(out)-maxOutput:]
		}
		s.outputs[p.ItemID] = out
		s.mu.Unlock()
		emit(agent.Event{Type: agent.ToolOutput, Segment: p.ItemID, Text: out})
	case "thread/tokenUsage/updated":
		var p struct {
			TokenUsage struct {
				Last struct {
					TotalTokens int64 `json:"totalTokens"`
				} `json:"last"`
				Total struct {
					InputTokens       int64 `json:"inputTokens"`
					CachedInputTokens int64 `json:"cachedInputTokens"`
					OutputTokens      int64 `json:"outputTokens"`
				} `json:"total"`
				ModelContextWindow int64 `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			// The thread's totals grow by what each call read and wrote; a resumed thread's first report only sets where they start.
			total := p.TokenUsage.Total
			s.mu.Lock()
			in, cached, out := total.InputTokens-s.tokensIn, total.CachedInputTokens-s.tokensCached, total.OutputTokens-s.tokensOut
			if !s.countedTokens {
				in, cached, out = 0, 0, 0
			}
			s.tokensIn, s.tokensCached, s.tokensOut, s.countedTokens = total.InputTokens, total.CachedInputTokens, total.OutputTokens, true
			var generating time.Duration
			if out > 0 && !s.callStarted.IsZero() {
				generating = time.Since(s.callStarted)
				s.callStarted = time.Time{}
			}
			s.mu.Unlock()
			emit(agent.Event{Type: agent.Usage, Tokens: p.TokenUsage.Last.TotalTokens, Window: p.TokenUsage.ModelContextWindow, Input: max(in, 0), Cached: max(cached, 0), Output: max(out, 0), Generating: generating})
		}
	case "thread/name/updated":
		var p struct {
			ThreadID   string `json:"threadId"`
			ThreadName string `json:"threadName"`
		}
		if json.Unmarshal(m.Params, &p) == nil && p.ThreadID == s.thread && strings.TrimSpace(p.ThreadName) != "" {
			emit(agent.Event{Type: agent.Title, Text: strings.TrimSpace(p.ThreadName)})
		}
	case "error":
		// Errors that will be retried, such as reconnecting without a
		// network, are shown while the turn keeps running, since Codex may
		// wait for the network indefinitely.
		var p struct {
			Error     turnError `json:"error"`
			WillRetry bool      `json:"willRetry"`
		}
		if json.Unmarshal(m.Params, &p) == nil && p.Error.text() != "" {
			s.retrying = p.WillRetry
			emit(agent.Event{Type: agent.Error, Text: p.Error.text()})
		}
	case "turn/completed":
		var p struct {
			Turn turn `json:"turn"`
		}
		json.Unmarshal(m.Params, &p)
		if p.Turn.Status == "failed" && p.Turn.Error != nil && p.Turn.Error.text() != "" {
			emit(agent.Event{Type: agent.Error, Text: p.Turn.Error.text()})
		}
		emit(agent.Event{Type: agent.Settled, Aborted: p.Turn.Status == "interrupted"})
		s.mu.Lock()
		s.end()
		s.callStarted = time.Time{}
		s.outputs = map[string]string{}
		s.mu.Unlock()
	}
}

func (s *session) noteCallStarted() {
	s.mu.Lock()
	if s.callStarted.IsZero() {
		s.callStarted = time.Now()
	}
	s.mu.Unlock()
}

// recovered clears a retried error once the turn produces output again.
func (s *session) recovered() {
	if s.retrying {
		s.retrying = false
		s.emitter.Emit(agent.Event{Type: agent.Error})
	}
}

type delta struct {
	ItemID       string          `json:"itemId"`
	Delta        string          `json:"delta"`
	SummaryIndex json.RawMessage `json:"summaryIndex"`
	ContentIndex json.RawMessage `json:"contentIndex"`
}

type turn struct {
	ID          string            `json:"id"`
	Status      string            `json:"status"`
	Items       []json.RawMessage `json:"items"`
	StartedAt   int64             `json:"startedAt"`
	CompletedAt int64             `json:"completedAt"`
	Error       *turnError        `json:"error"`
}

// turnError is a turn's failure; details carry the underlying cause, such
// as a refused connection.
type turnError struct {
	Message string `json:"message"`
	Details string `json:"additionalDetails"`
}

func (e turnError) text() string {
	message, details := strings.TrimSpace(e.Message), strings.TrimSpace(e.Details)
	switch {
	case details == "" || details == message:
		return message
	case message == "":
		return details
	}
	return message + ": " + details
}

type previewField string

func (p *previewField) UnmarshalJSON(data []byte) error {
	*p = previewField(agent.Preview(data))
	return nil
}

type codexContent struct {
	userText      string
	reasoningText string
}

func (c *codexContent) UnmarshalJSON(data []byte) error {
	// userMessage content is [{"type":"text","text":"..."}]; reasoning content is ["..."].
	for i, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '[':
			// Peek first element to distinguish string array from object array.
			for _, x := range data[i+1:] {
				switch x {
				case ' ', '\t', '\r', '\n':
					continue
				case '{':
					var items []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}
					if json.Unmarshal(data, &items) == nil {
						var first string
						var buf strings.Builder
						count := 0
						for _, it := range items {
							if it.Type == "text" && it.Text != "" {
								switch count {
								case 0:
									first = it.Text
								case 1:
									buf.WriteString(first)
									buf.WriteByte('\n')
									buf.WriteString(it.Text)
								default:
									buf.WriteByte('\n')
									buf.WriteString(it.Text)
								}
								count++
							}
						}
						if count == 1 {
							c.userText = first
						} else if count > 1 {
							c.userText = buf.String()
						}
					}
					return nil
				case '"':
					var parts []string
					if json.Unmarshal(data, &parts) == nil {
						c.reasoningText = strings.Join(parts, "\n\n")
					}
					return nil
				default:
					return nil
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// item holds the fields of the thread items Agio shows.
type item struct {
	Type, ID, Text, Status, Command, Tool, Query, Path, Prompt string
	Summary                                                    []string
	Content                                                    codexContent
	CommandActions                                             []struct {
		Type, Command, Path, Query string
	}
	AggregatedOutput string
	ExitCode         int
	Changes          []struct {
		Path, Diff string
	}
	Arguments previewField
	Result    *struct {
		Content []struct {
			Type, Text string
		}
	}
	ContentItems []struct {
		Type, Text string
	}
	Success *bool
	Error   *struct {
		Message string
	}
}

// itemEvents converts a thread item. Started items open their step;
// completed ones settle it with final content.
func itemEvents(raw json.RawMessage, done bool, at time.Time) []agent.Event {
	var it item
	if json.Unmarshal(raw, &it) != nil {
		return nil
	}
	return itemEventsFrom(&it, done, at)
}

func itemEventsFrom(it *item, done bool, at time.Time) []agent.Event {
	return appendItemEvents(nil, it, done, at)
}

func appendItemEvents(dst []agent.Event, it *item, done bool, at time.Time) []agent.Event {
	appendTool := func(name, preview, output string, failed bool) []agent.Event {
		dst = append(dst, agent.Event{Type: agent.ToolStart, Segment: it.ID, Tool: name, Preview: preview, Time: at})
		if !done {
			return dst
		}
		return append(dst, agent.Event{Type: agent.ToolEnd, Segment: it.ID, Tool: name, Text: transcript.BoundOutput(output), Failed: failed, Time: at})
	}
	failed := it.Status == "failed" || it.Status == "declined"
	switch it.Type {
	case "userMessage":
		return append(dst, agent.Event{Type: agent.UserMessage, Segment: it.ID, Text: it.Content.userText, Time: at})
	case "agentMessage":
		if done && it.Text != "" {
			return append(dst, agent.Event{Type: agent.TextDone, Segment: it.ID, Text: it.Text, Time: at})
		}
	case "reasoning":
		text := strings.Join(it.Summary, "\n\n")
		if text == "" {
			text = it.Content.reasoningText
		}
		if done && strings.TrimSpace(text) != "" {
			return append(dst, agent.Event{Type: agent.ThinkingDone, Segment: it.ID, Text: text, Time: at})
		}
	case "commandExecution":
		name, preview := commandTool(it)
		return appendTool(name, preview, it.AggregatedOutput, failed || it.ExitCode != 0)
	case "fileChange":
		var preview, output string
		switch len(it.Changes) {
		case 0:
		case 1:
			preview = it.Changes[0].Path
			output = it.Changes[0].Diff
		default:
			preview = it.Changes[0].Path + " …"
			var b strings.Builder
			total := len(it.Changes) - 1
			for _, c := range it.Changes {
				total += len(c.Diff)
			}
			b.Grow(total)
			for i, c := range it.Changes {
				if i > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(c.Diff)
			}
			output = b.String()
		}
		return appendTool("edit", preview, output, failed)
	case "mcpToolCall", "dynamicToolCall":
		var texts []string
		if it.Result != nil {
			for _, c := range it.Result.Content {
				if c.Text != "" {
					texts = append(texts, c.Text)
				}
			}
		}
		for _, c := range it.ContentItems {
			if c.Text != "" {
				texts = append(texts, c.Text)
			}
		}
		if it.Error != nil && it.Error.Message != "" {
			texts, failed = append(texts, it.Error.Message), true
		}
		if it.Success != nil && !*it.Success {
			failed = true
		}
		return appendTool(it.Tool, string(it.Arguments), strings.Join(texts, "\n"), failed)
	case "webSearch":
		return appendTool("web_search", it.Query, "", false)
	case "imageView":
		return appendTool("read", it.Path, "", false)
	case "collabAgentToolCall":
		return appendTool("agent", agent.FirstLine(it.Prompt), "", failed)
	}
	return dst
}

// stripShellWrapper removes an outer `.../sh -c '...'`, `.../bash -lc '...'` or
// `.../zsh -lc '...'` wrapper without regular expression overhead.
func stripShellWrapper(command string) (string, bool) {
	if !strings.HasSuffix(command, "'") {
		return "", false
	}
	sp := strings.IndexByte(command, ' ')
	if sp <= 0 {
		return "", false
	}
	shell := command[:sp]
	for i := 0; i < len(shell); i++ {
		switch shell[i] {
		case '\t', '\n', '\r', '\f', '\v':
			return "", false
		}
	}
	if !(strings.HasSuffix(shell, "/sh") || strings.HasSuffix(shell, "/bash") || strings.HasSuffix(shell, "/zsh")) {
		return "", false
	}
	rest := command[sp+1:]
	var inner string
	switch {
	case strings.HasPrefix(rest, "-c '"):
		inner = rest[4 : len(rest)-1]
	case strings.HasPrefix(rest, "-lc '"):
		inner = rest[5 : len(rest)-1]
	default:
		return "", false
	}
	if strings.IndexByte(inner, '\n') >= 0 {
		return "", false
	}
	return inner, true
}

// commandTool names a command like pi's built-in tools when Codex parsed it
// into a single read, listing or search.
func commandTool(it *item) (string, string) {
	if len(it.CommandActions) == 1 {
		a := it.CommandActions[0]
		switch a.Type {
		case "read":
			return "read", a.Path
		case "listFiles":
			return "ls", firstNonEmpty(a.Path, a.Command)
		case "search":
			return "grep", firstNonEmpty(a.Query, a.Command)
		}
		if a.Command != "" {
			return "bash", agent.FirstLine(a.Command)
		}
	}
	command := it.Command
	if inner, ok := stripShellWrapper(command); ok {
		command = strings.ReplaceAll(inner, `'\''`, `'`)
	}
	return "bash", agent.FirstLine(command)
}

// History reads a thread's turns through a short-lived app server.
func (d *Driver) History(cursor, dir string) ([]agent.Event, error) {
	if cursor == "" {
		return nil, errors.New("codex thread is unknown")
	}
	c, err := start(d.command(dir), nil, nil)
	if err != nil {
		return nil, err
	}
	defer c.proc.Close(3 * time.Second)
	var events []agent.Event
	page := ""
	for i := 0; i < 64; i++ {
		params := map[string]any{"threadId": cursor, "sortDirection": "asc", "itemsView": "full", "limit": 100}
		if page != "" {
			params["cursor"] = page
		}
		var list struct {
			Data       []turn  `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := c.callInto(context.Background(), "thread/turns/list", params, &list); err != nil {
			return nil, err
		}
		for _, t := range list.Data {
			events = append(events, turnEvents(t)...)
		}
		if list.NextCursor == nil || *list.NextCursor == "" {
			break
		}
		page = *list.NextCursor
	}
	return events, nil
}

func turnEvents(t turn) []agent.Event {
	started, ended := time.Unix(t.StartedAt, 0), time.Time{}
	if t.CompletedAt > 0 {
		ended = time.Unix(t.CompletedAt, 0)
	}
	events := make([]agent.Event, 0, len(t.Items)*2+1)
	prompted := false
	var it item
	for _, raw := range t.Items {
		clear(it.CommandActions)
		savedActions := it.CommandActions[:0]
		clear(it.Changes)
		savedChanges := it.Changes[:0]
		clear(it.Summary)
		savedSummary := it.Summary[:0]
		clear(it.ContentItems)
		savedItems := it.ContentItems[:0]
		it = item{
			CommandActions: savedActions,
			Changes:        savedChanges,
			Summary:        savedSummary,
			ContentItems:   savedItems,
		}
		if json.Unmarshal(raw, &it) != nil {
			continue
		}
		at := ended
		if it.Type == "userMessage" {
			if !prompted {
				prompted, at = true, started
			}
		}
		events = appendItemEvents(events, &it, true, at)
	}
	if !prompted {
		events = append([]agent.Event{{Type: agent.UserMessage, Time: started}}, events...)
	}
	switch {
	case t.Status == "failed" && t.Error != nil:
		events = append(events, agent.Event{Type: agent.Error, Text: t.Error.text(), Time: ended})
	case t.Status == "interrupted":
		events = append(events, agent.Event{Type: agent.Cancelled, Time: ended})
	}
	return events
}

// threadConfig overrides Codex's configuration for one thread.
func threadConfig(o agent.StartOptions) map[string]any {
	config := map[string]any{
		// Keep request_user_input disabled even if enabled in ~/.codex/config.toml,
		// as Agio has no interactive question UI.
		"features.default_mode_request_user_input": false,
	}
	addMCPConfig(config, o.MCPServers)
	for key, value := range o.Env {
		// Codex's shell environment policy may filter what the app server
		// inherits, such as names holding TOKEN, but sets these last. PATH
		// is left inherited, as Codex adds its own directories to it.
		if !strings.EqualFold(key, "PATH") {
			config["shell_environment_policy.set."+key] = value
		}
	}
	return config
}

func addMCPConfig(config map[string]any, servers []agent.MCPServer) {
	for _, m := range servers {
		entry := map[string]any{}
		if m.HTTP() {
			entry["url"] = m.URL
			if len(m.Headers) > 0 {
				entry["http_headers"] = m.Headers
			}
		} else {
			entry["command"] = m.Command
			if len(m.Args) > 0 {
				entry["args"] = m.Args
			}
			if len(m.Env) > 0 {
				entry["env"] = m.Env
			}
		}
		config["mcp_servers."+m.Name] = entry
	}
}
