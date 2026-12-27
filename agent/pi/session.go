package pi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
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

var sessionReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(nil, 64*1024) },
}

type previewField string

func (p *previewField) UnmarshalJSON(data []byte) error {
	*p = previewField(agent.Preview(data))
	return nil
}

type sessionBlock struct {
	Type      string       `json:"type"`
	Text      string       `json:"text"`
	Thinking  string       `json:"thinking"`
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Arguments previewField `json:"arguments"`
}

type sessionContent struct {
	text   string
	blocks []sessionBlock
}

func (c *sessionContent) UnmarshalJSON(data []byte) error {
	for _, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			clear(c.blocks)
			c.blocks = c.blocks[:0]
			return json.Unmarshal(data, &c.text)
		default:
			c.text = ""
			clear(c.blocks)
			c.blocks = c.blocks[:0]
			return json.Unmarshal(data, &c.blocks)
		}
	}
	c.text = ""
	clear(c.blocks)
	c.blocks = c.blocks[:0]
	return nil
}

func (c *sessionContent) joinText(buf *strings.Builder) string {
	if len(c.blocks) == 0 {
		return c.text
	}
	var first string
	count := 0
	buf.Reset()
	for i := range c.blocks {
		if c.blocks[i].Type == "text" && c.blocks[i].Text != "" {
			switch count {
			case 0:
				first = c.blocks[i].Text
			case 1:
				buf.WriteString(first)
				buf.WriteByte('\n')
				buf.WriteString(c.blocks[i].Text)
			default:
				buf.WriteByte('\n')
				buf.WriteString(c.blocks[i].Text)
			}
			count++
		}
	}
	if count == 1 {
		return first
	}
	if count > 1 {
		return buf.String()
	}
	return ""
}

func parseSessionEvents(r io.Reader) ([]agent.Event, error) {
	type sessionMessage struct {
		Role         string         `json:"role"`
		Content      sessionContent `json:"content"`
		StopReason   string         `json:"stopReason"`
		ErrorMessage string         `json:"errorMessage"`
		Usage        Usage          `json:"usage"`
		Timestamp    int64          `json:"timestamp"`
		ToolCallID   string         `json:"toolCallId"`
		ToolName     string         `json:"toolName"`
		IsError      bool           `json:"isError"`
	}
	type entry struct {
		Type     string         `json:"type"`
		ID       string         `json:"id"`
		ParentID string         `json:"parentId"`
		Message  sessionMessage `json:"message"`
	}
	type historyNode struct {
		parent  string
		evStart int
		evLen   int
		visited bool
	}

	br := sessionReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	defer func() {
		br.Reset(nil)
		sessionReaderPool.Put(br)
	}()

	var overflow bytes.Buffer
	nodes := make([]historyNode, 0, 128)
	byID := make(map[string]int, 128)
	allEvents := make([]agent.Event, 0, 256)
	leaf := ""

	var e entry
	var textBuf strings.Builder
	for {
		line, err := readLine(br, &overflow)
		if line = bytes.TrimSpace(line); len(line) > 0 {
			clear(e.Message.Content.blocks)
			savedBlocks := e.Message.Content.blocks[:0]
			e = entry{}
			e.Message.Content.blocks = savedBlocks
			if json.Unmarshal(line, &e) == nil && e.ID != "" && e.Type != "session" {
				node := historyNode{parent: e.ParentID, evStart: len(allEvents)}
				if e.Type == "message" {
					m := &e.Message
					switch m.Role {
					case "user":
						allEvents = append(allEvents, agent.Event{
							Type: agent.UserMessage,
							Text: m.Content.joinText(&textBuf),
							Time: time.UnixMilli(m.Timestamp),
						})
					case "assistant":
						at := time.Time{}
						if m.Timestamp > 0 {
							at = time.UnixMilli(m.Timestamp)
						}
						if len(m.Content.blocks) > 0 {
							for i := range m.Content.blocks {
								b := &m.Content.blocks[i]
								switch b.Type {
								case "text":
									if b.Text != "" {
										allEvents = append(allEvents, agent.Event{Type: agent.TextDone, Segment: e.ID + "-" + strconv.Itoa(i), Text: b.Text, Time: at})
									}
								case "thinking":
									if b.Thinking != "" {
										allEvents = append(allEvents, agent.Event{Type: agent.ThinkingDone, Segment: e.ID + "-" + strconv.Itoa(i), Text: b.Thinking, Time: at})
									}
								case "toolCall":
									allEvents = append(allEvents, agent.Event{Type: agent.ToolStart, Segment: b.ID, Tool: b.Name, Preview: string(b.Arguments), Time: at})
								}
							}
						} else if m.Content.text != "" {
							allEvents = append(allEvents, agent.Event{Type: agent.TextDone, Segment: e.ID + "-0", Text: m.Content.text, Time: at})
						}
						switch m.StopReason {
						case "error":
							text := m.ErrorMessage
							if strings.TrimSpace(text) == "" {
								text = "error"
							}
							allEvents = append(allEvents, agent.Event{Type: agent.Error, Text: text, Time: at})
						case "aborted":
							allEvents = append(allEvents, agent.Event{Type: agent.Cancelled, Time: at})
						}
						u := &m.Usage
						tokens := u.ContextTokens()
						in := u.Input + u.CacheRead + u.CacheWrite
						out := u.Output
						if tokens > 0 || in > 0 || out > 0 {
							allEvents = append(allEvents, agent.Event{Type: agent.Usage, Tokens: tokens, Input: in, Cached: u.CacheRead, Output: out, Time: at})
						}
					case "toolResult":
						allEvents = append(allEvents, agent.Event{
							Type:    agent.ToolEnd,
							Segment: m.ToolCallID,
							Tool:    m.ToolName,
							Text:    transcript.BoundOutput(m.Content.joinText(&textBuf)),
							Failed:  m.IsError,
						})
					}
				}
				node.evLen = len(allEvents) - node.evStart
				byID[e.ID] = len(nodes)
				nodes = append(nodes, node)
				leaf = e.ID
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
