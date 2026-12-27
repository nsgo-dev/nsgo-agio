package transcript

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func TestFromHistoryGroupsTurnsByUserMessage(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	turns := FromHistory([]agent.Event{
		{Type: agent.UserMessage, Text: "first", Time: at},
		{Type: agent.TextDone, Segment: "a", Text: "done", Time: at.Add(time.Minute)},
		{Type: agent.UserMessage, Text: "second", Time: at.Add(2 * time.Minute)},
		{Type: agent.ToolStart, Segment: "t", Tool: "bash", Preview: "ls"},
		{Type: agent.ToolEnd, Segment: "t", Tool: "bash", Failed: true},
	})
	if len(turns) != 2 || turns[0].Prompt != "first" || turns[1].Prompt != "second" {
		t.Fatalf("turns = %+v", turns)
	}
	if turns[0].Worked() != time.Minute || turns[0].Status != Completed {
		t.Fatalf("first turn = %+v", turns[0])
	}
	if s := turns[1].Segments[0]; s.Tool != "bash" || s.Status != Failed {
		t.Fatalf("tool segment = %+v", s)
	}
}

func TestReportedReadsOnlyTheFinalReply(t *testing.T) {
	turn := New("t", "finish", nil, time.Now())
	turn.Apply(agent.Event{Type: agent.ToolEnd, Segment: "x", Tool: "bash", Text: readyMarker})
	if turn.Reported(readyMarker) {
		t.Fatal("tool output counted as readiness")
	}
	turn.Apply(agent.Event{Type: agent.TextDone, Segment: "y", Text: "All set.\n\n**" + readyMarker + "**\nSummary follows."})
	if !turn.Reported(readyMarker) {
		t.Fatal("final reply readiness not read")
	}
}

func TestBoundOutputKeepsTheEnd(t *testing.T) {
	long := strings.Repeat("é", MaxToolOutput)
	got := BoundOutput(long)
	if !strings.HasPrefix(got, "…\n") || len(got) > MaxToolOutput+len("…\n") || !strings.HasSuffix(got, "é") {
		t.Fatalf("bounded output %q…", got[:10])
	}
}

// roundTrip sends p as JSON, as the protocol does.
func roundTrip(t *testing.T, p Patch) Patch {
	t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var got Patch
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDiffStreamsAppendedTextAndRebuildsTheSender(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cur := []*Turn{New("1", "hello", []string{"/tmp/a.png"}, now)}
	var sent, received []*Turn
	sync := func() Patch {
		t.Helper()
		p, changed := Diff(sent, cur)
		if !changed {
			return Patch{}
		}
		received = Apply(received, roundTrip(t, p))
		sent = Clone(cur)
		if !reflect.DeepEqual(received, cur) {
			t.Fatalf("received %+v, want %+v", received, cur)
		}
		return p
	}
	sync()
	cur[0].Apply(agent.Event{Type: agent.TextDelta, Segment: "s", Text: "Hel"})
	sync()
	cur[0].Apply(agent.Event{Type: agent.TextDelta, Segment: "s", Text: "lo there"})
	p := sync()
	if len(p.Turns) != 1 || p.Turns[0].Header != nil || len(p.Turns[0].Segments) != 1 ||
		!p.Turns[0].Segments[0].Append || p.Turns[0].Segments[0].Text != "lo there" {
		t.Fatalf("streaming patch = %+v", p)
	}
	if _, changed := Diff(sent, cur); changed {
		t.Fatal("unchanged turns produced a patch")
	}
	cur[0].Apply(agent.Event{Type: agent.TextDone, Segment: "s", Text: "Hello there"})
	cur[0].Finish(Completed, now.Add(time.Second))
	cur = append(cur, New("2", "next", nil, now.Add(2*time.Second)))
	sync()
	// A saved history arriving before live turns resets the receiver.
	cur = append(FromHistory([]agent.Event{{Type: agent.UserMessage, Text: "old", Time: now.Add(-time.Hour)}}), cur...)
	if p := sync(); !p.Reset {
		t.Fatalf("history patch = %+v, want reset", p)
	}
}

const readyMarker = "AGIO_READY"

func TestTurnsAddUpTheirTokens(t *testing.T) {
	turn := New("t", "go", nil, time.Unix(0, 0))
	turn.Apply(agent.Event{Type: agent.Usage, Input: 100, Output: 10, Generating: time.Second})
	turn.Apply(agent.Event{Type: agent.Usage, Tokens: 500})
	turn.Apply(agent.Event{Type: agent.Usage, Input: 200, Cached: 150, Output: 30, Generating: 2 * time.Second})
	if turn.Input != 300 || turn.Cached != 150 || turn.Output != 40 || turn.Generating != 3*time.Second {
		t.Fatalf("turn adds up to %d in, %d cached, %d out, %v", turn.Input, turn.Cached, turn.Output, turn.Generating)
	}
	old := Clone([]*Turn{turn})
	turn.Apply(agent.Event{Type: agent.Usage, Output: 5})
	p, ok := Diff(old, []*Turn{turn})
	if !ok {
		t.Fatal("new tokens made no patch")
	}
	if got := Apply(old, p)[0]; got.Input != 300 || got.Cached != 150 || got.Output != 45 || got.Generating != 3*time.Second {
		t.Fatalf("the patch carries %d in, %d cached, %d out, %v", got.Input, got.Cached, got.Output, got.Generating)
	}
}

func TestAStreamingReplyEstimatesItsTokensUntilTheyAreReported(t *testing.T) {
	turn := New("t", "go", nil, time.Unix(0, 0))
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "a", Text: "twelve chars", Time: time.Unix(5, 0)})
	turn.Apply(agent.Event{Type: agent.ThinkingDelta, Segment: "b", Text: "abcd你好", Time: time.Unix(6, 0)})
	if turn.Stream.Tokens() != 6 || !turn.Stream.Since.Equal(time.Unix(5, 0)) {
		t.Fatalf("streamed %+v", turn.Stream)
	}
	old := Clone([]*Turn{turn})
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "a", Text: "1234"})
	p, _ := Diff(old, []*Turn{turn})
	if p.Turns[0].Header != nil {
		t.Fatal("a streamed delta sent the turn's header again")
	}
	if got := Apply(old, p)[0]; got.Stream.Tokens() != 7 || !got.Stream.Since.Equal(time.Unix(5, 0)) {
		t.Fatalf("the patch carries %+v", got.Stream)
	}
	turn.Apply(agent.Event{Type: agent.Usage, Input: 50})
	if turn.Stream.Tokens() != 7 {
		t.Fatal("what a call read cleared what it is writing")
	}
	turn.Apply(agent.Event{Type: agent.Usage, Output: 9})
	if turn.Stream != (Stream{}) || turn.Output != 9 {
		t.Fatalf("a reported output left the estimate %+v", turn.Stream)
	}
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "c", Text: "more", Time: time.Unix(9, 0)})
	turn.Finish(Completed, time.Unix(10, 0))
	if turn.Stream != (Stream{}) {
		t.Fatal("a settled turn keeps its estimate")
	}

	// StreamDelta advances Stream without adding or changing segments.
	toolTurn := New("t2", "call", nil, time.Unix(0, 0))
	oldTool := Clone([]*Turn{toolTurn})
	toolTurn.Apply(agent.Event{Type: agent.StreamDelta, Text: `{"command":"echo hello"}`, Time: time.Unix(12, 0)})
	if len(toolTurn.Segments) != 0 || toolTurn.Stream.Tokens() != 6 || !toolTurn.Stream.Since.Equal(time.Unix(12, 0)) {
		t.Fatalf("StreamDelta segments=%d stream=%+v", len(toolTurn.Segments), toolTurn.Stream)
	}
	tp, ok := Diff(oldTool, []*Turn{toolTurn})
	if !ok || len(tp.Turns) != 1 || tp.Turns[0].Header != nil || len(tp.Turns[0].Segments) != 0 || tp.Turns[0].Stream == nil {
		t.Fatalf("StreamDelta patch = %+v", tp)
	}
}

func TestOnlyTimedWritingSetsTheSpeed(t *testing.T) {
	turn := New("t", "go", nil, time.Unix(0, 0))
	// A call streams for two seconds after a long wait for its first token.
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "a", Text: "one", Time: time.Unix(30, 0)})
	turn.Apply(agent.Event{Type: agent.Usage, Output: 100, Time: time.Unix(32, 0)})
	// The next arrives all at once, so how fast it was written cannot be told.
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "b", Text: "two", Time: time.Unix(60, 0)})
	turn.Apply(agent.Event{Type: agent.Usage, Output: 400, Time: time.Unix(60, 0)})
	// A large held-back reply takes a moment to arrive, still far faster than any model writes.
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "c", Text: "three", Time: time.Unix(70, 0)})
	turn.Apply(agent.Event{Type: agent.Usage, Output: 10000, Time: time.Unix(70, 0).Add(140 * time.Millisecond)})
	// An agent that times its writing itself is taken at its word.
	turn.Apply(agent.Event{Type: agent.Usage, Output: 50, Generating: time.Second, Time: time.Unix(90, 0)})
	if turn.Output != 10550 || turn.Paced != 150 || turn.Generating != 3*time.Second {
		t.Fatalf("output %d, paced %d over %v", turn.Output, turn.Paced, turn.Generating)
	}
}

func TestCloneIsolatesSegmentSlices(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t1 := New("1", "first", []string{"a.txt"}, now)
	t1.Apply(agent.Event{Type: agent.TextDone, Segment: "s1", Text: "one"})
	t2 := New("2", "second", nil, now.Add(time.Second))
	t2.Apply(agent.Event{Type: agent.TextDone, Segment: "s2", Text: "two"})
	t3 := New("3", "empty", nil, now.Add(2*time.Second))

	orig := []*Turn{t1, t2, t3}
	cloned := Clone(orig)
	if !reflect.DeepEqual(cloned, orig) {
		t.Fatalf("Clone mismatch: got %+v, want %+v", cloned, orig)
	}
	// Appending to cloned[0].Segments must not overwrite cloned[1].Segments.
	cloned[0].Segments = append(cloned[0].Segments, &Segment{ID: "extra", Kind: Text, Text: "extra"})
	if len(cloned[1].Segments) != 1 || cloned[1].Segments[0].ID != "s2" || cloned[1].Segments[0].Text != "two" {
		t.Fatalf("cloned[1].Segments corrupted: %+v", cloned[1].Segments)
	}
	if len(orig[0].Segments) != 1 {
		t.Fatalf("orig[0].Segments mutated: %+v", orig[0].Segments)
	}
	if empty := Clone(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("Clone(nil) = %#v, want empty non-nil slice", empty)
	}
}

func TestStreamCountingMatchesRuneScan(t *testing.T) {
	samples := []string{
		"",
		"pure ascii 1234567890!@#",
		"你好世界",
		"mixed ascii 和中文 🚀🎉 end",
		string([]byte{0xff, 'a', 0xfe, 0x80, 'b'}),
	}
	for _, s := range samples {
		turn := New("t", "p", nil, time.Unix(0, 0))
		turn.Apply(agent.Event{Type: agent.StreamDelta, Text: s, Time: time.Unix(1, 0)})
		var wantBytes, wantRunes int64
		for _, r := range s {
			if r < 0x80 {
				wantBytes++
			} else {
				wantRunes++
			}
		}
		if turn.Stream.Bytes != wantBytes || turn.Stream.Runes != wantRunes {
			t.Errorf("sample %q: got (%d, %d), want (%d, %d)", s, turn.Stream.Bytes, turn.Stream.Runes, wantBytes, wantRunes)
		}
	}
}

func TestStreamingAppendBufferIsolationAndRace(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	turn := New("t1", "stream", nil, now)

	// Stream 300 deltas while taking snapshots concurrently with another goroutine reading them.
	var mu sync.Mutex
	var latest []*Turn
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			mu.Lock()
			snap := latest
			mu.Unlock()
			if snap != nil {
				data, err := json.Marshal(snap)
				if err != nil || len(data) == 0 {
					t.Errorf("marshal failed: %v", err)
					return
				}
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()

	var expected strings.Builder
	var snap10 []*Turn
	for i := range 300 {
		chunk := "chunk-" + strings.Repeat("x", i%17) + " "
		expected.WriteString(chunk)
		mu.Lock()
		turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "s1", Text: chunk, Time: now.Add(time.Duration(i) * time.Millisecond)})
		snap := Clone([]*Turn{turn})
		latest = snap
		if i == 10 {
			snap10 = snap
		}
		mu.Unlock()
	}
	close(done)
	wg.Wait()

	if got := turn.Segments[0].Text; got != expected.String() {
		t.Fatalf("final text len=%d, want %d", len(got), expected.Len())
	}
	// Earlier snapshot must be completely unaffected by later appends.
	if len(snap10[0].Segments[0].Text) >= expected.Len() {
		t.Fatalf("snap10 mutated: len=%d", len(snap10[0].Segments[0].Text))
	}
	// Appending to a cloned turn must not corrupt the original turn.
	origText := turn.Segments[0].Text
	cloned := Clone([]*Turn{turn})
	cloned[0].Apply(agent.Event{Type: agent.TextDelta, Segment: "s1", Text: "CLONE_ONLY"})
	if turn.Segments[0].Text != origText {
		t.Fatal("mutating cloned turn corrupted original turn text")
	}
	if !strings.HasSuffix(cloned[0].Segments[0].Text, "CLONE_ONLY") {
		t.Fatalf("cloned text missing suffix: %q", cloned[0].Segments[0].Text)
	}
	// External overwrite followed by delta must preserve overwritten text.
	turn.Segments[0].Text = "reset:"
	turn.Apply(agent.Event{Type: agent.TextDelta, Segment: "s1", Text: "ok"})
	if turn.Segments[0].Text != "reset:ok" {
		t.Fatalf("after external overwrite got %q, want reset:ok", turn.Segments[0].Text)
	}
	turn.Finish(Completed, now.Add(time.Second))
}
