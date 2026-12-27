package pi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// SessionHistory is the active branch of a saved session.
type SessionHistory struct {
	Name     string
	Messages []Message
}

// ReadSession reads a session JSONL file and returns the messages from the
// root to the current leaf, the last appended entry. Abandoned branches and
// metadata entries are omitted; malformed lines are skipped.
func ReadSession(path string) (SessionHistory, error) {
	f, err := os.Open(path)
	if err != nil {
		return SessionHistory{}, err
	}
	defer f.Close()
	return parseSession(f)
}

func parseSession(r io.Reader) (SessionHistory, error) {
	type entry struct {
		Type     string   `json:"type"`
		ID       string   `json:"id"`
		ParentID *string  `json:"parentId"`
		Message  *Message `json:"message"`
		Name     *string  `json:"name"`
	}
	var history SessionHistory
	byID := map[string]*entry{}
	leaf := ""
	br := bufio.NewReaderSize(r, 64*1024)
	var overflow bytes.Buffer
	for {
		line, err := readLine(br, &overflow)
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var e entry
			if json.Unmarshal(line, &e) == nil && e.ID != "" && e.Type != "session" {
				byID[e.ID] = &e
				leaf = e.ID
				if e.Type == "session_info" && e.Name != nil {
					history.Name = *e.Name
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return history, err
		}
	}
	var chain []*entry
	for id, seen := leaf, make(map[string]struct{}, len(byID)); id != ""; {
		if _, dup := seen[id]; dup {
			break
		}
		seen[id] = struct{}{}
		e := byID[id]
		if e == nil {
			break
		}
		chain = append(chain, e)
		if e.ParentID == nil {
			break
		}
		id = *e.ParentID
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if e := chain[i]; e.Type == "message" && e.Message != nil {
			history.Messages = append(history.Messages, *e.Message)
		}
	}
	return history, nil
}

// readSessionEvents stream-parses a session JSONL file into settled events
// along the active branch without retaining raw messages or unbounded tool
// results across the whole file.
func readSessionEvents(path string) ([]agent.Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseSessionEvents(f)
}

func parseSessionEvents(r io.Reader) ([]agent.Event, error) {
	type entry struct {
		Type     string   `json:"type"`
		ID       string   `json:"id"`
		ParentID *string  `json:"parentId"`
		Message  *Message `json:"message"`
	}
	type historyNode struct {
		parent string
		events []agent.Event
	}
	byID := map[string]historyNode{}
	leaf := ""
	br := bufio.NewReaderSize(r, 64*1024)
	var overflow bytes.Buffer
	for {
		line, err := readLine(br, &overflow)
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var e entry
			if json.Unmarshal(line, &e) == nil && e.ID != "" && e.Type != "session" {
				node := historyNode{}
				if e.ParentID != nil {
					node.parent = *e.ParentID
				}
				if e.Type == "message" && e.Message != nil {
					prefix := e.ID + "-"
					node.events = messageHistoryEvents(e.Message, func(index int) string { return prefix + strconv.Itoa(index) })
				}
				byID[e.ID] = node
				leaf = e.ID
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	var chain [][]agent.Event
	totalEvents := 0
	for id, seen := leaf, make(map[string]struct{}, len(byID)); id != ""; {
		if _, dup := seen[id]; dup {
			break
		}
		seen[id] = struct{}{}
		node, ok := byID[id]
		if !ok {
			break
		}
		if len(node.events) > 0 {
			chain = append(chain, node.events)
			totalEvents += len(node.events)
		}
		id = node.parent
	}
	if totalEvents == 0 {
		return nil, nil
	}
	events := make([]agent.Event, 0, totalEvents)
	for i := len(chain) - 1; i >= 0; i-- {
		events = append(events, chain[i]...)
	}
	return events, nil
}

func messageHistoryEvents(m *Message, segment func(int) string) []agent.Event {
	switch m.Role {
	case "user":
		return []agent.Event{{Type: agent.UserMessage, Text: m.Content.Text(), Time: time.UnixMilli(m.Timestamp)}}
	case "assistant":
		return assistantEvents(m, segment, 0)
	case "toolResult":
		return []agent.Event{{Type: agent.ToolEnd, Segment: m.ToolCallID, Tool: m.ToolName, Text: transcript.BoundOutput(m.Content.Text()), Failed: m.IsError}}
	}
	return nil
}
