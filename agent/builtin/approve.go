package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ToolCall is a tool call the model asked for that has not run yet.
type ToolCall struct {
	// ID is the Segment of the call's events.
	ID string
	// Tool is the tool as its events name it: "bash" or "<server>/<tool>".
	Tool string
	// Input is the call's arguments, a JSON object.
	Input json.RawMessage
}

// approve asks the application whether a call may run. refusal is what the
// model reads instead of a result when it may not, and cancelled reports that
// the run ended while the application decided.
func (s *session) approve(ctx context.Context, call ToolCall) (refusal string, cancelled bool) {
	if s.driver == nil || s.driver.ApproveTool == nil {
		return "", false
	}
	err := s.driver.ApproveTool(ctx, call)
	if ctx.Err() != nil {
		return "[cancelled]", true
	}
	if err == nil {
		return "", false
	}
	reason := strings.TrimSpace(err.Error())
	if reason == "" {
		reason = "no reason given"
	}
	return fmt.Sprintf("%s: not approved, nothing was run: %s", call.Tool, reason), false
}
