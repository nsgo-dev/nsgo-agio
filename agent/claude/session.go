package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// abortTimeout bounds the wait for an interrupted run's result.
const abortTimeout = 30 * time.Second

// Start launches Claude Code in o.Dir with a new or resumed session. Claude
// accepts a caller-chosen session ID, so the cursor exists before the first
// prompt.
func (d *Driver) Start(o agent.StartOptions, onEvent func(agent.Event), onExit func(error)) (agent.Session, agent.Info, error) {
	s := &session{driver: d, dir: o.Dir, id: o.Cursor, system: o.SystemPrompt, env: o.Env, resume: o.Cursor != "", settings: o.Settings,
		emitter: agent.NewEmitter(onEvent), onExit: onExit}
	if s.id == "" {
		s.id = newSessionID()
	}
	if len(o.Skills) > 0 {
		dir, err := agent.PluginDir(o.Skills)
		if err != nil {
			return nil, agent.Info{}, err
		}
		s.plugin = dir
	}
	if len(o.MCPServers) > 0 {
		config, _ := json.Marshal(map[string]any{"mcpServers": agent.MCPConfig(o.MCPServers)})
		s.mcp = string(config)
	}
	if err := s.launch(); err != nil {
		os.RemoveAll(s.plugin)
		return nil, agent.Info{}, err
	}
	s.emitter.Open()
	return s, agent.Info{Cursor: s.id, Settings: o.Settings}, nil
}

// session is one Claude Code conversation. Changing the reasoning level or
// fast mode relaunches the process on the same session between runs, because
// the CLI takes them only as launch options. Claude Code's stream-json mode
// has no mid-turn steer handshake without breaking result accounting, so
// session leaves agent.Steerer unimplemented and relies on host queueing.
type session struct {
	driver  *Driver
	dir, id string
	// system is appended to Claude Code's system prompt at every launch.
	system string
	// plugin holds the session's skills for every launch; Close removes
	// it.
	plugin string
	// mcp is the --mcp-config JSON given at every launch.
	mcp string
	// env is set over the driver's environment at every launch.
	env     map[string]string
	emitter *agent.Emitter
	onExit  func(error)

	mu       sync.Mutex
	proc     *agent.Process
	resume   bool
	settings agent.Settings
	// launched holds the settings the process started with.
	launched agent.Settings
	running  bool
	aborting bool
	settled  chan struct{}
	closed   bool
	next     int
	stream   streamState
	// background lists the process's unfinished background tasks. Claude
	// Code ends a run while they continue, then starts a new run when one
	// finishes; Agio's run spans both until none remain.
	background []string
	// waiting is set between such a result and the run that resumes it.
	waiting bool
	// prompt is the UUID of the message that began the run until Claude
	// Code starts its turn. Results before then end turns Claude Code began
	// itself for task notifications, such as for the background tasks a
	// resume found unfinished, and do not end the run.
	prompt string
}

// streamState follows the main conversation's messages; it is only used on
// the reader goroutine of the current process.
type streamState struct {
	message     string
	callStarted time.Time
	// blocks counts content blocks per message, because each assistant
	// record carries one block without its index.
	blocks map[string]int
	model  string
	// retrying is set while a failed API request is being retried.
	retrying bool
	// input and output add up what the run's calls reported so far, which its result settles.
	input, cached, output int64
	// compactions counts context compaction steps; compactID is the open one.
	compactions int
	compactID   string
	// Cached segment ID for the current streaming block.
	segMsg string
	segIdx int
	segID  string
}

func (st *streamState) segment(index int) string {
	if st.segID != "" && st.segMsg == st.message && st.segIdx == index {
		return st.segID
	}
	st.segMsg = st.message
	st.segIdx = index
	st.segID = st.message + "-" + strconv.Itoa(index)
	return st.segID
}

func (s *session) args() []string {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--thinking-display", "summarized",
		"--permission-mode", "bypassPermissions", "--dangerously-skip-permissions",
		"--disallowedTools", "AskUserQuestion"}
	if s.settings.Model != "" {
		args = append(args, "--model", s.settings.Model)
	}
	if s.settings.Effort != "" {
		args = append(args, "--effort", s.settings.Effort)
	}
	if settings := s.settingsJSON(); settings != "" {
		args = append(args, "--settings", settings)
	}
	if s.system != "" {
		args = append(args, "--append-system-prompt", s.system)
	}
	if s.plugin != "" {
		args = append(args, "--plugin-dir", s.plugin)
	}
	if s.mcp != "" {
		// Joined, as the option takes several values.
		args = append(args, "--mcp-config="+s.mcp)
	}
	if s.resume {
		return append(args, "--resume", s.id)
	}
	return append(args, "--session-id", s.id)
}

// settingsJSON builds the --settings JSON for a launch, or returns "" when no
// session settings are needed. When NoBuiltinSkills is enabled on the driver,
// it disables Claude Code's built-in bundled skills, cloud-synced claude.ai
// skills and the built-in plugin-authoring skill while preserving user skills,
// user plugins and --plugin-dir host skills. NoAttribution empties each
// attribution instead of setting attribution to false, which older versions
// reject. Fast mode is folded in when selected.
func (s *session) settingsJSON() string {
	cfg := map[string]any{}
	if s.driver != nil && s.driver.NoBuiltinSkills {
		cfg["disableBundledSkills"] = true
		cfg["syncClaudeAiSkills"] = false
		cfg["enabledPlugins"] = map[string]bool{
			"cc-plugin-plugin-authoring@builtin": false,
		}
	}
	if s.driver != nil && s.driver.NoAttribution {
		cfg["attribution"] = map[string]any{"commit": "", "pr": "", "sessionUrl": false}
	}
	if s.settings.Tier == fastTier.ID {
		cfg["fastMode"] = true
	}
	if len(cfg) == 0 {
		return ""
	}
	data, _ := json.Marshal(cfg)
	return string(data)
}

// launch starts a process; the caller holds no lock.
func (s *session) launch() error {
	s.mu.Lock()
	args := s.args()
	s.launched, s.stream = s.settings, streamState{blocks: map[string]int{}}
	s.background, s.waiting, s.prompt = nil, false, ""
	s.mu.Unlock()
	var proc *agent.Process
	ready := make(chan struct{})
	cmd := s.driver.command(s.dir, args...)
	cmd.Env = agent.MergeEnv(cmd.Environ(), s.env)
	proc, err := agent.StartProcess(cmd, func(line []byte) {
		<-ready
		s.handle(proc, line)
	}, func(err error) {
		<-ready
		s.exited(proc, err)
	})
	if err != nil {
		return fmt.Errorf("start claude: %w", err)
	}
	s.mu.Lock()
	s.proc, s.resume = proc, true
	s.mu.Unlock()
	close(ready)
	return nil
}

func (s *session) current(proc *agent.Process) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc == proc
}

func (s *session) exited(proc *agent.Process, err error) {
	s.mu.Lock()
	if s.proc != proc {
		s.mu.Unlock()
		return // replaced by a relaunch
	}
	s.end()
	s.mu.Unlock()
	if s.onExit != nil {
		s.onExit(err)
	}
}

func (s *session) end() {
	if s.running {
		s.running, s.aborting, s.waiting, s.prompt = false, false, false, ""
		close(s.settled)
	}
}

func (s *session) Prompt(ctx context.Context, p agent.Prompt) error {
	s.mu.Lock()
	old := s.proc
	relaunch := !s.running && (old == nil || s.settings.Effort != s.launched.Effort || s.settings.Tier != s.launched.Tier)
	if relaunch {
		s.proc = nil // its exit is not the session's
	}
	s.mu.Unlock()
	if relaunch {
		if old != nil {
			old.Close(3 * time.Second)
		}
		if err := s.launch(); err != nil {
			return err
		}
	}
	content := []map[string]any{{"type": "text", "text": p.Message()}}
	for _, img := range p.Images {
		content = append(content, map[string]any{"type": "image",
			"source": map[string]any{"type": "base64", "media_type": img.MimeType, "data": img.Data}})
	}
	// Claude Code reports the turns of messages carrying a UUID, which must
	// be new, as it skips one it has seen.
	id := newSessionID()
	s.mu.Lock()
	if !s.running {
		s.running, s.settled = true, make(chan struct{})
	}
	proc := s.proc
	s.prompt = id
	s.mu.Unlock()
	if proc == nil {
		return agent.ErrClosed
	}
	s.emitter.Emit(agent.Event{Type: agent.Started})
	err := proc.Send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil, "uuid": id})
	if err != nil {
		s.mu.Lock()
		s.end()
		s.mu.Unlock()
	}
	return err
}

// Abort interrupts the run and waits for its result.
func (s *session) Abort(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	s.aborting = true
	proc, settled, waiting, tasks := s.proc, s.settled, s.waiting, s.background
	s.mu.Unlock()
	if proc == nil {
		return agent.ErrClosed
	}
	// Stopped tasks do not resume the conversation.
	for _, task := range tasks {
		if err := s.control(proc, map[string]any{"subtype": "stop_task", "task_id": task}); err != nil {
			return err
		}
	}
	if waiting {
		// No run is active, so an interrupt would produce no result.
		s.mu.Lock()
		s.end()
		s.mu.Unlock()
		s.emitter.Emit(agent.Event{Type: agent.Settled, Aborted: true})
		return nil
	}
	if err := s.control(proc, map[string]any{"subtype": "interrupt"}); err != nil {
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

// control sends one control request with a new request ID.
func (s *session) control(proc *agent.Process, request map[string]any) error {
	s.mu.Lock()
	s.next++
	id := fmt.Sprintf("%s-%d", agent.Client.Name, s.next)
	s.mu.Unlock()
	return proc.Send(map[string]any{"type": "control_request", "request_id": id, "request": request})
}

// Configure switches models on the live process; a new reasoning level or
// tier applies from the next prompt, which relaunches the process.
func (s *session) Configure(ctx context.Context, settings agent.Settings) error {
	s.mu.Lock()
	changed := settings.Model != s.settings.Model
	s.settings = settings
	proc := s.proc
	s.mu.Unlock()
	if !changed || settings.Model == "" || proc == nil {
		return nil
	}
	return s.control(proc, map[string]any{"subtype": "set_model", "model": settings.Model})
}

func (s *session) Close(grace time.Duration) {
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc != nil {
		proc.Close(grace)
	}
	os.RemoveAll(s.plugin)
}

// record is one stream-json output line.
type record struct {
	Type            string      `json:"type"`
	Subtype         string      `json:"subtype"`
	ParentToolUseID *string     `json:"parent_tool_use_id"`
	IsReplay        bool        `json:"isReplay"`
	Event           streamEvent `json:"event"`
	Message         *apiMessage `json:"message"`
	IsError         bool        `json:"is_error"`
	Result          string      `json:"result"`
	// Usage is a result's: the run's tokens.
	Usage      json.RawMessage `json:"usage"`
	ModelUsage map[string]struct {
		ContextWindow  int64  `json:"contextWindow"`
		CanonicalModel string `json:"canonicalModel"`
	} `json:"modelUsage"`
	Tasks []struct {
		TaskID string `json:"task_id"`
	} `json:"tasks"`
	// Origin is a result's: what began its turn.
	Origin struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	// CommandUUID and State are a command_lifecycle's: a message's turn
	// is queued, started or completed.
	CommandUUID          string           `json:"command_uuid"`
	State                string           `json:"state"`
	Status               string           `json:"status"`
	CompactMetadata      *compactMetadata `json:"compactMetadata"`
	CompactMetadataSnake *compactMetadata `json:"compact_metadata"`
	RequestID            string           `json:"request_id"`
	Request              struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	} `json:"request"`
}

type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		ID    string      `json:"id"`
		Usage usageCounts `json:"usage"`
	} `json:"message"`
	Usage        usageCounts `json:"usage"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

type usageCounts struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

func (u usageCounts) run() (in, cached, out int64) {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens
}

func (u usageCounts) context() int64 {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens
}

type apiMessage struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   json.RawMessage `json:"usage"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (m *apiMessage) blocks() []block {
	if m == nil {
		return nil
	}
	switch firstJSONByte(m.Content) {
	case '[':
		var blocks []block
		if json.Unmarshal(m.Content, &blocks) == nil {
			return blocks
		}
	case '"':
		var text string
		if json.Unmarshal(m.Content, &text) == nil && text != "" {
			return []block{{Type: "text", Text: text}}
		}
	}
	return nil
}

func (s *session) handle(proc *agent.Process, line []byte) {
	var r record
	if json.Unmarshal(line, &r) != nil || !s.current(proc) {
		return
	}
	emit := s.emitter.Emit
	st := &s.stream
	// Subagents run in their own context; their steps stay out of the
	// main conversation.
	if r.ParentToolUseID != nil && *r.ParentToolUseID != "" {
		return
	}
	switch r.Type {
	case "stream_event":
		e := &r.Event
		switch e.Type {
		case "message_start":
			st.message = e.Message.ID
			st.segID = ""
			st.callStarted = time.Now()
			if in, cached, _ := e.Message.Usage.run(); in > 0 {
				st.input += in
				st.cached += cached
				emit(agent.Event{Type: agent.Usage, Input: in, Cached: cached})
			}
			s.mu.Lock()
			s.waiting = false
			s.mu.Unlock()
			if st.retrying {
				st.retrying = false
				emit(agent.Event{Type: agent.Error})
			}
		case "message_delta":
			// A call's output is reported as it ends, so the turn shows it live instead of after the run; Generating spans from message_start so hidden thinking and tool JSON are timed too.
			if _, _, out := e.Usage.run(); out > 0 {
				var generating time.Duration
				if !st.callStarted.IsZero() {
					generating = time.Since(st.callStarted)
					st.callStarted = time.Time{}
				}
				st.output += out
				emit(agent.Event{Type: agent.Usage, Output: out, Generating: generating})
			}
		case "content_block_start":
			if e.ContentBlock.Type == "tool_use" {
				emit(agent.Event{Type: agent.ToolStart, Segment: e.ContentBlock.ID, Tool: toolName(e.ContentBlock.Name)})
			}
		case "content_block_delta":
			switch {
			case e.Delta.Type == "text_delta" && e.Delta.Text != "":
				emit(agent.Event{Type: agent.TextDelta, Segment: st.segment(e.Index), Text: e.Delta.Text})
			case e.Delta.Type == "thinking_delta" && e.Delta.Thinking != "":
				emit(agent.Event{Type: agent.ThinkingDelta, Segment: st.segment(e.Index), Text: e.Delta.Thinking})
			case e.Delta.Type == "input_json_delta" && e.Delta.PartialJSON != "":
				emit(agent.Event{Type: agent.StreamDelta, Text: e.Delta.PartialJSON})
			}
		}
	case "assistant":
		m := r.Message
		if m == nil {
			return
		}
		st.model = m.Model
		for _, b := range m.blocks() {
			index := st.blocks[m.ID]
			st.blocks[m.ID] = index + 1
			if ev, ok := blockEvent(b, m.ID+"-"+strconv.Itoa(index), time.Time{}); ok {
				emit(ev)
			}
		}
		if n := usageTokens(m.Usage); n > 0 {
			emit(agent.Event{Type: agent.Usage, Tokens: n})
		}
	case "user":
		if r.IsReplay {
			return
		}
		for _, b := range r.Message.blocks() {
			if b.Type == "tool_result" {
				emit(agent.Event{Type: agent.ToolEnd, Segment: b.ToolUseID, Text: resultText(b.Content), Failed: b.IsError})
			}
		}
	case "system":
		switch r.Subtype {
		case "api_retry":
			// Claude Code retries failed requests for minutes, such as without
			// a network; the failure is shown while the run keeps going.
			var retry apiRetry
			if json.Unmarshal(line, &retry) == nil {
				st.retrying = true
				emit(agent.Event{Type: agent.Error, Text: retry.text()})
			}
		case "background_tasks_changed":
			var tasks []string
			for _, task := range r.Tasks {
				tasks = append(tasks, task.TaskID)
			}
			s.mu.Lock()
			s.background = tasks
			s.mu.Unlock()
		case "status":
			if firstNonEmpty(r.Status, r.State) == "compacting" && st.compactID == "" {
				st.compactions++
				st.compactID = fmt.Sprintf("compact-%d", st.compactions)
				emit(agent.Event{Type: agent.ToolStart, Segment: st.compactID, Tool: "compact", Preview: "context"})
			}
		case "compact_boundary":
			pre, post := compactTokens(r.CompactMetadata, r.CompactMetadataSnake)
			id := st.compactID
			if id == "" {
				st.compactions++
				id = fmt.Sprintf("compact-%d", st.compactions)
				emit(agent.Event{Type: agent.ToolStart, Segment: id, Tool: "compact", Preview: "context"})
			}
			st.compactID = ""
			emit(agent.Event{Type: agent.ToolEnd, Segment: id, Tool: "compact", Text: compactOutput(pre, post)})
			if post > 0 {
				emit(agent.Event{Type: agent.Usage, Tokens: post})
			}
		}
	case "control_request":
		s.answer(proc, r)
	case "command_lifecycle":
		if r.State != "queued" {
			s.mu.Lock()
			if r.CommandUUID == s.prompt {
				s.prompt = ""
			}
			s.mu.Unlock()
		}
	case "result":
		s.mu.Lock()
		// A result after Abort settled a waiting run belongs to no run.
		if !s.running {
			s.mu.Unlock()
			return
		}
		aborted := s.aborting
		// Claude Code ran a task notification it queued before the prompt.
		early := !aborted && s.prompt != "" && r.Origin.Kind == "task-notification"
		if !early {
			// The prompt's turn ended, whether or not Claude Code reported it starting.
			s.waiting, s.prompt = !aborted && len(s.background) > 0, ""
		}
		waiting := s.waiting || early
		s.mu.Unlock()
		if r.IsError && !aborted && !early {
			emit(agent.Event{Type: agent.Error, Text: firstNonEmpty(r.Result, r.Subtype, "error")})
		}
		var window int64
		for name, u := range r.ModelUsage {
			if name == st.model || u.CanonicalModel == st.model {
				window = u.ContextWindow
				break
			}
			window = max(window, u.ContextWindow)
		}
		// The result's totals are authoritative; the turn already has what each call reported.
		in, cached, out := runTokens(r.Usage)
		if in > 0 || out > 0 {
			in, cached, out = in-st.input, cached-st.cached, out-st.output
		}
		st.input, st.cached, st.output, st.callStarted = 0, 0, 0, time.Time{}
		if window > 0 || in != 0 || out != 0 {
			emit(agent.Event{Type: agent.Usage, Window: window, Input: in, Cached: cached, Output: out})
		}
		if waiting {
			return
		}
		st.compactID = ""
		emit(agent.Event{Type: agent.Settled, Aborted: aborted})
		s.mu.Lock()
		s.end()
		s.mu.Unlock()
	}
}

type compactMetadata struct {
	PreTokens       int64 `json:"preTokens"`
	PostTokens      int64 `json:"postTokens"`
	PreTokensSnake  int64 `json:"pre_tokens"`
	PostTokensSnake int64 `json:"post_tokens"`
}

func compactTokens(a, b *compactMetadata) (pre, post int64) {
	for _, m := range []*compactMetadata{a, b} {
		if m != nil {
			pre = max(pre, m.PreTokens, m.PreTokensSnake)
			post = max(post, m.PostTokens, m.PostTokensSnake)
		}
	}
	return pre, post
}

func compactOutput(pre, post int64) string {
	if pre > 0 && post > 0 {
		return fmt.Sprintf("%d → %d tokens", pre, post)
	}
	return ""
}

// apiRetry is a system record announcing a retried API request.
type apiRetry struct {
	Attempt     int    `json:"attempt"`
	MaxRetries  int    `json:"max_retries"`
	ErrorStatus int    `json:"error_status"`
	Error       string `json:"error"`
}

// text explains the failure. A request without an HTTP status never reached
// the API.
func (r apiRetry) text() string {
	cause := r.Error
	switch {
	case r.ErrorStatus > 0 && (cause == "" || cause == "unknown"):
		cause = fmt.Sprintf("HTTP %d", r.ErrorStatus)
	case r.ErrorStatus > 0:
		cause = fmt.Sprintf("HTTP %d %s", r.ErrorStatus, cause)
	case cause == "" || cause == "unknown":
		cause = "connection error"
	}
	if r.MaxRetries > 0 {
		return fmt.Sprintf("API request failed (%s), retrying %d/%d", cause, r.Attempt, r.MaxRetries)
	}
	return fmt.Sprintf("API request failed (%s), retrying", cause)
}

// answer approves tool use, which bypassed permissions rarely ask for, and
// declines questions because Agio has no UI to answer them.
func (s *session) answer(proc *agent.Process, r record) {
	if r.Request.Subtype != "can_use_tool" {
		return
	}
	decision := map[string]any{"behavior": "allow", "updatedInput": r.Request.Input}
	if r.Request.ToolName == "AskUserQuestion" {
		decision = map[string]any{"behavior": "deny", "message": agent.Client.Title + " cannot ask the user questions. Continue with your best judgment."}
	}
	go proc.Send(map[string]any{"type": "control_response",
		"response": map[string]any{"subtype": "success", "request_id": r.RequestID, "response": decision}})
}

// blockEvent converts a completed assistant content block.
func blockEvent(b block, segment string, at time.Time) (agent.Event, bool) {
	switch b.Type {
	case "text":
		if b.Text != "" {
			return agent.Event{Type: agent.TextDone, Segment: segment, Text: b.Text, Time: at}, true
		}
	case "thinking":
		if strings.TrimSpace(b.Thinking) != "" {
			return agent.Event{Type: agent.ThinkingDone, Segment: segment, Text: b.Thinking, Time: at}, true
		}
	case "tool_use":
		return agent.Event{Type: agent.ToolStart, Segment: b.ID, Tool: toolName(b.Name), Preview: agent.Preview(b.Input), Time: at}, true
	}
	return agent.Event{}, false
}

// interrupted is the text Claude Code records when the user stops a run.
const interrupted = "[Request interrupted by user"

// History reads the session's active branch from Claude Code's saved
// transcript.
func (d *Driver) History(cursor, dir string) ([]agent.Event, error) {
	if cursor == "" {
		return nil, errors.New("claude session is unknown")
	}
	matches, _ := filepath.Glob(filepath.Join(d.projectsDir(), "*", cursor+".jsonl"))
	if len(matches) == 0 {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(matches[0])
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return historyEvents(f)
}

var historyReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(nil, 64*1024) },
}

func readHistoryLine(br *bufio.Reader, overflow *bytes.Buffer) ([]byte, error) {
	frag, err := br.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return frag, err
	}
	overflow.Reset()
	overflow.Write(frag)
	for err == bufio.ErrBufferFull {
		frag, err = br.ReadSlice('\n')
		overflow.Write(frag)
	}
	return overflow.Bytes(), err
}

type previewField string

func (p *previewField) UnmarshalJSON(data []byte) error {
	*p = previewField(agent.Preview(data))
	return nil
}

type historyResultContent string

func (c *historyResultContent) UnmarshalJSON(data []byte) error {
	switch firstJSONByte(data) {
	case '"':
		var text string
		if json.Unmarshal(data, &text) == nil {
			*c = historyResultContent(text)
			return nil
		}
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(data, &blocks) == nil {
			var first string
			var b strings.Builder
			count := 0
			for _, blk := range blocks {
				if blk.Type == "text" && blk.Text != "" {
					switch count {
					case 0:
						first = blk.Text
					case 1:
						b.WriteString(first)
						b.WriteByte('\n')
						b.WriteString(blk.Text)
					default:
						b.WriteByte('\n')
						b.WriteString(blk.Text)
					}
					count++
				}
			}
			if count == 1 {
				*c = historyResultContent(first)
			} else if count > 1 {
				*c = historyResultContent(b.String())
			} else {
				*c = ""
			}
			return nil
		}
	}
	*c = ""
	return nil
}

type historyBlock struct {
	Type      string               `json:"type"`
	ID        string               `json:"id"`
	Name      string               `json:"name"`
	Text      string               `json:"text"`
	Thinking  string               `json:"thinking"`
	Input     previewField         `json:"input"`
	ToolUseID string               `json:"tool_use_id"`
	Content   historyResultContent `json:"content"`
	IsError   bool                 `json:"is_error"`
}

type historyContent struct {
	text   string
	blocks []historyBlock
}

func (c *historyContent) UnmarshalJSON(data []byte) error {
	switch firstJSONByte(data) {
	case '[':
		c.text = ""
		clear(c.blocks)
		c.blocks = c.blocks[:0]
		if json.Unmarshal(data, &c.blocks) != nil {
			clear(c.blocks)
			c.blocks = c.blocks[:0]
		}
		return nil
	case '"':
		clear(c.blocks)
		c.blocks = c.blocks[:0]
		var text string
		if json.Unmarshal(data, &text) == nil {
			c.text = text
		} else {
			c.text = ""
		}
		return nil
	default:
		c.text = ""
		clear(c.blocks)
		c.blocks = c.blocks[:0]
		return nil
	}
}

type historyUsage struct {
	usageCounts
	Iterations []usageCounts `json:"iterations"`
}

func (u *historyUsage) tokens() int64 {
	call := u.usageCounts
	if n := len(u.Iterations); n > 0 {
		call = u.Iterations[n-1]
	}
	return call.context()
}

type rfc3339Time time.Time

func (t *rfc3339Time) UnmarshalJSON(data []byte) error {
	if len(data) == 4 && string(data) == "null" {
		*t = rfc3339Time{}
		return nil
	}
	if ts, ok := parseFastRFC3339UTC(data); ok {
		*t = rfc3339Time(ts)
		return nil
	}
	return (*time.Time)(t).UnmarshalJSON(data)
}

func parseFastRFC3339UTC(b []byte) (time.Time, bool) {
	// Fast path for quoted UTC timestamps: "2026-06-01T10:00:00Z" or with fractional seconds.
	n := len(b)
	if n < 22 || b[0] != '"' || b[n-1] != '"' || b[n-2] != 'Z' ||
		b[5] != '-' || b[8] != '-' || b[11] != 'T' || b[14] != ':' || b[17] != ':' {
		return time.Time{}, false
	}
	y, ok1 := parseDigits(b[1:5])
	mo, ok2 := parseDigits(b[6:8])
	d, ok3 := parseDigits(b[9:11])
	h, ok4 := parseDigits(b[12:14])
	mi, ok5 := parseDigits(b[15:17])
	s, ok6 := parseDigits(b[18:20])
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) || mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 59 {
		return time.Time{}, false
	}
	nsec := 0
	if n > 22 {
		if b[20] != '.' || n-2-21 > 9 || n-2-21 == 0 {
			return time.Time{}, false
		}
		scale := 100_000_000
		for _, c := range b[21 : n-2] {
			if c < '0' || c > '9' {
				return time.Time{}, false
			}
			nsec += int(c-'0') * scale
			scale /= 10
		}
	}
	return time.Date(y, time.Month(mo), d, h, mi, s, nsec, time.UTC), true
}

func parseDigits(b []byte) (int, bool) {
	v := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

func historyEvents(f *os.File) ([]agent.Event, error) {
	type historyMessage struct {
		Content historyContent `json:"content"`
		Usage   historyUsage   `json:"usage"`
	}
	type entry struct {
		Type                 string           `json:"type"`
		Subtype              string           `json:"subtype"`
		UUID                 string           `json:"uuid"`
		ParentUUID           string           `json:"parentUuid"`
		LogicalParentUUID    string           `json:"logicalParentUuid"`
		IsSidechain          bool             `json:"isSidechain"`
		IsMeta               bool             `json:"isMeta"`
		Timestamp            rfc3339Time      `json:"timestamp"`
		Message              historyMessage   `json:"message"`
		CompactMetadata      *compactMetadata `json:"compactMetadata"`
		CompactMetadataSnake *compactMetadata `json:"compact_metadata"`
		Origin               struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	}
	type historyNode struct {
		parent  string
		evStart int
		evLen   int
		visited bool
	}

	br := historyReaderPool.Get().(*bufio.Reader)
	br.Reset(f)
	defer func() {
		br.Reset(nil)
		historyReaderPool.Put(br)
	}()

	var overflow bytes.Buffer
	nodes := make([]historyNode, 0, 128)
	byID := make(map[string]int, 128)
	allEvents := make([]agent.Event, 0, 256)
	leaf := ""

	var e entry
	var textBuf strings.Builder
	for {
		line, err := readHistoryLine(br, &overflow)
		if line = bytes.TrimSpace(line); len(line) > 0 {
			clear(e.Message.Content.blocks)
			savedBlocks := e.Message.Content.blocks[:0]
			clear(e.Message.Usage.Iterations)
			savedIters := e.Message.Usage.Iterations[:0]
			e = entry{}
			e.Message.Content.blocks = savedBlocks
			e.Message.Usage.Iterations = savedIters
			if json.Unmarshal(line, &e) == nil && e.UUID != "" && !e.IsSidechain {
				node := historyNode{evStart: len(allEvents)}
				if e.ParentUUID != "" {
					node.parent = e.ParentUUID
				} else if e.LogicalParentUUID != "" {
					node.parent = e.LogicalParentUUID
				}
				at := time.Time(e.Timestamp)
				switch {
				// A background task's notification resumes the run that started it.
				case e.Type == "user" && !e.IsMeta && e.Origin.Kind != "task-notification":
					text := e.Message.Content.text
					if len(e.Message.Content.blocks) > 0 {
						firstText := ""
						textCount := 0
						textBuf.Reset()
						for i := range e.Message.Content.blocks {
							b := &e.Message.Content.blocks[i]
							switch b.Type {
							case "tool_result":
								allEvents = append(allEvents, agent.Event{
									Type:    agent.ToolEnd,
									Segment: b.ToolUseID,
									Text:    transcript.BoundOutput(string(b.Content)),
									Failed:  b.IsError,
									Time:    at,
								})
							case "text":
								switch textCount {
								case 0:
									firstText = b.Text
								case 1:
									textBuf.WriteString(firstText)
									textBuf.WriteByte('\n')
									textBuf.WriteString(b.Text)
								default:
									textBuf.WriteByte('\n')
									textBuf.WriteString(b.Text)
								}
								textCount++
							}
						}
						if textCount == 1 {
							text = firstText
						} else if textCount > 1 {
							text = textBuf.String()
						}
					}
					switch {
					case strings.HasPrefix(text, interrupted):
						allEvents = append(allEvents, agent.Event{Type: agent.Cancelled, Time: at})
					case strings.TrimSpace(text) != "":
						allEvents = append(allEvents, agent.Event{Type: agent.UserMessage, Text: text, Time: at})
					}
				case e.Type == "assistant":
					if len(e.Message.Content.blocks) > 0 {
						for j := range e.Message.Content.blocks {
							b := &e.Message.Content.blocks[j]
							switch b.Type {
							case "text":
								if b.Text != "" {
									allEvents = append(allEvents, agent.Event{Type: agent.TextDone, Segment: e.UUID + "-" + strconv.Itoa(j), Text: b.Text, Time: at})
								}
							case "thinking":
								if strings.TrimSpace(b.Thinking) != "" {
									allEvents = append(allEvents, agent.Event{Type: agent.ThinkingDone, Segment: e.UUID + "-" + strconv.Itoa(j), Text: b.Thinking, Time: at})
								}
							case "tool_use":
								allEvents = append(allEvents, agent.Event{Type: agent.ToolStart, Segment: b.ID, Tool: toolName(b.Name), Preview: string(b.Input), Time: at})
							}
						}
					} else if e.Message.Content.text != "" {
						allEvents = append(allEvents, agent.Event{Type: agent.TextDone, Segment: e.UUID + "-0", Text: e.Message.Content.text, Time: at})
					}
					if n := e.Message.Usage.tokens(); n > 0 {
						allEvents = append(allEvents, agent.Event{Type: agent.Usage, Tokens: n, Time: at})
					}
				case e.Type == "system" && e.Subtype == "compact_boundary":
					pre, post := compactTokens(e.CompactMetadata, e.CompactMetadataSnake)
					seg := "compact-" + e.UUID
					allEvents = append(allEvents,
						agent.Event{Type: agent.ToolStart, Segment: seg, Tool: "compact", Preview: "context", Time: at},
						agent.Event{Type: agent.ToolEnd, Segment: seg, Tool: "compact", Text: compactOutput(pre, post), Time: at},
					)
					if post > 0 {
						allEvents = append(allEvents, agent.Event{Type: agent.Usage, Tokens: post, Time: at})
					}
				}
				node.evLen = len(allEvents) - node.evStart
				byID[e.UUID] = len(nodes)
				nodes = append(nodes, node)
				leaf = e.UUID
			}
		}
		if overflow.Cap() > 256<<10 {
			overflow = bytes.Buffer{}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	chain := make([]int, 0, len(nodes))
	totalEvents := 0
	for id := leaf; id != ""; {
		idx, ok := byID[id]
		if !ok || nodes[idx].visited {
			break
		}
		nodes[idx].visited = true
		if nodes[idx].evLen > 0 {
			chain = append(chain, idx)
			totalEvents += nodes[idx].evLen
		}
		id = nodes[idx].parent
	}
	if totalEvents == 0 {
		return nil, nil
	}
	events := make([]agent.Event, 0, totalEvents)
	for i := len(chain) - 1; i >= 0; i-- {
		n := nodes[chain[i]]
		events = append(events, allEvents[n.evStart:n.evStart+n.evLen]...)
	}
	return events, nil
}
