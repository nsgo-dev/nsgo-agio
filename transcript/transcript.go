// Package transcript folds the neutral agent event stream into turns: one
// user request and the agent work it caused, through settling. A host
// builds them from live and saved events; a remote client receives them as
// patches and only shows them.
package transcript

import (
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"
	"weak"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// Status is whether a turn or segment runs, or how it ended.
type Status uint8

const (
	Running Status = iota
	Completed
	Failed
	Cancelled
)

// Segment kinds.
const (
	Text     = "text"
	Thinking = "thinking"
	Tool     = "tool"
)

// MaxToolOutput bounds retained tool output; full output stays in the
// agent's own history.
const MaxToolOutput = 8000

// Segment is one step of a turn: assistant text, thinking or a tool call.
type Segment struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Preview string `json:"preview,omitempty"`
	Status  Status `json:"status,omitempty"`
}

// Turn is one user request and the agent work it caused. Files are the
// attachment paths sent with the prompt, on the device that ran it.
type Turn struct {
	ID       string     `json:"id"`
	Prompt   string     `json:"prompt,omitempty"`
	Files    []string   `json:"files,omitempty"`
	Status   Status     `json:"status,omitempty"`
	Segments []*Segment `json:"segments,omitempty"`
	Started  time.Time  `json:"started,omitzero"`
	Ended    time.Time  `json:"ended,omitzero"`
	Err      string     `json:"err,omitempty"`
	// Input and Output are the tokens its model calls read and wrote, as far as the agent reports them, and Cached is the part of Input that came from a prompt cache. Generating is how long the model took to write the Paced part of Output, from each call's first output to its end; calls whose writing could not be timed, such as one that arrived all at once, are left out of both.
	Input      int64         `json:"input,omitempty"`
	Cached     int64         `json:"cached,omitempty"`
	Output     int64         `json:"output,omitempty"`
	Paced      int64         `json:"paced,omitempty"`
	Generating time.Duration `json:"generating,omitempty"`
	// Stream is what the model call in progress has written so far, until the agent reports it.
	Stream Stream `json:"stream,omitzero"`
	// Replacing is set while the prompt waits for the agent to start it
	// after interrupting a run; events until then belong to that run.
	Replacing bool `json:"-"`
}

// New starts a running turn for prompt.
func New(id, prompt string, files []string, now time.Time) *Turn {
	return &Turn{ID: id, Prompt: prompt, Files: files, Status: Running, Started: now}
}

// Segment returns the segment id, adding it with kind when it is new.
func (t *Turn) Segment(id, kind string) *Segment {
	for i := len(t.Segments) - 1; i >= 0; i-- {
		if s := t.Segments[i]; s.ID == id {
			return s
		}
	}
	s := &Segment{ID: id, Kind: kind, Status: Running}
	t.Segments = append(t.Segments, s)
	return s
}

// Final is the trailing assistant text, shown outside the execution fold.
func (t *Turn) Final() *Segment {
	if n := len(t.Segments); n > 0 && t.Segments[n-1].Kind == Text && strings.TrimSpace(t.Segments[n-1].Text) != "" {
		return t.Segments[n-1]
	}
	return nil
}

// Finish settles a running turn; earlier failures and cancellation persist.
func (t *Turn) Finish(status Status, now time.Time) {
	if t.Status == Running {
		t.Status = status
	}
	if t.Err != "" && t.Status == Completed {
		t.Status = Failed
	}
	for _, s := range t.Segments {
		if s.Status == Running {
			if (s.Kind == Text || s.Kind == Thinking) && s.Text != "" {
				releaseSegmentBuf(s)
			}
			s.Status = t.Status
			if t.Status == Completed {
				s.Status = Completed
			}
		}
	}
	if t.Ended.IsZero() {
		t.Ended = now
	}
	t.endStream()
}

// Worked is how long a settled turn ran, or zero when unknown.
func (t *Turn) Worked() time.Duration {
	if t.Started.IsZero() || t.Ended.IsZero() {
		return 0
	}
	return max(0, t.Ended.Sub(t.Started))
}

// Apply folds a step event into the turn.
func (t *Turn) Apply(e agent.Event) {
	switch e.Type {
	case agent.TextDelta:
		s := t.Segment(e.Segment, Text)
		appendSegmentText(s, e.Text)
		t.stream(e)
	case agent.TextDone:
		s := t.Segment(e.Segment, Text)
		if s.Text != "" {
			releaseSegmentBuf(s)
		}
		s.Text = e.Text
		s.Status = Completed
	case agent.ThinkingDelta:
		s := t.Segment(e.Segment, Thinking)
		appendSegmentText(s, e.Text)
		t.stream(e)
	case agent.ThinkingDone:
		s := t.Segment(e.Segment, Thinking)
		if s.Text != "" {
			releaseSegmentBuf(s)
		}
		s.Text = e.Text
		s.Status = Completed
	case agent.StreamDelta:
		t.stream(e)
	case agent.ToolStart:
		s := t.Segment(e.Segment, Tool)
		if e.Tool != "" {
			s.Tool = e.Tool
		}
		if e.Preview != "" {
			s.Preview = e.Preview
		}
	case agent.ToolOutput:
		t.Segment(e.Segment, Tool).Text = BoundOutput(e.Text)
	case agent.ToolEnd:
		s := t.Segment(e.Segment, Tool)
		if s.Tool == "" {
			s.Tool = e.Tool
		}
		if e.Text != "" {
			s.Text = BoundOutput(e.Text)
		}
		s.Status = Completed
		if e.Failed {
			s.Status = Failed
		}
	case agent.Error:
		t.Err = agent.FirstLine(e.Text)
	case agent.Cancelled:
		t.Status = Cancelled
	case agent.Usage:
		t.Input += e.Input
		t.Cached += e.Cached
		t.Output += e.Output
		if e.Output != 0 {
			t.pace(e)
			t.endStream()
		}
	}
}

const (
	segBufShards = 16
	segBufSlots  = 4
)

type segBufEntry struct {
	seg weak.Pointer[Segment]
	buf []byte
}

type segBufShard struct {
	mu    sync.Mutex
	next  int
	slots [segBufSlots]segBufEntry
}

var segBufs [segBufShards]segBufShard

func segShardIndex(s *Segment) uintptr {
	p := uintptr(unsafe.Pointer(s))
	return ((p >> 6) ^ (p >> 12)) & (segBufShards - 1)
}

// appendSegmentText appends delta to s.Text using a geometrically-growing byte
// buffer tracked per active *Segment so streaming deltas stay amortized O(N)
// without adding fields to Segment or mutating previously shared string prefixes.
func appendSegmentText(s *Segment, delta string) {
	if delta == "" {
		return
	}
	if s.Text == "" {
		s.Text = delta
		return
	}
	sh := &segBufs[segShardIndex(s)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for i := range sh.slots {
		e := &sh.slots[i]
		if e.seg.Value() == s {
			if len(e.buf) == len(s.Text) && len(e.buf) > 0 && unsafe.StringData(s.Text) == unsafe.SliceData(e.buf) {
				if len(e.buf)+len(delta) <= cap(e.buf) {
					e.buf = append(e.buf, delta...)
					s.Text = unsafe.String(unsafe.SliceData(e.buf), len(e.buf))
					return
				}
				newCap := max(cap(e.buf)*2, len(e.buf)+len(delta), 256)
				nb := make([]byte, len(e.buf)+len(delta), newCap)
				copy(nb, e.buf)
				copy(nb[len(e.buf):], delta)
				e.buf = nb
				s.Text = unsafe.String(unsafe.SliceData(nb), len(nb))
				return
			}
			newCap := max(len(s.Text)+len(delta), 256)
			nb := make([]byte, len(s.Text)+len(delta), newCap)
			copy(nb, s.Text)
			copy(nb[len(s.Text):], delta)
			e.buf = nb
			s.Text = unsafe.String(unsafe.SliceData(nb), len(nb))
			return
		}
	}
	slot := -1
	for i := range sh.slots {
		if sh.slots[i].seg.Value() == nil {
			slot = i
			break
		}
	}
	if slot < 0 {
		slot = sh.next
		sh.next = (sh.next + 1) & (segBufSlots - 1)
	}
	newCap := max(len(s.Text)+len(delta), 256)
	nb := make([]byte, len(s.Text)+len(delta), newCap)
	copy(nb, s.Text)
	copy(nb[len(s.Text):], delta)
	sh.slots[slot] = segBufEntry{seg: weak.Make(s), buf: nb}
	s.Text = unsafe.String(unsafe.SliceData(nb), len(nb))
}

func releaseSegmentBuf(s *Segment) {
	sh := &segBufs[segShardIndex(s)]
	sh.mu.Lock()
	for i := range sh.slots {
		if sh.slots[i].seg.Value() == s {
			sh.slots[i] = segBufEntry{}
			break
		}
	}
	sh.mu.Unlock()
}

// Stream counts a model call's streamed text, ASCII bytes and other characters apart, from when it began; it clears when the agent reports the call's output and when the turn settles.
type Stream struct {
	Bytes int64     `json:"bytes,omitempty"`
	Runes int64     `json:"runes,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

// Tokens estimates the stream's tokens: about four ASCII bytes to a token, and a token for each other character, as in Chinese.
func (s Stream) Tokens() int64 { return s.Runes + s.Bytes/4 }

// minPace is the shortest writing a call's speed is told from, and MaxSpeed a speed in tokens a second no model writes at: output arriving faster than either came all at once, held back on its way, and a large held-back reply can take a few hundred milliseconds to arrive.
const (
	minPace  = 100 * time.Millisecond
	MaxSpeed = 5000
)

// pace times the output a Usage event reports: as the agent timed it, or else from when the turn saw it start streaming.
func (t *Turn) pace(e agent.Event) {
	took := e.Generating
	if took <= 0 && !t.Stream.Since.IsZero() && !e.Time.IsZero() {
		took = e.Time.Sub(t.Stream.Since)
	}
	if took >= minPace && e.Output > 0 && float64(e.Output)/took.Seconds() <= MaxSpeed {
		t.Paced += e.Output
		t.Generating += took
	}
}

// stream adds a delta's text to what the model call in progress has written.
func (t *Turn) stream(e agent.Event) {
	if t.Stream.Since.IsZero() {
		t.Stream.Since = e.Time
	}
	text := e.Text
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
	t.Stream.Bytes += ascii
	t.Stream.Runes += nonASCII
}

func (t *Turn) endStream() { t.Stream = Stream{} }

// FromHistory rebuilds settled turns from a saved conversation.
func FromHistory(events []agent.Event) []*Turn {
	if len(events) == 0 {
		return nil
	}
	numTurns := 0
	segEst := 0
	for i := range events {
		switch events[i].Type {
		case agent.UserMessage:
			numTurns++
		case agent.ToolStart, agent.TextDone, agent.ThinkingDone:
			segEst++
		}
	}
	if events[0].Type != agent.UserMessage {
		numTurns++
	}
	turns := make([]*Turn, 0, numTurns)
	turnsSlab := make([]Turn, numTurns)
	turnIdx := 0
	var segsSlab []Segment
	segIdx := 0
	if segEst > 0 {
		segsSlab = make([]Segment, segEst)
	}
	allocSeg := func(t *Turn, id, kind string) *Segment {
		for i := len(t.Segments) - 1; i >= 0; i-- {
			if s := t.Segments[i]; s.ID == id {
				return s
			}
		}
		var s *Segment
		if segIdx < len(segsSlab) {
			s = &segsSlab[segIdx]
			segIdx++
			*s = Segment{ID: id, Kind: kind, Status: Running}
		} else {
			s = &Segment{ID: id, Kind: kind, Status: Running}
		}
		t.Segments = append(t.Segments, s)
		return s
	}

	var current *Turn
	for i := range events {
		e := events[i]
		if e.Type == agent.UserMessage {
			if current != nil {
				current.Finish(Completed, current.Ended)
			}
			t := &turnsSlab[turnIdx]
			turnIdx++
			*t = Turn{ID: "history-" + strconv.Itoa(i), Prompt: e.Text, Status: Running, Started: e.Time}
			current = t
			turns = append(turns, current)
			continue
		}
		if current == nil {
			t := &turnsSlab[turnIdx]
			turnIdx++
			*t = Turn{ID: "history-" + strconv.Itoa(i), Status: Running}
			current = t
			turns = append(turns, current)
		}
		switch e.Type {
		case agent.TextDone:
			s := allocSeg(current, e.Segment, Text)
			s.Text = e.Text
			s.Status = Completed
		case agent.ThinkingDone:
			s := allocSeg(current, e.Segment, Thinking)
			s.Text = e.Text
			s.Status = Completed
		case agent.ToolStart:
			s := allocSeg(current, e.Segment, Tool)
			if e.Tool != "" {
				s.Tool = e.Tool
			}
			if e.Preview != "" {
				s.Preview = e.Preview
			}
		case agent.ToolEnd:
			s := allocSeg(current, e.Segment, Tool)
			if s.Tool == "" {
				s.Tool = e.Tool
			}
			if e.Text != "" {
				s.Text = BoundOutput(e.Text)
			}
			s.Status = Completed
			if e.Failed {
				s.Status = Failed
			}
		case agent.ToolOutput:
			allocSeg(current, e.Segment, Tool).Text = BoundOutput(e.Text)
		default:
			current.Apply(e)
		}
		if !e.Time.IsZero() {
			current.Ended = e.Time
		}
	}
	if current != nil {
		current.Finish(Completed, current.Ended)
	}
	return turns
}

// BoundOutput keeps the end of long tool output.
func BoundOutput(s string) string {
	if len(s) <= MaxToolOutput {
		return s
	}
	cut := len(s) - MaxToolOutput
	for cut < len(s) && !utf8Start(s[cut]) {
		cut++
	}
	return "…\n" + s[cut:]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// Reported reads marker only from the turn's final assistant reply, never
// from tool output or an earlier message. It is the agent's declaration,
// not proof that checks ran.
func (t *Turn) Reported(marker string) bool {
	final := t.Final()
	if final == nil {
		return false
	}
	for line := range strings.Lines(final.Text) {
		if strings.Trim(strings.TrimSpace(line), "`*_#- ") == marker {
			return true
		}
	}
	return false
}
