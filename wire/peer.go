package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	// maxPooledBuf caps buffers returned to encodePool / kept as Peer.rbuf.
	maxPooledBuf = 256 << 10
)

type pooledEncoder struct {
	buf *bytes.Buffer
	enc *json.Encoder
}

var encodePool = sync.Pool{
	New: func() any {
		buf := bytes.NewBuffer(make([]byte, 0, 1024))
		return &pooledEncoder{buf: buf, enc: json.NewEncoder(buf)}
	},
}

func getEncoder() *pooledEncoder {
	pe := encodePool.Get().(*pooledEncoder)
	pe.buf.Reset()
	return pe
}

func putEncoder(pe *pooledEncoder) {
	if pe.buf.Cap() <= maxPooledBuf {
		encodePool.Put(pe)
	}
}

// encodeJSON marshals v into pe without a trailing newline.
func encodeJSON(pe *pooledEncoder, v any) ([]byte, error) {
	if err := pe.enc.Encode(v); err != nil {
		return nil, err
	}
	b := pe.buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

type wireCall struct {
	ID     uint64 `json:"id,omitempty"`
	Method string `json:"method,omitempty"`
	Params any    `json:"params"`
}

type wireReply struct {
	ID     uint64 `json:"id,omitempty"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// maxFrame bounds one frame, which holds at most a state publication.
const maxFrame = 256 << 20

const (
	frameMessage byte = 1
	frameStream  byte = 2
)

// Message is a request when it has both ID and Method, its response when it
// has only ID, and an event when it has only Method.
type Message struct {
	ID     uint64          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Handler serves a peer's requests and events, in the order they arrive.
// Request answers once through reply, at once or later from any goroutine,
// so it must not block on the work itself; Event and Stream receive what
// has no answer.
type Handler interface {
	Request(method string, params json.RawMessage, reply func(result any, err error))
	Event(method string, params json.RawMessage)
	Stream(id uint64, data []byte)
}

// ErrClosed is returned by calls on a closed peer.
var ErrClosed = errors.New("connection closed")

// Peer is one end of a connection. Its handler sees requests, events and
// streams in the order they were sent.
type Peer struct {
	rwc     io.ReadWriteCloser
	r       *bufio.Reader
	wmu     sync.Mutex
	w       *bufio.Writer
	handler Handler

	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan Message
	err     error
	closed  atomic.Bool
	done    chan struct{}
}

// NewPeer starts reading rwc, delivering what arrives to h, until the
// connection closes.
func NewPeer(rwc io.ReadWriteCloser, h Handler) *Peer {
	p := &Peer{rwc: rwc, r: bufio.NewReaderSize(rwc, 64<<10), w: bufio.NewWriterSize(rwc, 64<<10), handler: h,
		pending: map[uint64]chan Message{}, done: make(chan struct{})}
	go p.read()
	return p
}

// Done closes once the connection has ended.
func (p *Peer) Done() <-chan struct{} { return p.done }

// Err is why the connection ended, once Done has closed.
func (p *Peer) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Close ends the connection.
func (p *Peer) Close() error {
	p.fail(ErrClosed)
	return nil
}

func (p *Peer) fail(err error) {
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return
	}
	p.err = err
	p.closed.Store(true)
	pending := p.pending
	p.pending = nil
	p.mu.Unlock()
	p.rwc.Close()
	for _, ch := range pending {
		close(ch)
	}
	close(p.done)
}

func (p *Peer) read() {
	var rbuf []byte
	for {
		kind, payload, err := readFrame(p.r, &rbuf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = ErrClosed
			}
			p.fail(err)
			return
		}
		switch kind {
		case frameStream:
			if len(payload) < 8 {
				p.fail(fmt.Errorf("short stream frame"))
				return
			}
			p.handler.Stream(binary.BigEndian.Uint64(payload), payload[8:])
		case frameMessage:
			var m Message
			if err := json.Unmarshal(payload, &m); err != nil {
				p.fail(fmt.Errorf("decode message: %w", err))
				return
			}
			p.dispatch(m)
		}
	}
}

func (p *Peer) dispatch(m Message) {
	switch {
	case m.ID != 0 && m.Method != "":
		var once sync.Once
		p.handler.Request(m.Method, m.Params, func(result any, err error) {
			once.Do(func() {
				pe := getEncoder()
				defer putEncoder(pe)
				var data []byte
				if err != nil {
					msg := err.Error()
					if msg == "" {
						msg = "error"
					}
					data, _ = encodeJSON(pe, wireReply{ID: m.ID, Error: msg})
				} else {
					var encErr error
					data, encErr = encodeJSON(pe, wireReply{ID: m.ID, Result: result})
					if encErr != nil {
						pe.buf.Reset()
						data, _ = encodeJSON(pe, wireReply{ID: m.ID, Error: encErr.Error()})
					}
				}
				p.writeFrame(frameMessage, nil, data)
			})
		})
	case m.ID != 0:
		p.mu.Lock()
		ch := p.pending[m.ID]
		delete(p.pending, m.ID)
		p.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	case m.Method != "":
		p.handler.Event(m.Method, m.Params)
	}
}

// Call sends a request and waits for its response, decoding its result
// into result unless nil.
func (p *Peer) Call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, ch, err := p.send(method, params)
	if err != nil {
		return err
	}
	select {
	case m, ok := <-ch:
		return Decode(m, ok, result)
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return ctx.Err()
	}
}

// Send sends a request without waiting; its response arrives on the
// channel, which closes without one if the connection ends first.
func (p *Peer) Send(method string, params any) (<-chan Message, error) {
	_, ch, err := p.send(method, params)
	return ch, err
}

func (p *Peer) send(method string, params any) (uint64, <-chan Message, error) {
	ch := make(chan Message, 1)
	p.mu.Lock()
	if p.err != nil {
		err := p.err
		p.mu.Unlock()
		return 0, nil, err
	}
	p.next++
	id := p.next
	p.pending[id] = ch
	p.mu.Unlock()
	pe := getEncoder()
	data, err := encodeJSON(pe, wireCall{ID: id, Method: method, Params: params})
	if err != nil {
		putEncoder(pe)
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return 0, nil, err
	}
	err = p.writeFrame(frameMessage, nil, data)
	putEncoder(pe)
	if err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return 0, nil, err
	}
	return id, ch, nil
}

// Decode reads a response received from a channel of Send into result.
func Decode(m Message, ok bool, result any) error {
	if !ok {
		return ErrClosed
	}
	if m.Error != "" {
		return &RemoteError{Message: m.Error}
	}
	if result == nil || len(m.Result) == 0 {
		return nil
	}
	return json.Unmarshal(m.Result, result)
}

// RemoteError is an error the other end reported.
type RemoteError struct{ Message string }

func (e *RemoteError) Error() string { return e.Message }

// Notify sends an event.
func (p *Peer) Notify(method string, params any) error {
	pe := getEncoder()
	defer putEncoder(pe)
	data, err := encodeJSON(pe, wireCall{Method: method, Params: params})
	if err != nil {
		return err
	}
	return p.writeFrame(frameMessage, nil, data)
}

// WriteStream sends a chunk of stream id.
func (p *Peer) WriteStream(id uint64, data []byte) error {
	var head [8]byte
	binary.BigEndian.PutUint64(head[:], id)
	return p.writeFrame(frameStream, head[:], data)
}

func (p *Peer) writeFrame(kind byte, head, body []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if p.closed.Load() {
		return p.Err()
	}
	var prefix [5]byte
	binary.BigEndian.PutUint32(prefix[:4], uint32(len(head)+len(body)))
	prefix[4] = kind
	_, err := p.w.Write(prefix[:])
	if err == nil {
		_, err = p.w.Write(head)
	}
	if err == nil {
		_, err = p.w.Write(body)
	}
	if err == nil {
		err = p.w.Flush()
	}
	if err != nil {
		go p.fail(err)
	}
	return err
}

func readFrame(r *bufio.Reader, scratch *[]byte) (byte, []byte, error) {
	var prefix [5]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(prefix[:4])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("frame of %d bytes exceeds the limit", n)
	}
	kind := prefix[4]
	var payload []byte
	if kind == frameMessage && n <= maxPooledBuf {
		if uint32(cap(*scratch)) < n {
			*scratch = make([]byte, n)
		}
		payload = (*scratch)[:n]
	} else {
		payload = make([]byte, n)
	}
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return kind, payload, nil
}
