// Package agent defines the tool-neutral surface for running coding agents:
// catalogs of models, sessions in a directory and the events they report.
// pi, Codex and Claude Code implement Driver in their own packages; the CLIs
// speaking the Agent Client Protocol run through package acp. Nothing here depends on UI code; callers deliver events to
// their own thread.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ClientInfo is how the application introduces itself to agents that ask,
// and names its own requests in their protocols.
type ClientInfo struct {
	// Name is a short identifier, such as "agio"; Title the product name.
	Name, Title, Version string
}

// Client is the application's identity; set it once before starting
// drivers.
var Client = ClientInfo{Name: "agio", Title: "Agio", Version: "1"}

// Tool identifies an agent CLI.
type Tool string

const (
	Builtin     Tool = "builtin"
	Pi          Tool = "pi"
	Codex       Tool = "codex"
	Claude      Tool = "claude"
	OpenCode    Tool = "opencode"
	Grok        Tool = "grok"
	Antigravity Tool = "antigravity"
	Kiro        Tool = "kiro"
	Muse        Tool = "muse"
	Fx          Tool = "fx"
	CodeBuddy   Tool = "codebuddy"
)

// Tools lists the supported tools in presentation order.
var Tools = []Tool{Builtin, Pi, Codex, Claude, OpenCode, Grok, Antigravity, Kiro, Muse, Fx, CodeBuddy}

var names = map[Tool]string{
	Codex: "Codex", Claude: "Claude Code", OpenCode: "OpenCode", Grok: "Grok Build",
	Antigravity: "Antigravity", Kiro: "Kiro", Muse: "Muse Code", Fx: "fx", CodeBuddy: "CodeBuddy Code",
}

// retired are tools no longer supported, kept so that conversations saved
// with them are still named and not mistaken for pi's.
var retired = map[Tool]string{"cursor": "Cursor"}

// Name is the product name shown in the interface.
func (t Tool) Name() string {
	if t == Builtin {
		if Client.Title != "" {
			return Client.Title
		}
		return "Built-in"
	}
	if name, ok := names[t]; ok {
		return name
	}
	if name, ok := retired[t]; ok {
		return name
	}
	return "pi"
}

// Retired reports whether t was supported once but no longer is.
func (t Tool) Retired() bool {
	_, ok := retired[t]
	return ok
}

// Model is one selectable model of a tool.
type Model struct {
	Tool Tool
	// ID is the tool's own identifier: provider/id for pi, the model or
	// alias for other tools.
	ID string
	// Name is the specific display name; Provider groups pi's models; Detail
	// is the concrete model behind an alias or a short description.
	Name, Provider, Detail string
	// Efforts are the accepted reasoning levels, empty when the model has
	// no choice; DefaultEffort is the tool's default among them.
	Efforts       []string
	DefaultEffort string
	// Tiers are the optional service tiers besides standard processing.
	Tiers         []Tier
	ContextWindow int64
	Images        bool
	Default       bool
}

// Tier is a service tier, such as Codex's priority processing.
type Tier struct {
	ID, Name, Description string
}

// Key identifies a model across tools. pi keys stay provider/id, as stored
// before other tools were supported; other tools prefix their name.
func (m Model) Key() string { return Key(m.Tool, m.ID) }

// Key builds a model key from a tool and its model ID.
func Key(tool Tool, id string) string {
	if tool == Pi || tool == "" {
		return id
	}
	return string(tool) + ":" + id
}

// ParseKey splits a model key. Keys without a known or retired tool prefix
// are pi's.
func ParseKey(key string) (Tool, string) {
	if prefix, id, ok := strings.Cut(key, ":"); ok {
		switch t := Tool(prefix); t {
		case Builtin, Pi, Codex, Claude, OpenCode, Grok, Antigravity, Kiro, Muse, Fx, CodeBuddy:
			return t, id
		default:
			if t.Retired() {
				return t, id
			}
		}
	}
	return Pi, key
}

// ThinkingOff reports whether level turns thinking off: "off" in pi and
// "none" in Codex. Agio does not offer either.
func ThinkingOff(level string) bool {
	return level == "off" || level == "none"
}

// HasEffort reports whether level is one of the model's levels.
func (m Model) HasEffort(level string) bool {
	for _, l := range m.Efforts {
		if l == level {
			return true
		}
	}
	return false
}

// HasTier reports whether id is standard ("") or one of the model's tiers.
func (m Model) HasTier(id string) bool {
	if id == "" {
		return true
	}
	for _, t := range m.Tiers {
		if t.ID == id {
			return true
		}
	}
	return false
}

// Catalog is a tool's models and its configured defaults.
type Catalog struct {
	Models []Model
	// Model is the default model's ID; Effort its default level.
	Model, Effort string
}

// Settings choose a session's model (the tool's own ID), reasoning level and
// service tier ("" is standard).
type Settings struct {
	Model, Effort, Tier string
}

// Image is inline image content for a prompt.
type Image struct {
	Path, Data, MimeType string
}

// Prompt is one user message. Images go inline only to models accepting
// them; Paths are referenced by path.
type Prompt struct {
	Text   string
	Images []Image
	Paths  []string
}

// Message returns the text with referenced paths appended.
func (p Prompt) Message() string {
	if len(p.Paths) == 0 {
		return p.Text
	}
	return p.Text + "\n\nAttached files:\n- " + strings.Join(p.Paths, "\n- ")
}

// StartOptions start a session in Dir, resuming Cursor when set. Title names
// a new session where the tool supports it. SystemPrompt is appended to the
// tool's own system prompt, given again whenever the session is resumed.
// Skills are skill directories, each holding SKILL.md, offered beside the
// tool's own for this session only, as are MCPServers, which drivers have
// checked. Env, checked by CheckEnv, is set over the driver's environment
// for the agent and the commands it runs.
type StartOptions struct {
	Dir, Cursor, Title string
	SystemPrompt       string
	Skills             []string
	MCPServers         []MCPServer
	Env                map[string]string
	Settings           Settings
}

// Info describes a started session. Cursor resumes it after a restart;
// Settings are the effective ones, which may differ from those requested.
type Info struct {
	Cursor        string
	Settings      Settings
	ContextWindow int64
	ContextTokens int64
}

// Driver runs one tool. Methods may block and are called off the UI thread.
type Driver interface {
	Tool() Tool
	// Catalog reads models and defaults without starting a conversation.
	Catalog(ctx context.Context, dir string) (Catalog, error)
	// Start launches a session. Events and exit are reported in order, and
	// may be reported before Start returns, so callbacks must not wait for it.
	Start(o StartOptions, onEvent func(Event), onExit func(error)) (Session, Info, error)
	// History reads a saved conversation as settled events: each turn
	// starts with UserMessage, and events carry their time when known.
	History(cursor, dir string) ([]Event, error)
}

// Session is one live conversation process.
type Session interface {
	// Prompt sends a message and returns once the tool accepted it.
	Prompt(ctx context.Context, p Prompt) error
	// Abort stops the current run and returns after its Settled event was
	// reported, so a following prompt never receives it.
	Abort(ctx context.Context) error
	// Configure applies settings to later runs.
	Configure(ctx context.Context, s Settings) error
	// Close asks the process to exit, terminating it after grace. It never
	// signals other processes.
	Close(grace time.Duration)
}

// ErrSteerUnsupported reports that a session cannot inject a mid-turn steer
// right now, such as when its CLI does not support steering or no active run
// can accept it. Callers fall back to queueing the prompt.
var ErrSteerUnsupported = errors.New("mid-turn steering is not supported")

// Steerer is optionally implemented by a Session that can inject a user
// message into an active run without aborting in-flight work. When the agent
// takes the steered prompt up, it reports a UserMessage event for it.
// Returning an error wrapping ErrSteerUnsupported asks the caller to fall
// back to queueing the prompt until the current run settles.
type Steerer interface {
	Steer(ctx context.Context, p Prompt) error
}

// EventType is the kind of an Event.
type EventType int

const (
	// Started reports that the agent began working.
	Started EventType = iota
	// UserMessage is a prompt; live, only those the agent started itself.
	UserMessage
	// TextDelta appends Text to the assistant text segment; TextDone
	// replaces it with its final content.
	TextDelta
	TextDone
	// ThinkingDelta and ThinkingDone do the same for reasoning.
	ThinkingDelta
	ThinkingDone
	// ToolStart names a tool call with an identifying Preview; ToolOutput
	// replaces its output so far; ToolEnd settles it, with output when
	// Text is set and Failed on error.
	ToolStart
	ToolOutput
	ToolEnd
	// Usage reports context tokens and window; zero values are unknown.
	Usage
	// Title renames the conversation.
	Title
	// Error explains a failure of the current run; an empty Text clears an
	// earlier one after a successful retry.
	Error
	// Cancelled marks the current run as stopped by the user.
	Cancelled
	// Settled ends the current run; Aborted when it was stopped.
	Settled
	// StreamDelta carries model output streamed outside a text or thinking
	// segment, such as tool-call arguments.
	StreamDelta
)

var eventNames = [...]string{"started", "user_message", "text_delta", "text_done", "thinking_delta", "thinking_done",
	"tool_start", "tool_output", "tool_end", "usage", "title", "error", "cancelled", "settled", "stream_delta"}

// String names the event type in snake case, as exports record it.
func (t EventType) String() string {
	if t >= 0 && int(t) < len(eventNames) {
		return eventNames[t]
	}
	return fmt.Sprintf("event(%d)", int(t))
}

// Event is one change reported by a session or read from history.
type Event struct {
	Type EventType
	// Segment identifies the text, thinking or tool step within a run.
	Segment string
	Text    string
	Tool    string
	Preview string
	Failed  bool
	Aborted bool
	Tokens  int64
	Window  int64
	// Input and Output are the tokens the model calls a Usage event reports read, cached input included, and wrote; they add up over a turn. Cached is the part of Input that came from a prompt cache, as far as the agent tells. Generating is how long the model took to write Output, from its first output token, and zero where the agent cannot tell; waiting for the call, such as in a queue or for the prompt to be read, is not part of it.
	Input, Output int64
	Cached        int64
	Generating    time.Duration
	// Cost is what the model calls since the last Usage event cost in USD, calls included that count no tokens here, such as one that summarized the conversation; it adds up over a turn. Unpriced says that the price of some of them is not known, which Cost then leaves out. Only the built-in agent tells either.
	Cost     float64
	Unpriced bool
	Time     time.Time
}

// LookPath finds an executable on env's PATH, honoring PATHEXT on Windows.
// There a symbolic link is returned as its target: a server started over SSH
// can neither stat nor start through links a user created, such as WinGet's
// Links\bun.exe, yet resolves them.
func LookPath(name string, env []string) string {
	extensions := []string{""}
	if runtime.GOOS == "windows" {
		extensions = nil
		if filepath.Ext(name) != "" {
			extensions = append(extensions, "")
		}
		pathext := EnvValue(env, "PATHEXT")
		if pathext == "" {
			pathext = ".COM;.EXE;.BAT;.CMD"
		}
		for _, ext := range strings.Split(pathext, ";") {
			if strings.HasPrefix(ext, ".") {
				extensions = append(extensions, strings.ToLower(ext))
			}
		}
	}
	for _, dir := range filepath.SplitList(EnvValue(env, "PATH")) {
		if dir == "" {
			continue
		}
		for _, ext := range extensions {
			if path := linkTarget(filepath.Join(dir, name+ext)); IsExecutable(path) {
				return path
			}
		}
	}
	return ""
}

func linkTarget(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return path
	}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	return path
}

// IsExecutable reports whether path is an executable file.
func IsExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && (runtime.GOOS == "windows" || info.Mode()&0111 != 0)
}

// EnvValue returns the last value of key in env, case-insensitively on Windows.
func EnvValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && (k == key || runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			return v
		}
	}
	return ""
}

// FirstLine returns the first line of s, marking omitted lines with " …".
func FirstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i]) + " …"
	}
	return s
}

// Preview picks the argument that identifies a tool call.
func Preview(raw json.RawMessage) string {
	n := len(raw)
	i := skipJSONSpace(raw, 0)
	if i >= n || raw[i] != '{' {
		return ""
	}
	i = skipJSONSpace(raw, i+1)
	if i >= n {
		return ""
	}
	var vals [8][]byte
	var hasEsc [8]bool
	var hasAny bool
	if raw[i] != '}' {
		for {
			if i >= n || raw[i] != '"' {
				return ""
			}
			keyStart := i
			keyEnd, keyEsc, ok := scanJSONString(raw, i)
			if !ok {
				return ""
			}
			i = skipJSONSpace(raw, keyEnd)
			if i >= n || raw[i] != ':' {
				return ""
			}
			i = skipJSONSpace(raw, i+1)
			valStart := i
			var valEnd int
			var valEsc bool
			if i < n && raw[i] == '"' {
				valEnd, valEsc, ok = scanJSONString(raw, i)
			} else {
				valEnd, ok = skipJSONValue(raw, i, 0)
			}
			if !ok {
				return ""
			}
			if prio := previewKeyPriority(raw[keyStart:keyEnd], keyEsc); prio >= 0 {
				vals[prio] = raw[valStart:valEnd]
				hasEsc[prio] = valEsc
				hasAny = true
			}
			i = skipJSONSpace(raw, valEnd)
			if i >= n {
				return ""
			}
			if raw[i] == ',' {
				i = skipJSONSpace(raw, i+1)
				continue
			}
			if raw[i] == '}' {
				break
			}
			return ""
		}
	}
	i = skipJSONSpace(raw, i+1)
	if i != n || !hasAny {
		return ""
	}
	for p, f := range vals {
		if len(f) <= 2 || f[0] != '"' {
			continue
		}
		var v string
		if hasEsc[p] {
			if json.Unmarshal(f, &v) != nil || v == "" {
				continue
			}
		} else {
			v = string(f[1 : len(f)-1])
		}
		return FirstLine(v)
	}
	return ""
}

func previewKeyPriority(rawKey []byte, escaped bool) int {
	var k []byte
	if escaped {
		var s string
		if json.Unmarshal(rawKey, &s) != nil {
			return -1
		}
		k = []byte(s)
	} else {
		k = rawKey[1 : len(rawKey)-1]
	}
	switch len(k) {
	case 3:
		if equalFoldASCII(k, "cmd") {
			return 1
		}
		if equalFoldASCII(k, "url") {
			return 6
		}
	case 4:
		if equalFoldASCII(k, "path") {
			return 2
		}
	case 5:
		if equalFoldASCII(k, "query") {
			return 5
		}
	case 7:
		if equalFoldASCII(k, "command") {
			return 0
		}
		if equalFoldASCII(k, "pattern") {
			return 4
		}
	case 9:
		if equalFoldASCII(k, "file_path") {
			return 3
		}
	case 11:
		if equalFoldASCII(k, "description") {
			return 7
		}
	}
	return -1
}

func equalFoldASCII(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := range b {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONString(b []byte, i int) (end int, escaped bool, ok bool) {
	n := len(b)
	if i >= n || b[i] != '"' {
		return 0, false, false
	}
	i++
	for i < n {
		c := b[i]
		if c == '"' {
			return i + 1, escaped, true
		}
		if c == '\\' {
			escaped = true
			i += 2
			if i > n {
				return 0, false, false
			}
			continue
		}
		if c < 0x20 {
			return 0, false, false
		}
		i++
	}
	return 0, false, false
}

func skipJSONValue(b []byte, i, depth int) (int, bool) {
	if depth > 10000 {
		return 0, false
	}
	n := len(b)
	i = skipJSONSpace(b, i)
	if i >= n {
		return 0, false
	}
	switch b[i] {
	case '"':
		end, _, ok := scanJSONString(b, i)
		return end, ok
	case '{':
		i = skipJSONSpace(b, i+1)
		if i < n && b[i] == '}' {
			return i + 1, true
		}
		for {
			end, _, ok := scanJSONString(b, i)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, end)
			if i >= n || b[i] != ':' {
				return 0, false
			}
			i, ok = skipJSONValue(b, i+1, depth+1)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, i)
			if i >= n {
				return 0, false
			}
			if b[i] == ',' {
				i = skipJSONSpace(b, i+1)
				continue
			}
			if b[i] == '}' {
				return i + 1, true
			}
			return 0, false
		}
	case '[':
		i = skipJSONSpace(b, i+1)
		if i < n && b[i] == ']' {
			return i + 1, true
		}
		for {
			var ok bool
			i, ok = skipJSONValue(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipJSONSpace(b, i)
			if i >= n {
				return 0, false
			}
			if b[i] == ',' {
				i = skipJSONSpace(b, i+1)
				continue
			}
			if b[i] == ']' {
				return i + 1, true
			}
			return 0, false
		}
	case 't':
		if i+4 <= n && b[i+1] == 'r' && b[i+2] == 'u' && b[i+3] == 'e' {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if i+5 <= n && b[i+1] == 'a' && b[i+2] == 'l' && b[i+3] == 's' && b[i+4] == 'e' {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if i+4 <= n && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
			return i + 4, true
		}
		return 0, false
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if b[i] == '-' {
			i++
			if i >= n || b[i] < '0' || b[i] > '9' {
				return 0, false
			}
		}
		if b[i] == '0' {
			i++
		} else {
			for i < n && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		}
		if i < n && b[i] == '.' {
			i++
			if i >= n || b[i] < '0' || b[i] > '9' {
				return 0, false
			}
			for i < n && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		}
		if i < n && (b[i] == 'e' || b[i] == 'E') {
			i++
			if i < n && (b[i] == '+' || b[i] == '-') {
				i++
			}
			if i >= n || b[i] < '0' || b[i] > '9' {
				return 0, false
			}
			for i < n && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		}
		return i, true
	default:
		return 0, false
	}
}
