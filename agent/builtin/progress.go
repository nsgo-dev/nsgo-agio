package builtin

import (
	"fmt"
	"strings"
	"time"
)

const (
	defaultProgressSilentTurns = 5
	defaultProgressSilentDur   = 60 * time.Second
	defaultProgressMaxRemind   = 3
	progressPromptInstruction  = "When a task takes several tool calls, occasionally share a brief plain-text progress update with the user between steps."
)

// progressTracker tracks silent tool-calling turns within one user turn and
// emits gentle [harness] reminders when the model works silently past the
// configured turn or duration threshold.
type progressTracker struct {
	enabled      bool
	maxTurns     int
	maxDuration  time.Duration
	maxReminders int

	silentTurns   int
	lastTextAt    time.Time
	remindersSent int
}

func newProgressTracker(enabled bool, maxTurns int, maxDur time.Duration, now time.Time) *progressTracker {
	if maxTurns <= 0 {
		maxTurns = defaultProgressSilentTurns
	}
	if maxDur <= 0 {
		maxDur = defaultProgressSilentDur
	}
	return &progressTracker{
		enabled:      enabled,
		maxTurns:     maxTurns,
		maxDuration:  maxDur,
		maxReminders: defaultProgressMaxRemind,
		lastTextAt:   now,
	}
}

// resetUserTurn resets counters when a new user prompt (or live steer) arrives.
func (p *progressTracker) resetUserTurn(now time.Time) {
	if p == nil {
		return
	}
	p.silentTurns = 0
	p.lastTextAt = now
	p.remindersSent = 0
}

// observe records one model response in the ReAct loop. Whenever the model
// emits visible assistant body text, the silent counters reset. Otherwise,
// during an ongoing tool loop, it returns a gentle [harness] reminder once the
// silent turn or elapsed time threshold is reached (capped per user turn).
func (p *progressTracker) observe(respText string, toolCalls int, now time.Time) string {
	if p == nil || !p.enabled {
		return ""
	}
	if strings.TrimSpace(respText) != "" {
		p.silentTurns = 0
		p.lastTextAt = now
		return ""
	}
	if toolCalls == 0 {
		return ""
	}
	p.silentTurns++
	if p.remindersSent >= p.maxReminders {
		return ""
	}
	elapsed := now.Sub(p.lastTextAt)
	if p.silentTurns >= p.maxTurns || elapsed >= p.maxDuration {
		p.remindersSent++
		turns := p.silentTurns
		p.silentTurns = 0
		p.lastTextAt = now
		return fmt.Sprintf("[harness] progress reminder (%d/%d): you have run %d silent tool turns (%ds without a status update). Briefly share your current progress with the user when helpful.",
			p.remindersSent, p.maxReminders, turns, max(int(elapsed.Seconds()), 0))
	}
	return ""
}
