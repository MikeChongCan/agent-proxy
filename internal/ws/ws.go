// Package ws is a minimal, dependency-free RFC 6455 WebSocket implementation
// (server upgrade + client dial) — enough for fleet-central's attach streams and
// the Rex uplink. No extensions, no compression.
package ws

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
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

const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	OpCont  byte = 0
	OpText  byte = 1
	OpBin   byte = 2
	OpClose byte = 8
	OpPing  byte = 9
	OpPong  byte = 10
)

const maxMessage = 64 << 20

type Conn struct {
	c      net.Conn
	br     *bufio.Reader
	client bool
	wmu    sync.Mutex
	once   sync.Once
}

func accept(key string) string {
	h := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(h[:])
}

func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// IsUpgrade reports whether r is a WebSocket upgrade request.
func IsUpgrade(r *http.Request) bool {
	return headerHas(r.Header, "Connection", "upgrade") && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// Upgrade hijacks an HTTP request and completes the WebSocket handshake.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if !IsUpgrade(r) {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return nil, errors.New("not a websocket upgrade")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("hijack unsupported")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept(key) + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		conn.Close()
		return nil, err
	}
	return &Conn{c: conn, br: brw.Reader}, nil
}

// Dial performs a client handshake over an existing connection (TCP, TLS or unix).
func Dial(conn net.Conn, host, path string, hdr http.Header) (*Conn, error) {
	kb := make([]byte, 16)
	_, _ = rand.Read(kb)
	key := base64.StdEncoding.EncodeToString(kb)
	var sb strings.Builder
	fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, host, key)
	for k, vs := range hdr {
		for _, v := range vs {
			fmt.Fprintf(&sb, "%s: %s\r\n", k, v)
		}
	}
	sb.WriteString("\r\n")
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := conn.Write([]byte(sb.String())); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("websocket handshake: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != accept(key) {
		return nil, errors.New("websocket handshake: bad accept key")
	}
	_ = conn.SetDeadline(time.Time{})
	return &Conn{c: conn, br: br, client: true}, nil
}

// DialURL dials ws:// or wss:// URLs.
func DialURL(raw string, hdr http.Header) (*Conn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	host := u.Host
	var conn net.Conn
	d := &net.Dialer{Timeout: 10 * time.Second}
	switch u.Scheme {
	case "ws", "http":
		if u.Port() == "" {
			host += ":80"
		}
		conn, err = d.Dial("tcp", host)
	case "wss", "https":
		if u.Port() == "" {
			host += ":443"
		}
		conn, err = tls.DialWithDialer(d, "tcp", host, &tls.Config{ServerName: u.Hostname()})
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	path := u.RequestURI()
	c, err := Dial(conn, u.Host, path, hdr)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// WriteMessage sends one unfragmented frame. Safe for concurrent use.
func (c *Conn) WriteMessage(op byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|op)
	var mbit byte
	if c.client {
		mbit = 0x80
	}
	n := len(p)
	switch {
	case n < 126:
		hdr = append(hdr, mbit|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, mbit|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, mbit|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	frame := make([]byte, 0, len(hdr)+4+n)
	frame = append(frame, hdr...)
	if c.client {
		var mk [4]byte
		_, _ = rand.Read(mk[:])
		frame = append(frame, mk[:]...)
		for i := 0; i < n; i++ {
			frame = append(frame, p[i]^mk[i%4])
		}
	} else {
		frame = append(frame, p...)
	}
	_ = c.c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := c.c.Write(frame)
	return err
}

func (c *Conn) WriteText(p []byte) error   { return c.WriteMessage(OpText, p) }
func (c *Conn) WriteBinary(p []byte) error { return c.WriteMessage(OpBin, p) }

// ReadMessage returns the next complete data message. Pings are answered
// automatically. A close frame yields io.EOF.
func (c *Conn) ReadMessage() (byte, []byte, error) {
	var msgOp byte
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return 0, nil, err
		}
		fin := h[0]&0x80 != 0
		op := h[0] & 0x0f
		masked := h[1]&0x80 != 0
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return 0, nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxMessage || uint64(len(msg))+n > maxMessage {
			return 0, nil, errors.New("websocket message too large")
		}
		var mk [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mk[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mk[i%4]
			}
		}
		switch op {
		case OpPing:
			_ = c.WriteMessage(OpPong, payload)
			continue
		case OpPong:
			continue
		case OpClose:
			_ = c.WriteMessage(OpClose, payload)
			return OpClose, payload, io.EOF
		case OpCont:
			msg = append(msg, payload...)
		default:
			msgOp, msg = op, payload
		}
		if fin {
			return msgOp, msg, nil
		}
	}
}

// Close sends a close frame (best effort) and closes the socket.
func (c *Conn) Close(code uint16, reason string) error {
	var err error
	c.once.Do(func() {
		p := binary.BigEndian.AppendUint16(nil, code)
		p = append(p, reason...)
		_ = c.WriteMessage(OpClose, p)
		err = c.c.Close()
	})
	return err
}

func (c *Conn) Ping() error { return c.WriteMessage(OpPing, nil) }
