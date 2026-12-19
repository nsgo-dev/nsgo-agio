package wire

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder serves requests by method and records what else arrives.
type recorder struct {
	mu     sync.Mutex
	events []string
	stream []byte
	held   func(any, error)
	heldCh chan func(any, error)
}

func (r *recorder) Request(method string, params json.RawMessage, reply func(any, error)) {
	switch method {
	case "echo":
		var s string
		json.Unmarshal(params, &s)
		reply(s+"!", nil)
	case "fail":
		reply(nil, errors.New("no such thing"))
	case "later":
		// Answered from another goroutine, twice; only the first counts.
		go func() {
			reply("first", nil)
			reply("second", nil)
		}()
	case "hold":
		r.mu.Lock()
		r.held = reply
		ch := r.heldCh
		r.mu.Unlock()
		if ch != nil {
			ch <- reply
		}
	}
}

func (r *recorder) Event(method string, params json.RawMessage) {
	r.mu.Lock()
	r.events = append(r.events, method+string(params))
	r.mu.Unlock()
}

func (r *recorder) Stream(id uint64, data []byte) {
	r.mu.Lock()
	r.stream = append(r.stream, data...)
	r.mu.Unlock()
}

func pair(t *testing.T) (*Peer, *Peer, *recorder) {
	t.Helper()
	a, b := net.Pipe()
	server := &recorder{}
	client, srv := NewPeer(a, &recorder{}), NewPeer(b, server)
	t.Cleanup(func() { client.Close(); srv.Close() })
	return client, srv, server
}

func TestPeersExchangeRequestsEventsAndStreams(t *testing.T) {
	client, _, server := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got string
	if err := client.Call(ctx, "echo", "hi", &got); err != nil || got != "hi!" {
		t.Fatalf("echo: %q %v", got, err)
	}
	var remote *RemoteError
	if err := client.Call(ctx, "fail", nil, nil); !errors.As(err, &remote) || remote.Message != "no such thing" {
		t.Fatalf("remote error: %v", err)
	}
	if err := client.Call(ctx, "later", nil, &got); err != nil || got != "first" {
		t.Fatalf("deferred reply: %q %v", got, err)
	}
	// Events and streams arrive in the order sent, before a later reply.
	client.Notify("one", 1)
	client.WriteStream(7, []byte("out"))
	client.WriteStream(7, []byte("put"))
	client.Notify("two", 2)
	if err := client.Call(ctx, "echo", "", nil); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if strings.Join(server.events, ",") != "one1,two2" || string(server.stream) != "output" {
		t.Fatalf("events %v, stream %q", server.events, server.stream)
	}
}

func TestClosingEndsPendingCalls(t *testing.T) {
	client, srv, _ := pair(t)
	ch, err := client.Send("hold", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	select {
	case m, ok := <-ch:
		if err := Decode(m, ok, nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("pending call: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending call never ended")
	}
	select {
	case <-client.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the other end did not notice")
	}
	if _, err := client.Send("echo", ""); err == nil {
		t.Fatal("sent on a closed connection")
	}
}

func TestOversizedFrameEndsTheConnection(t *testing.T) {
	a, b := net.Pipe()
	p := NewPeer(b, &recorder{})
	defer p.Close()
	var prefix [5]byte
	binary.BigEndian.PutUint32(prefix[:4], maxFrame+1)
	prefix[4] = frameMessage
	go a.Write(prefix[:])
	select {
	case <-p.Done():
		if err := p.Err(); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("oversized frame accepted")
	}
}

func pendingCount(p *Peer) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}

func TestCallCancelCleansUpPendingAndIgnoresLateReply(t *testing.T) {
	client, _, server := pair(t)
	heldCh := make(chan func(any, error), 1)
	server.mu.Lock()
	server.heldCh = heldCh
	server.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		var got string
		errCh <- client.Call(ctx, "hold", nil, &got)
	}()

	var reply func(any, error)
	select {
	case reply = <-heldCh:
	case <-time.After(5 * time.Second):
		t.Fatal("server never received hold request")
	}
	if n := pendingCount(client); n != 1 {
		t.Fatalf("pending while in-flight = %d, want 1", n)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled call err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled call never returned")
	}
	if n := pendingCount(client); n != 0 {
		t.Fatalf("pending after cancel = %d, want 0", n)
	}

	// Send the late reply; a subsequent call verifies it was safely ignored.
	reply("late", nil)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	var got string
	if err := client.Call(checkCtx, "echo", "after", &got); err != nil || got != "after!" {
		t.Fatalf("echo after late reply: %q %v", got, err)
	}
	if n := pendingCount(client); n != 0 {
		t.Fatalf("pending after follow-up call = %d, want 0", n)
	}
}

func TestCallTimeoutCleansUpPendingAndIgnoresLateReply(t *testing.T) {
	client, _, server := pair(t)
	heldCh := make(chan func(any, error), 1)
	server.mu.Lock()
	server.heldCh = heldCh
	server.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var got string
	if err := client.Call(ctx, "hold", nil, &got); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed-out call err = %v, want context.DeadlineExceeded", err)
	}
	if n := pendingCount(client); n != 0 {
		t.Fatalf("pending after timeout = %d, want 0", n)
	}

	var reply func(any, error)
	select {
	case reply = <-heldCh:
	case <-time.After(5 * time.Second):
		t.Fatal("server never received hold request")
	}
	reply("late", nil)

	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	if err := client.Call(checkCtx, "echo", "ok", &got); err != nil || got != "ok!" {
		t.Fatalf("echo after late reply: %q %v", got, err)
	}
	if n := pendingCount(client); n != 0 {
		t.Fatalf("pending after follow-up call = %d, want 0", n)
	}
}

func TestCallWithCanceledContextDoesNotLeak(t *testing.T) {
	client, _, _ := pair(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var got string
	if err := client.Call(ctx, "echo", "hi", &got); !errors.Is(err, context.Canceled) {
		t.Fatalf("precanceled call err = %v, want context.Canceled", err)
	}
	if n := pendingCount(client); n != 0 {
		t.Fatalf("pending after precanceled call = %d, want 0", n)
	}
}

func TestCallCancelRacesWithReplyAndClose(t *testing.T) {
	t.Run("reply", func(t *testing.T) {
		const calls = 32
		client, srv, server := pair(t)
		heldCh := make(chan func(any, error), calls)
		server.mu.Lock()
		server.heldCh = heldCh
		server.mu.Unlock()

		stopReplier := make(chan struct{})
		replierDone := make(chan struct{})
		go func() {
			defer close(replierDone)
			for {
				select {
				case reply := <-heldCh:
					reply("late", nil)
				case <-stopReplier:
					return
				case <-srv.Done():
					return
				}
			}
		}()

		var wg sync.WaitGroup
		for range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithCancel(context.Background())
				go cancel()
				var got string
				err := client.Call(ctx, "hold", nil, &got)
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
		wg.Wait()
		close(stopReplier)
		<-replierDone

		if n := pendingCount(client); n != 0 {
			t.Fatalf("pending after racing calls = %d, want 0", n)
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer checkCancel()
		var got string
		if err := client.Call(checkCtx, "echo", "ok", &got); err != nil || got != "ok!" {
			t.Fatalf("echo after race: %q %v", got, err)
		}
	})

	t.Run("close", func(t *testing.T) {
		const calls = 16
		client, _, server := pair(t)
		heldCh := make(chan func(any, error), calls)
		server.mu.Lock()
		server.heldCh = heldCh
		server.mu.Unlock()

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				<-start
				go cancel()
				err := client.Call(ctx, "hold", nil, nil)
				if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
		close(start)
		client.Close()
		wg.Wait()
		<-client.Done()
		if n := pendingCount(client); n != 0 {
			t.Fatalf("pending after close race = %d, want 0", n)
		}
	})
}

type failingWriteConn struct {
	err    error
	closed chan struct{}
	once   sync.Once
}

func (c *failingWriteConn) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}

func (c *failingWriteConn) Write([]byte) (int, error) {
	return 0, c.err
}

func (c *failingWriteConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func TestSendWriteErrorCleansUpPending(t *testing.T) {
	writeErr := errors.New("write failed")
	p := NewPeer(&failingWriteConn{err: writeErr, closed: make(chan struct{})}, &recorder{})
	defer p.Close()

	if _, err := p.Send("echo", "hi"); !errors.Is(err, writeErr) {
		t.Fatalf("Send err = %v, want %v", err, writeErr)
	}
	if n := pendingCount(p); n != 0 {
		t.Fatalf("pending after write error = %d, want 0", n)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not close after write error")
	}
}
