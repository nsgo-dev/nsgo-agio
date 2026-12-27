package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	agio "github.com/nsgo-dev/nsgo-agio"
	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo-agio/transcript"
)

// Client mirrors a served backend. It is an agio.Backend: its requests go
// to the server, and its state follows the server's publications.
type Client struct {
	peer *Peer

	mu        sync.Mutex
	state     agio.State
	convByID  map[string]*agio.Conversation
	turns     map[string][]*transcript.Turn
	turnsSnap map[string][]*transcript.Turn
	turnsRev  map[string]uint64
	revSeq    uint64
	watchers  map[int]func()
	nextWatch int
}

var (
	_ agio.QueueController = (*Client)(nil)
	_ agio.StateReader     = (*Client)(nil)
)

// Dial connects to a server listening on addr over TCP.
func Dial(addr, token string) (*Client, error) {
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	c, err := Connect(conn, token)
	if err != nil {
		conn.Close()
	}
	return c, err
}

// Connect opens a session with the server on conn.
func Connect(conn io.ReadWriteCloser, token string) (*Client, error) {
	c := &Client{
		convByID: map[string]*agio.Conversation{},
		turns:    map[string][]*transcript.Turn{},
		turnsRev: map[string]uint64{},
		watchers: map[int]func(){},
		state:    agio.State{Discovering: true},
	}
	c.peer = NewPeer(conn, c)
	var w Welcome
	if err := c.call(MethodHello, Hello{Version: Version, Token: token}, &w); err != nil {
		c.peer.Close()
		return nil, err
	}
	if w.Version != Version {
		c.peer.Close()
		return nil, fmt.Errorf("the server speaks protocol %d, this client %d", w.Version, Version)
	}
	go func() {
		<-c.peer.Done()
		c.mu.Lock()
		c.state.Err = "disconnected"
		if err := c.peer.Err(); err != nil && !errors.Is(err, ErrClosed) {
			c.state.Err += ": " + err.Error()
		}
		c.mu.Unlock()
		c.notify()
	}()
	return c, nil
}

// Done closes once the connection has ended.
func (c *Client) Done() <-chan struct{} { return c.peer.Done() }

func (c *Client) call(method string, params, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return c.peer.Call(ctx, method, params, result)
}

// State implements agio.Backend.
func (c *Client) State() agio.State {
	return c.snapshotState(true)
}

// StateSummary implements agio.StateReader.
func (c *Client) StateSummary() agio.State {
	return c.snapshotState(false)
}

func (c *Client) snapshotTurnsLocked(id string) []*transcript.Turn {
	turns := c.turns[id]
	if len(turns) == 0 {
		return []*transcript.Turn{}
	}
	if snap, ok := c.turnsSnap[id]; ok {
		return snap
	}
	snap := transcript.Clone(turns)
	if c.turnsSnap == nil {
		c.turnsSnap = make(map[string][]*transcript.Turn, len(c.turns))
	}
	c.turnsSnap[id] = snap
	return snap
}

func (c *Client) snapshotState(withTurns bool) agio.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state
	n := len(c.state.Conversations)
	s.Conversations = make([]*agio.Conversation, n)
	if n == 0 {
		return s
	}
	convsBuf := make([]agio.Conversation, n)
	lastTurnCount := 0
	for _, conv := range c.state.Conversations {
		if conv.LastTurn != nil {
			lastTurnCount++
		}
	}
	var lastTurnsBuf []agio.TurnSummary
	if lastTurnCount > 0 {
		lastTurnsBuf = make([]agio.TurnSummary, lastTurnCount)
	}
	ltIdx := 0
	for i, conv := range c.state.Conversations {
		cp := &convsBuf[i]
		*cp = *conv
		cp.Earlier = slices.Clone(conv.Earlier)
		if conv.LastTurn != nil {
			lastTurnsBuf[ltIdx] = *conv.LastTurn
			cp.LastTurn = &lastTurnsBuf[ltIdx]
			ltIdx++
		}
		if len(conv.Queued) > 0 {
			cp.Queued = make([]agio.QueuedMessage, len(conv.Queued))
			for j, q := range conv.Queued {
				q.Files = slices.Clone(q.Files)
				cp.Queued[j] = q
			}
		}
		if rev, ok := c.turnsRev[conv.ID]; ok {
			cp.TurnsRev = rev
		}
		if withTurns {
			cp.Turns = c.snapshotTurnsLocked(conv.ID)
		} else {
			cp.Turns = nil
		}
		s.Conversations[i] = cp
	}
	return s
}

// ConversationTurns implements agio.StateReader.
func (c *Client) ConversationTurns(id string, sinceRev uint64) (dir string, rev uint64, turns []*transcript.Turn, changed, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv := c.findLocked(id)
	if conv == nil {
		return "", 0, nil, false, false
	}
	rev = conv.TurnsRev
	if r, has := c.turnsRev[id]; has {
		rev = r
	}
	if rev == sinceRev {
		return conv.Dir, rev, nil, false, true
	}
	return conv.Dir, rev, c.snapshotTurnsLocked(id), true, true
}

func (c *Client) findLocked(id string) *agio.Conversation {
	if c.convByID != nil {
		return c.convByID[id]
	}
	return c.state.Conversation(id)
}

// Watch implements agio.Backend.
func (c *Client) Watch(fn func()) (stop func()) {
	c.mu.Lock()
	id := c.nextWatch
	c.nextWatch++
	c.watchers[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.watchers, id)
		c.mu.Unlock()
	}
}

func (c *Client) notify() {
	c.mu.Lock()
	fns := make([]func(), 0, len(c.watchers))
	for _, fn := range c.watchers {
		fns = append(fns, fn)
	}
	c.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// Create implements agio.Backend. The answer comes before the
// publication showing the conversation, which it waits for.
func (c *Client) Create(o agio.Create) (string, error) {
	shown := make(chan struct{}, 1)
	stop := c.Watch(func() {
		select {
		case shown <- struct{}{}:
		default:
		}
	})
	defer stop()
	var ref Ref
	if err := c.call(MethodCreate, o, &ref); err != nil {
		return "", err
	}
	timeout := time.After(callTimeout)
	for {
		c.mu.Lock()
		ok := c.state.Conversation(ref.ID) != nil
		c.mu.Unlock()
		if ok {
			return ref.ID, nil
		}
		select {
		case <-shown:
		case <-c.peer.Done():
			return "", ErrClosed
		case <-timeout:
			// Removed before it was published; there is nothing to wait for.
			return ref.ID, nil
		}
	}
}

// Send implements agio.Backend.
func (c *Client) Send(id string, m agio.Message) error {
	return c.call(MethodSend, Send{ID: id, Message: m}, nil)
}

// Stop implements agio.Backend.
func (c *Client) Stop(id string) error { return c.call(MethodStop, Ref{ID: id}, nil) }

// CancelQueued implements agio.QueueController.
func (c *Client) CancelQueued(id, messageID string) error {
	return c.call(MethodCancelQueued, CancelQueued{ID: id, MessageID: messageID}, nil)
}

// Choose implements agio.Backend.
func (c *Client) Choose(id string, ch agio.Choice) error {
	return c.call(MethodChoose, Choose{ID: id, Choice: ch}, nil)
}

// Remove implements agio.Backend.
func (c *Client) Remove(id string) error { return c.call(MethodRemove, Ref{ID: id}, nil) }

// Discover implements agio.Backend.
func (c *Client) Discover() { go c.call(MethodDiscover, nil, nil) }

// Enable implements agio.Backend.
func (c *Client) Enable(tool agent.Tool, on bool) error {
	return c.call(MethodEnable, Enable{Tool: tool, On: on}, nil)
}

// EnableModels implements agio.Backend.
func (c *Client) EnableModels(keys []string, on bool) error {
	return c.call(MethodEnableModels, EnableModels{Keys: keys, On: on}, nil)
}

// RefreshQuota implements agio.Backend.
func (c *Client) RefreshQuota(p quota.Provider) {
	go c.call(MethodRefreshQuota, Quota{Provider: p}, nil)
}

// Close implements agio.Backend: it disconnects, leaving the server's
// agents running.
func (c *Client) Close() error { return c.peer.Close() }

// Request implements Handler; servers send none.
func (c *Client) Request(method string, _ json.RawMessage, reply func(any, error)) {
	reply(nil, errors.New("unknown request "+method))
}

// Event implements Handler: it applies a state publication.
func (c *Client) Event(method string, params json.RawMessage) {
	if method != EventState {
		return
	}
	var st State
	if json.Unmarshal(params, &st) != nil {
		return
	}
	c.mu.Lock()
	if st.Reset {
		c.turns = map[string][]*transcript.Turn{}
		c.turnsSnap = nil
		c.turnsRev = map[string]uint64{}
	}
	if st.Head != nil {
		c.state.Discovering, c.state.Tools, c.state.Quotas, c.state.LastModel = st.Head.Discovering, st.Head.Tools, st.Head.Quotas, st.Head.LastModel
	}
	if st.Conversations != nil {
		c.state.Conversations = *st.Conversations
		live := make(map[string]*agio.Conversation, len(c.state.Conversations))
		for _, conv := range c.state.Conversations {
			live[conv.ID] = conv
		}
		c.convByID = live
		for id := range c.turns {
			if _, ok := live[id]; !ok {
				delete(c.turns, id)
				delete(c.turnsSnap, id)
				delete(c.turnsRev, id)
			}
		}
	}
	if len(st.Turns) > 0 {
		if c.turnsRev == nil {
			c.turnsRev = map[string]uint64{}
		}
		for id, p := range st.Turns {
			c.turns[id] = transcript.Apply(c.turns[id], p)
			delete(c.turnsSnap, id)
			c.revSeq++
			c.turnsRev[id] = c.revSeq
		}
	}
	c.mu.Unlock()
	c.notify()
}

// Stream implements Handler; servers send none.
func (c *Client) Stream(uint64, []byte) {}
