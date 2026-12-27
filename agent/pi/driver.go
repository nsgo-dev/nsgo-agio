package pi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// Driver runs pi through its RPC mode as an agent.Driver.
type Driver struct {
	Command Command
}

func (d *Driver) Tool() agent.Tool { return agent.Pi }

// Catalog runs a short-lived, sessionless process to read the default model
// and every configured model.
func (d *Driver) Catalog(ctx context.Context, dir string) (agent.Catalog, error) {
	c, err := Start(Options{Command: d.Command, Dir: dir, Args: []string{"--no-session"}}, nil, nil)
	if err != nil {
		return agent.Catalog{}, err
	}
	defer c.Close(3 * time.Second)
	var state State
	if err := c.CallInto(ctx, map[string]any{"type": "get_state"}, &state); err != nil {
		return agent.Catalog{}, err
	}
	var list struct {
		Models []Model `json:"models"`
	}
	if err := c.CallInto(ctx, map[string]any{"type": "get_available_models"}, &list); err != nil {
		return agent.Catalog{}, err
	}
	catalog := agent.Catalog{Effort: state.ThinkingLevel}
	if state.Model != nil {
		catalog.Model = state.Model.Key()
	}
	for _, m := range list.Models {
		catalog.Models = append(catalog.Models, m.Agent())
	}
	return catalog, nil
}

// Agent converts a configured model to the tool-neutral form.
func (m Model) Agent() agent.Model {
	name := m.Name
	if name == "" {
		name = m.ID
	}
	return agent.Model{Tool: agent.Pi, ID: m.Key(), Name: name, Provider: m.Provider, Detail: m.ID,
		Efforts: m.Levels(), ContextWindow: m.ContextWindow, Images: m.AcceptsImages()}
}

// Start launches pi in o.Dir, applies the settings and reads its state.
func (d *Driver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	emitter := agent.NewEmitter(onEvent)
	s := &session{emitter: emitter, ready: make(chan struct{})}
	exited := make(chan error, 1)
	var args []string
	if o.SystemPrompt != "" {
		args = []string{"--append-system-prompt", o.SystemPrompt}
	}
	for _, skill := range o.Skills {
		args = append(args, "--skill", skill)
	}
	extension := ""
	if len(o.MCPServers) > 0 {
		dir, file, err := mcpExtension(o.MCPServers)
		if err != nil {
			return nil, agent.Info{}, err
		}
		extension, args = dir, append(args, "-e", file)
	}
	c, err := Start(Options{Command: d.Command, Dir: o.Dir, Session: o.Cursor, Args: args, Env: o.Env},
		s.translate,
		func(err error) {
			s.setRunning(false)
			os.RemoveAll(extension)
			exited <- err
		})
	if err != nil {
		os.RemoveAll(extension)
		return nil, agent.Info{}, err
	}
	s.client = c
	close(s.ready)
	ctx := context.Background()
	if provider, id, ok := strings.Cut(o.Settings.Model, "/"); ok {
		_, err = c.Call(ctx, map[string]any{"type": "set_model", "provider": provider, "modelId": id})
	}
	if err == nil && o.Settings.Effort != "" {
		_, err = c.Call(ctx, map[string]any{"type": "set_thinking_level", "level": o.Settings.Effort})
	}
	var state State
	if err == nil {
		err = c.CallInto(ctx, map[string]any{"type": "get_state"}, &state)
	}
	if err != nil {
		go c.Close(3 * time.Second)
		return nil, agent.Info{}, err
	}
	if o.Cursor == "" && o.Title != "" {
		c.Call(ctx, map[string]any{"type": "set_session_name", "name": o.Title})
	}
	info := agent.Info{Cursor: state.SessionFile, Settings: o.Settings}
	if state.Model != nil {
		info.Settings.Model = state.Model.Key()
		info.ContextWindow = state.Model.ContextWindow
	}
	if state.ThinkingLevel != "" {
		info.Settings.Effort = state.ThinkingLevel
	}
	var stats Stats
	if c.CallInto(ctx, map[string]any{"type": "get_session_stats"}, &stats) == nil {
		info.ContextWindow, info.ContextTokens = stats.apply(info.ContextWindow, 0)
	}
	emitter.Open()
	go func() {
		err := <-exited
		if onExit != nil {
			onExit(err)
		}
	}()
	return s, info, nil
}

func (s Stats) apply(window, tokens int64) (int64, int64) {
	if u := s.ContextUsage; u != nil {
		if u.ContextWindow > 0 {
			window = u.ContextWindow
		}
		if u.Tokens != nil {
			tokens = *u.Tokens
		}
	}
	return window, tokens
}

// session translates one pi process's events; translate runs only on the
// client's reader goroutine.
type session struct {
	client  *Client
	emitter *agent.Emitter
	// ready is closed once client is set; the reader may start first.
	ready chan struct{}
	// message counts assistant messages so content indexes stay distinct.
	message     int
	segMsg      int
	segIdx      int
	segID       string
	callStarted time.Time

	mu      sync.Mutex
	running bool
}

var _ agent.Steerer = (*session)(nil)

func (s *session) setRunning(running bool) {
	s.mu.Lock()
	s.running = running
	s.mu.Unlock()
}

func promptCommand(kind string, p agent.Prompt) map[string]any {
	command := map[string]any{"type": kind, "message": p.Message()}
	var images []Image
	for _, img := range p.Images {
		images = append(images, Image{Type: "image", Data: img.Data, MimeType: img.MimeType})
	}
	if len(images) > 0 {
		command["images"] = images
	}
	return command
}

func (s *session) Prompt(ctx context.Context, p agent.Prompt) error {
	s.setRunning(true)
	if _, err := s.client.Call(ctx, promptCommand("prompt", p)); err != nil {
		s.setRunning(false)
		return err
	}
	return nil
}

// Steer implements agent.Steerer using pi's steer RPC command while a run is
// active, falling back via ErrSteerUnsupported when idle or rejected.
func (s *session) Steer(ctx context.Context, p agent.Prompt) error {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if !running {
		return agent.ErrSteerUnsupported
	}
	if _, err := s.client.Call(ctx, promptCommand("steer", p)); err != nil {
		if errors.Is(err, ErrClosed) || ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("%w: %v", agent.ErrSteerUnsupported, err)
	}
	return nil
}

// Abort returns after pi's response, which follows the aborted run's
// agent_settled event.
func (s *session) Abort(ctx context.Context) error {
	_, err := s.client.Call(ctx, map[string]any{"type": "abort"})
	return err
}

func (s *session) Configure(ctx context.Context, settings agent.Settings) error {
	if provider, id, ok := strings.Cut(settings.Model, "/"); ok {
		if _, err := s.client.Call(ctx, map[string]any{"type": "set_model", "provider": provider, "modelId": id}); err != nil {
			return err
		}
	}
	if settings.Effort == "" {
		return nil
	}
	_, err := s.client.Call(ctx, map[string]any{"type": "set_thinking_level", "level": settings.Effort})
	return err
}

func (s *session) Close(grace time.Duration) { s.client.Close(grace) }

func (s *session) segment(index int) string {
	if s.segID != "" && s.segMsg == s.message && s.segIdx == index {
		return s.segID
	}
	s.segMsg = s.message
	s.segIdx = index
	s.segID = "m" + strconv.Itoa(s.message) + "-" + strconv.Itoa(index)
	return s.segID
}

func (s *session) translate(e Event) {
	emit := s.emitter.Emit
	switch e.Type {
	case "agent_start", "turn_start":
		s.callStarted = time.Time{}
		s.setRunning(true)
		emit(agent.Event{Type: agent.Started})
	case "message_start":
		if e.Message == nil {
			return
		}
		switch e.Message.Role {
		case "user":
			emit(agent.Event{Type: agent.UserMessage, Text: e.Message.Content.Text()})
		case "assistant":
			s.message++
			s.callStarted = time.Now()
		}
	case "message_update":
		u := e.AssistantMessageEvent
		if u == nil {
			return
		}
		id := s.segment(u.ContentIndex)
		switch u.Type {
		case "text_delta":
			emit(agent.Event{Type: agent.TextDelta, Segment: id, Text: u.Delta})
		case "text_end":
			emit(agent.Event{Type: agent.TextDone, Segment: id, Text: u.Content})
		case "thinking_delta":
			emit(agent.Event{Type: agent.ThinkingDelta, Segment: id, Text: u.Delta})
		case "thinking_end":
			emit(agent.Event{Type: agent.ThinkingDone, Segment: id, Text: u.Content})
		case "toolcall_start":
			emit(agent.Event{Type: agent.ToolStart, Segment: u.ID, Tool: u.ToolName})
		case "toolcall_delta":
			if u.Delta != "" {
				emit(agent.Event{Type: agent.StreamDelta, Text: u.Delta})
			}
		case "toolcall_end":
			if u.ToolCall != nil {
				emit(agent.Event{Type: agent.ToolStart, Segment: u.ToolCall.ID, Tool: u.ToolCall.Name, Preview: agent.Preview(u.ToolCall.Arguments)})
			}
		}
		if n := e.Usage.ContextTokens(); n > 0 {
			emit(agent.Event{Type: agent.Usage, Tokens: n})
		}
	case "message_end":
		if e.Message != nil && e.Message.Role == "assistant" {
			var generating time.Duration
			if !s.callStarted.IsZero() {
				generating = time.Since(s.callStarted)
				s.callStarted = time.Time{}
			}
			for _, ev := range assistantEvents(e.Message, s.segment, generating) {
				emit(ev)
			}
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		emit(agent.Event{Type: agent.ToolStart, Segment: e.ToolCallID, Tool: e.ToolName, Preview: agent.Preview(e.Args)})
		if e.PartialResult != nil {
			emit(agent.Event{Type: agent.ToolOutput, Segment: e.ToolCallID, Text: e.PartialResult.Content.Text()})
		}
		if e.Type == "tool_execution_end" {
			end := agent.Event{Type: agent.ToolEnd, Segment: e.ToolCallID, Failed: e.IsError}
			if e.Result != nil {
				end.Text = e.Result.Content.Text()
			}
			emit(end)
		}
	case "auto_retry_end":
		if e.Success {
			emit(agent.Event{Type: agent.Error})
		} else {
			emit(agent.Event{Type: agent.Error, Text: e.FinalError})
		}
	case "session_info_changed":
		if e.Name != nil && strings.TrimSpace(*e.Name) != "" {
			emit(agent.Event{Type: agent.Title, Text: strings.TrimSpace(*e.Name)})
		}
	case "extension_ui_request":
		// Dialog requests would block the run; Agio has no extension UI.
		switch e.Method {
		case "select", "confirm", "input", "editor":
			go func() {
				<-s.ready
				s.client.Send(map[string]any{"type": "extension_ui_response", "id": e.ID, "cancelled": true})
			}()
		}
	case "extension_error":
		if e.Error != "" {
			emit(agent.Event{Type: agent.Error, Text: e.Error})
		}
	case "agent_settled":
		s.callStarted = time.Time{}
		s.setRunning(false)
		emit(agent.Event{Type: agent.Settled, Aborted: e.Aborted})
		go func() {
			<-s.ready
			var stats Stats
			if s.client.CallInto(context.Background(), map[string]any{"type": "get_session_stats"}, &stats) == nil {
				window, tokens := stats.apply(0, 0)
				s.emitter.Emit(agent.Event{Type: agent.Usage, Tokens: tokens, Window: window})
			}
		}()
	}
}

// assistantEvents reconciles a message with its authoritative final content.
func assistantEvents(m *Message, segment func(int) string, generating time.Duration) []agent.Event {
	var events []agent.Event
	at := time.Time{}
	if m.Timestamp > 0 {
		at = time.UnixMilli(m.Timestamp)
	}
	for i, b := range m.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				events = append(events, agent.Event{Type: agent.TextDone, Segment: segment(i), Text: b.Text, Time: at})
			}
		case "thinking":
			if b.Thinking != "" {
				events = append(events, agent.Event{Type: agent.ThinkingDone, Segment: segment(i), Text: b.Thinking, Time: at})
			}
		case "toolCall":
			events = append(events, agent.Event{Type: agent.ToolStart, Segment: b.ID, Tool: b.Name, Preview: agent.Preview(b.Arguments), Time: at})
		}
	}
	switch m.StopReason {
	case "error":
		text := m.ErrorMessage
		if strings.TrimSpace(text) == "" {
			text = "error"
		}
		events = append(events, agent.Event{Type: agent.Error, Text: text, Time: at})
	case "aborted":
		events = append(events, agent.Event{Type: agent.Cancelled, Time: at})
	}
	if m.Usage != nil {
		tokens := m.Usage.ContextTokens()
		in := m.Usage.Input + m.Usage.CacheRead + m.Usage.CacheWrite
		out := m.Usage.Output
		if out <= 0 {
			generating = 0
		}
		if tokens > 0 || in > 0 || out > 0 {
			events = append(events, agent.Event{Type: agent.Usage, Tokens: tokens, Input: in, Cached: m.Usage.CacheRead, Output: out, Generating: generating, Time: at})
		}
	}
	return events
}

// History reads the active branch of a saved session as settled events.
func (d *Driver) History(cursor, dir string) ([]agent.Event, error) {
	return readSessionEvents(cursor)
}

// HistoryEvents converts saved messages to events.
func HistoryEvents(messages []Message) []agent.Event {
	var events []agent.Event
	for i := range messages {
		prefix := "h" + strconv.Itoa(i) + "-"
		events = append(events, messageHistoryEvents(&messages[i], func(index int) string { return prefix + strconv.Itoa(index) })...)
	}
	return events
}
