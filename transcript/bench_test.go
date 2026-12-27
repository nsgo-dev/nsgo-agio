package transcript

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func makeConversationTurns(numTurns, segsPerTurn int) []*Turn {
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	turns := make([]*Turn, numTurns)
	body := strings.Repeat("The quick brown fox jumps over the lazy dog.\n", 8)
	for i := range numTurns {
		t := New(fmt.Sprintf("turn-%d", i), fmt.Sprintf("Refactor module %d and run tests", i), []string{"/workspace/app/main.go"}, base.Add(time.Duration(i)*time.Minute))
		for j := range segsPerTurn {
			segID := fmt.Sprintf("seg-%d-%d", i, j)
			switch j % 3 {
			case 0:
				t.Apply(agent.Event{Type: agent.ThinkingDone, Segment: segID, Text: body})
			case 1:
				t.Apply(agent.Event{Type: agent.ToolStart, Segment: segID, Tool: "bash", Preview: "go test ./..."})
				t.Apply(agent.Event{Type: agent.ToolEnd, Segment: segID, Tool: "bash", Text: body})
			case 2:
				t.Apply(agent.Event{Type: agent.TextDone, Segment: segID, Text: body})
			}
		}
		if i < numTurns-1 {
			t.Finish(Completed, base.Add(time.Duration(i)*time.Minute+30*time.Second))
		}
		turns[i] = t
	}
	return turns
}

func BenchmarkTurnApplyStream(b *testing.B) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	chunks := make([]agent.Event, 0, 260)
	for i := range 30 {
		seg := fmt.Sprintf("tool-%d", i)
		chunks = append(chunks,
			agent.Event{Type: agent.ToolStart, Segment: seg, Tool: "bash", Preview: "go test ./..."},
			agent.Event{Type: agent.ToolEnd, Segment: seg, Tool: "bash", Text: "ok\n"},
		)
	}
	for i := range 100 {
		chunks = append(chunks, agent.Event{
			Type:    agent.ThinkingDelta,
			Segment: "think-final",
			Text:    "Analyzing the code structure and checking invariants. ",
			Time:    now.Add(time.Duration(i) * 10 * time.Millisecond),
		})
	}
	for i := range 100 {
		chunks = append(chunks, agent.Event{
			Type:    agent.TextDelta,
			Segment: "text-final",
			Text:    "Here is the updated implementation with tests passing.\n",
			Time:    now.Add(time.Duration(100+i) * 10 * time.Millisecond),
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		t := New("t1", "fix bug", nil, now)
		for _, e := range chunks {
			t.Apply(e)
		}
	}
}

func BenchmarkClone(b *testing.B) {
	turns := makeConversationTurns(30, 20)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = Clone(turns)
	}
}

func BenchmarkDiffStreamTick(b *testing.B) {
	old := makeConversationTurns(30, 20)
	cur := Clone(old)
	last := cur[len(cur)-1]
	last.Apply(agent.Event{
		Type:    agent.TextDelta,
		Segment: last.Segments[len(last.Segments)-1].ID,
		Text:    "streaming delta chunk of text\n",
		Time:    time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC),
	})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = Diff(old, cur)
	}
}

func BenchmarkApplyStreamTick(b *testing.B) {
	old := makeConversationTurns(30, 20)
	cur := Clone(old)
	last := cur[len(cur)-1]
	last.Apply(agent.Event{
		Type:    agent.TextDelta,
		Segment: last.Segments[len(last.Segments)-1].ID,
		Text:    "streaming delta chunk of text\n",
		Time:    time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC),
	})
	patch, _ := Diff(old, cur)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		dst := Clone(old)
		b.StartTimer()
		_ = Apply(dst, patch)
	}
}

func BenchmarkFromHistory(b *testing.B) {
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	events := make([]agent.Event, 0, 1000)
	for i := range 50 {
		ts := base.Add(time.Duration(i) * time.Minute)
		events = append(events, agent.Event{Type: agent.UserMessage, Text: fmt.Sprintf("Turn %d request", i), Time: ts})
		for j := range 6 {
			seg := fmt.Sprintf("h-%d-%d", i, j)
			events = append(events,
				agent.Event{Type: agent.ToolStart, Segment: seg, Tool: "read", Preview: "file.go", Time: ts},
				agent.Event{Type: agent.ToolEnd, Segment: seg, Tool: "read", Text: "package main\nfunc main() {}\n", Time: ts},
			)
		}
		events = append(events,
			agent.Event{Type: agent.TextDone, Segment: fmt.Sprintf("t-%d", i), Text: "Done with changes.", Time: ts.Add(10 * time.Second)},
			agent.Event{Type: agent.Usage, Input: 12000, Output: 400, Time: ts.Add(10 * time.Second)},
		)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = FromHistory(events)
	}
}
