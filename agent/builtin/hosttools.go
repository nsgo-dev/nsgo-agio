package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// HostTool is a function of the application that the model can call beside its shell and the tools of MCP servers.
type HostTool struct {
	// Name is what the model calls it: letters, digits, "_" and "-". "bash" and "mcp" are taken.
	Name string
	// Description tells the model what it does and when to use it.
	Description string
	// Parameters is the JSON Schema of its input, an object; nil takes no input.
	Parameters map[string]any
	// Run does the work and returns what the model reads. An error is told to the model as the result of a failed call. It is called for one call at a time, may block, such as on a user, and must return once ctx ends. It must not wait for the session's Abort or Close.
	Run func(ctx context.Context, call HostToolCall) (string, error)
}

// HostToolCall is a call of a HostTool. ID is the Segment of its events, and Input is a JSON object.
type HostToolCall struct {
	ID    string
	Input json.RawMessage
}

func (t HostTool) def() toolDef {
	parameters := t.Parameters
	if parameters == nil {
		parameters = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return toolDef{Name: t.Name, Description: t.Description, Parameters: parameters}
}

// checkHostTools reports a tool that no model could call.
func checkHostTools(tools []HostTool) error {
	names := []string{"bash", "mcp"}
	for _, t := range tools {
		if t.Name == "" || strings.Trim(t.Name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" || len(t.Name) > 64 {
			return fmt.Errorf("host tool %q: the name must be of 1 to 64 letters, digits, _ and -", t.Name)
		}
		if t.Run == nil {
			return fmt.Errorf("host tool %q: Run is missing", t.Name)
		}
		if slices.Contains(names, t.Name) {
			return fmt.Errorf("host tool %q: the name is taken", t.Name)
		}
		names = append(names, t.Name)
	}
	return nil
}

func (s *session) hostTool(name string) (HostTool, bool) {
	i := slices.IndexFunc(s.hostTools, func(t HostTool) bool { return t.Name == name })
	if i < 0 {
		return HostTool{}, false
	}
	return s.hostTools[i], true
}

// runHostTool runs a call of t and returns what the model reads; cancelled reports that the turn was stopped meanwhile.
func (s *session) runHostTool(ctx context.Context, t HostTool, segID, arguments string, callIdx int) (text string, cancelled bool) {
	input := json.RawMessage(strings.TrimSpace(arguments))
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	var object map[string]any
	if err := json.Unmarshal(input, &object); err != nil || object == nil {
		msg := t.Name + ": arguments must be a valid JSON object; nothing was run"
		s.emitToolOnce(segID, t.Name, "", msg, true)
		return msg, false
	}
	start := agent.Event{Type: agent.ToolStart, Segment: segID, Tool: t.Name, Preview: agent.Preview(input), Time: time.Now()}
	s.recordJournal(start)
	s.emit.Emit(start)

	text, err := t.Run(ctx, HostToolCall{ID: segID, Input: input})
	switch {
	case ctx.Err() != nil:
		text, err, cancelled = "[cancelled]", ctx.Err(), true
	case err != nil:
		text = t.Name + ": " + err.Error()
	}
	text = s.boundOutput(text, fmt.Sprintf("t%03d_c%d", s.meta.Turn, callIdx))
	end := agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: t.Name, Text: text, Failed: err != nil, Time: time.Now()}
	s.recordJournal(end)
	s.emit.Emit(end)
	return text, cancelled
}

// boundOutput shortens a tool's output to what the transcript keeps, and leaves all of it in a file under baseName that the shortened one names.
func (s *session) boundOutput(text, baseName string) string {
	if s.maxOut <= 0 || utf8.RuneCountInString(text) <= s.maxOut {
		return text
	}
	dir := filepath.Join(s.root, "log", "outputs")
	path := filepath.Join(dir, baseName+".txt")
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		path = ""
	}
	return truncateMiddle(text, s.maxOut, path)
}
