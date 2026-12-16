package builtin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsMagicGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSMessageBytes = 64 << 20 // 64 MiB

	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA
)

// wsHandshakeError is returned when the server answers a WebSocket upgrade
// request with a non-101 HTTP response.
type wsHandshakeError struct {
	Status     int
	Body       string
	RetryAfter string
}

func (e *wsHandshakeError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("websocket handshake failed (HTTP %d): %s", e.Status, e.Body)
	}
	return fmt.Sprintf("websocket handshake failed (HTTP %d)", e.Status)
}

// wsConn is a minimal, zero-dependency RFC 6455 WebSocket client connection.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	writeMu   sync.Mutex
	closeOnce sync.Once
	closed    bool
}

// dialWebSocket opens an RFC 6455 client connection to rawURL (accepting http,
// https, ws, or wss schemes), inheriting TLS settings from httpCli when present.
func dialWebSocket(ctx context.Context, rawURL string, headers http.Header, httpCli *http.Client) (*wsConn, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid websocket url: %w", err)
	}
	useTLS := false
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		useTLS = false
	case "https", "wss":
		useTLS = true
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if useTLS {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)

	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	var conn net.Conn = rawConn
	if useTLS {
		var tlsCfg *tls.Config
		if httpCli != nil {
			if tr, ok := httpCli.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
				tlsCfg = tr.TLSClientConfig.Clone()
			}
		}
		if tlsCfg == nil {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
		// WebSocket upgrade runs over HTTP/1.1.
		tlsCfg.NextProtos = []string{"http/1.1"}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(nonce[:])

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	hostHeader := u.Host
	if hostHeader == "" {
		hostHeader = addr
	}

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", hostHeader)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		switch strings.ToLower(k) {
		case "host", "upgrade", "connection", "sec-websocket-key", "sec-websocket-version":
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	dummyReq := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, &wsHandshakeError{
			Status:     resp.StatusCode,
			Body:       string(body),
			RetryAfter: resp.Header.Get("Retry-After"),
		}
	}

	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") {
		_ = conn.Close()
		return nil, errors.New("websocket handshake missing Upgrade: websocket")
	}
	expected := computeWSAccept(wsKey)
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expected {
		_ = conn.Close()
		return nil, errors.New("websocket handshake invalid Sec-WebSocket-Accept")
	}

	// Clear handshake deadline; streaming reads are governed by ctx and stall watchdog.
	_ = conn.SetDeadline(time.Time{})

	return &wsConn{conn: conn, br: br}, nil
}

func computeWSAccept(key string) string {
	h := sha1.Sum([]byte(key + wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// SendJSON marshals v and sends it as a single masked RFC 6455 text frame.
// Used for response.create and prepared for Phase 4 response.steer messages.
func (w *wsConn) SendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.writeFrame(wsOpText, raw)
}

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.closed {
		return net.ErrClosed
	}

	n := len(payload)
	headerLen := 2 + 4 // 2-byte base header + 4-byte client mask key
	switch {
	case n >= 65536:
		headerLen += 8
	case n >= 126:
		headerLen += 2
	}

	frame := make([]byte, headerLen+n)
	frame[0] = 0x80 | (opcode & 0x0f) // FIN=1
	off := 2
	switch {
	case n < 126:
		frame[1] = 0x80 | byte(n)
	case n < 65536:
		frame[1] = 0x80 | 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(n))
		off = 4
	default:
		frame[1] = 0x80 | 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(n))
		off = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(frame[off:off+4], mask[:])
	off += 4

	for i := 0; i < n; i++ {
		frame[off+i] = payload[i] ^ mask[i&3]
	}

	_, err := w.conn.Write(frame)
	return err
}

// ReadMessage reads the next complete data message (text or binary),
// reassembling fragmented frames and automatically answering ping/close control
// frames per RFC 6455.
func (w *wsConn) ReadMessage() (byte, []byte, error) {
	var (
		msgOp byte
		buf   bytes.Buffer
		inMsg bool
	)
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return 0, nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)

		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > maxWSMessageBytes {
			_ = w.Close()
			return 0, nil, fmt.Errorf("websocket frame too large (%d bytes)", plen)
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return 0, nil, err
			}
		}

		payload := make([]byte, int(plen))
		if plen > 0 {
			if _, err := io.ReadFull(w.br, payload); err != nil {
				return 0, nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}

		// Control frames may arrive interleaved between data fragments.
		if opcode >= 0x8 {
			if !fin || plen > 125 {
				_ = w.Close()
				return 0, nil, errors.New("invalid websocket control frame")
			}
			switch opcode {
			case wsOpPing:
				_ = w.writeFrame(wsOpPong, payload)
			case wsOpPong:
				// Intentionally ignored; does not reset stream stall timer.
			case wsOpClose:
				var code uint16 = 1000
				reason := ""
				if len(payload) >= 2 {
					code = binary.BigEndian.Uint16(payload[:2])
					reason = string(payload[2:])
				}
				_ = w.writeClose(code)
				_ = w.conn.Close()
				if code == 1000 || code == 1001 || code == 1005 {
					return 0, nil, io.EOF
				}
				if reason != "" {
					return 0, nil, fmt.Errorf("websocket closed (%d: %s)", code, reason)
				}
				return 0, nil, fmt.Errorf("websocket closed (%d)", code)
			}
			continue
		}

		switch opcode {
		case wsOpText, wsOpBinary:
			if inMsg {
				return 0, nil, errors.New("unexpected new websocket data frame while fragmented message is active")
			}
			msgOp = opcode
			if fin {
				return msgOp, payload, nil
			}
			inMsg = true
			buf.Reset()
			buf.Write(payload)
		case wsOpContinuation:
			if !inMsg {
				return 0, nil, errors.New("unexpected websocket continuation frame")
			}
			if uint64(buf.Len())+plen > maxWSMessageBytes {
				_ = w.Close()
				return 0, nil, errors.New("websocket fragmented message exceeds maximum size")
			}
			buf.Write(payload)
			if fin {
				out := make([]byte, buf.Len())
				copy(out, buf.Bytes())
				return msgOp, out, nil
			}
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode 0x%x", opcode)
		}
	}
}

func (w *wsConn) writeClose(code uint16) error {
	var payload [2]byte
	binary.BigEndian.PutUint16(payload[:], code)
	_ = w.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return w.writeFrame(wsOpClose, payload[:])
}

// Close sends a normal close frame and closes the underlying network connection.
func (w *wsConn) Close() error {
	var err error
	w.closeOnce.Do(func() {
		_ = w.writeClose(1000)
		w.writeMu.Lock()
		w.closed = true
		w.writeMu.Unlock()
		err = w.conn.Close()
	})
	return err
}
