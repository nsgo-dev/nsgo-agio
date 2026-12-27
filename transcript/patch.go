package transcript

import (
	"slices"
	"strings"
	"time"
)

// Patch turns a receiver's copy of a conversation into the sender's. Reset
// replaces every turn; otherwise turns not mentioned stay as they are and
// new ones follow the last.
type Patch struct {
	Reset bool        `json:"reset,omitempty"`
	Turns []TurnPatch `json:"turns,omitempty"`
}

// TurnPatch carries a turn's changed parts: its header when any of it
// changed, and its new or changed segments in order.
type TurnPatch struct {
	ID       string         `json:"id"`
	Header   *Header        `json:"header,omitempty"`
	Segments []SegmentPatch `json:"segments,omitempty"`
	// Stream changes with each streamed delta, apart from the header so that is not sent again.
	Stream *Stream `json:"stream,omitempty"`
}

// Header is everything of a turn but its segments.
type Header struct {
	Prompt  string    `json:"prompt,omitempty"`
	Files   []string  `json:"files,omitempty"`
	Status  Status    `json:"status,omitempty"`
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	Err     string    `json:"err,omitempty"`
	// Input, Cached, Output, Paced and Generating are the turn's.
	Input      int64         `json:"input,omitempty"`
	Cached     int64         `json:"cached,omitempty"`
	Output     int64         `json:"output,omitempty"`
	Paced      int64         `json:"paced,omitempty"`
	Generating time.Duration `json:"generating,omitempty"`
}

// SegmentPatch is a segment's state; Append adds Text to the receiver's text
// instead of replacing it, so streamed replies send only what arrived.
type SegmentPatch struct {
	Segment
	Append bool `json:"append,omitempty"`
}

func (t *Turn) header() Header {
	return Header{Prompt: t.Prompt, Files: t.Files, Status: t.Status, Started: t.Started, Ended: t.Ended, Err: t.Err,
		Input: t.Input, Cached: t.Cached, Output: t.Output, Paced: t.Paced, Generating: t.Generating}
}

func headerEqual(a, b *Turn) bool {
	return a.Prompt == b.Prompt && slices.Equal(a.Files, b.Files) && a.Status == b.Status &&
		(a.Started == b.Started || a.Started.Equal(b.Started)) &&
		(a.Ended == b.Ended || a.Ended.Equal(b.Ended)) &&
		a.Err == b.Err &&
		a.Input == b.Input && a.Cached == b.Cached && a.Output == b.Output && a.Paced == b.Paced && a.Generating == b.Generating
}

// Clone copies turns so later changes to them leave the copy alone. Strings
// are shared, so a clone is cheap.
func Clone(turns []*Turn) []*Turn {
	if len(turns) == 0 {
		return []*Turn{}
	}
	totalSegs := 0
	totalFiles := 0
	for _, t := range turns {
		totalSegs += len(t.Segments)
		totalFiles += len(t.Files)
	}
	c := make([]*Turn, len(turns))
	turnsBuf := make([]Turn, len(turns))
	var segsBuf []Segment
	var segPtrs []*Segment
	if totalSegs > 0 {
		segsBuf = make([]Segment, totalSegs)
		segPtrs = make([]*Segment, totalSegs)
	}
	var filesBuf []string
	if totalFiles > 0 {
		filesBuf = make([]string, totalFiles)
	}
	off := 0
	fOff := 0
	for i, t := range turns {
		cp := &turnsBuf[i]
		*cp = *t
		if fn := len(t.Files); fn > 0 {
			copy(filesBuf[fOff:], t.Files)
			cp.Files = filesBuf[fOff : fOff+fn : fOff+fn]
			fOff += fn
		} else if t.Files != nil {
			cp.Files = []string{}
		} else {
			cp.Files = nil
		}
		if n := len(t.Segments); n > 0 {
			for j, s := range t.Segments {
				segsBuf[off+j] = *s
				segPtrs[off+j] = &segsBuf[off+j]
			}
			cp.Segments = segPtrs[off : off+n : off+n]
			off += n
		} else if t.Segments != nil {
			cp.Segments = []*Segment{}
		} else {
			cp.Segments = nil
		}
		c[i] = cp
	}
	return c
}

// Diff returns the patch that turns old, a receiver's copy, into cur, and
// whether anything changed. Turns are only ever appended to, except when a
// saved history arrives before live turns, which resets the receiver.
func Diff(old, cur []*Turn) (Patch, bool) {
	reset := len(old) > len(cur)
	for i := 0; !reset && i < len(old); i++ {
		reset = old[i].ID != cur[i].ID
	}
	if reset || len(old) == 0 && len(cur) == 0 {
		if !reset {
			return Patch{}, false
		}
		p := Patch{Reset: true}
		if len(cur) > 0 {
			p.Turns = make([]TurnPatch, len(cur))
			for i, t := range cur {
				p.Turns[i] = full(t)
			}
		}
		return p, true
	}
	var p Patch
	for i, t := range cur {
		if i >= len(old) {
			p.Turns = append(p.Turns, full(t))
			continue
		}
		if tp, changed := diffTurn(old[i], t); changed {
			p.Turns = append(p.Turns, tp)
		}
	}
	return p, len(p.Turns) > 0
}

func full(t *Turn) TurnPatch {
	h := t.header()
	tp := TurnPatch{ID: t.ID, Header: &h}
	if t.Stream != (Stream{}) {
		st := t.Stream
		tp.Stream = &st
	}
	if len(t.Segments) > 0 {
		tp.Segments = make([]SegmentPatch, len(t.Segments))
		for i, s := range t.Segments {
			tp.Segments[i] = SegmentPatch{Segment: *s}
		}
	}
	return tp
}

func diffTurn(old, cur *Turn) (TurnPatch, bool) {
	if old == cur {
		return TurnPatch{}, false
	}
	tp := TurnPatch{ID: cur.ID}
	if !headerEqual(old, cur) {
		h := cur.header()
		tp.Header = &h
	}
	if cur.Stream != old.Stream {
		st := cur.Stream
		tp.Stream = &st
	}
	for i, s := range cur.Segments {
		if i >= len(old.Segments) || old.Segments[i].ID != s.ID {
			// Segments are appended in order; anything else replaces from here.
			tp.Segments = append(tp.Segments, SegmentPatch{Segment: *s})
			continue
		}
		o := old.Segments[i]
		if o == s || *o == *s {
			continue
		}
		sp := SegmentPatch{Segment: *s}
		if len(s.Text) > len(o.Text) && strings.HasPrefix(s.Text, o.Text) {
			sp.Text, sp.Append = s.Text[len(o.Text):], true
		}
		tp.Segments = append(tp.Segments, sp)
	}
	return tp, tp.Header != nil || tp.Stream != nil || len(tp.Segments) > 0
}

// Apply returns turns with p applied. It changes the turns in place and
// keeps their identity, so state held for them, such as their folding,
// survives.
func Apply(turns []*Turn, p Patch) []*Turn {
	if p.Reset {
		var byID map[string]*Turn
		if len(turns) > 0 {
			byID = make(map[string]*Turn, len(turns))
			for _, t := range turns {
				byID[t.ID] = t
			}
		}
		var out []*Turn
		if len(p.Turns) > 0 {
			out = make([]*Turn, 0, len(p.Turns))
		}
		for _, tp := range p.Turns {
			t := byID[tp.ID]
			if t == nil {
				t = &Turn{ID: tp.ID}
			} else {
				t.Segments = nil
			}
			applyTurn(t, tp)
			out = append(out, t)
		}
		return out
	}
	for _, tp := range p.Turns {
		idx := -1
		for i := len(turns) - 1; i >= 0; i-- {
			if turns[i].ID == tp.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			t := &Turn{ID: tp.ID}
			applyTurn(t, tp)
			turns = append(turns, t)
			continue
		}
		applyTurn(turns[idx], tp)
	}
	return turns
}

func applyTurn(t *Turn, tp TurnPatch) {
	if h := tp.Header; h != nil {
		t.Prompt, t.Files, t.Status, t.Started, t.Ended, t.Err = h.Prompt, h.Files, h.Status, h.Started, h.Ended, h.Err
		t.Input, t.Cached, t.Output, t.Paced, t.Generating = h.Input, h.Cached, h.Output, h.Paced, h.Generating
	}
	if tp.Stream != nil {
		t.Stream = *tp.Stream
	}
	if len(tp.Segments) == 0 {
		return
	}
	var slab []Segment
	slabIdx := 0
	if len(t.Segments) == 0 {
		slab = make([]Segment, len(tp.Segments))
		t.Segments = make([]*Segment, 0, len(tp.Segments))
	}
	for _, sp := range tp.Segments {
		s := t.find(sp.ID)
		if s == nil {
			if slabIdx < len(slab) {
				s = &slab[slabIdx]
				slabIdx++
			} else {
				s = &Segment{}
			}
			s.ID = sp.ID
			t.Segments = append(t.Segments, s)
		}
		if sp.Append {
			prev := s.Text
			*s = sp.Segment
			s.Text = prev
			appendSegmentText(s, sp.Text)
		} else {
			if s.Text != "" && (s.Kind == Text || s.Kind == Thinking) {
				releaseSegmentBuf(s)
			}
			*s = sp.Segment
		}
	}
}

func (t *Turn) find(id string) *Segment {
	for i := len(t.Segments) - 1; i >= 0; i-- {
		if s := t.Segments[i]; s.ID == id {
			return s
		}
	}
	return nil
}
