package main

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MikeChongCan/fleet-central/internal/ws"
)

// Cmd is the single command vocabulary shared by the HTTP RPC endpoint and the
// Rex uplink. Every HTTP route is a thin wrapper over it.
type Cmd struct {
	Type      string     `json:"type"`          // list|get|spawn|input|resize|kill|remove|text|replay|wait
	Req       string     `json:"req,omitempty"` // echoed back in uplink replies
	ID        string     `json:"id,omitempty"`  // session id or name
	Spawn     *SpawnOpts `json:"spawn,omitempty"`
	Text      string     `json:"text,omitempty"`
	Keys      []string   `json:"keys,omitempty"`
	DataB64   string     `json:"data_b64,omitempty"`
	Submit    bool       `json:"submit,omitempty"`
	Cols      uint16     `json:"cols,omitempty"`
	Rows      uint16     `json:"rows,omitempty"`
	Signal    string     `json:"signal,omitempty"`
	Lines     int        `json:"lines,omitempty"`
	Bytes     int        `json:"bytes,omitempty"`
	Until     string     `json:"until,omitempty"`
	TimeoutMs int        `json:"timeout_ms,omitempty"`
}

func (m *Manager) Exec(c Cmd) (any, error) {
	switch c.Type {
	case "list":
		return m.List(), nil
	case "spawn":
		if c.Spawn == nil {
			return nil, errors.New("spawn: missing spawn options")
		}
		s, err := m.Spawn(*c.Spawn)
		if err != nil {
			return nil, err
		}
		return s.Info(), nil
	case "remove":
		return map[string]bool{"ok": true}, m.Remove(c.ID)
	case "wait":
		to := time.Duration(c.TimeoutMs) * time.Millisecond
		return m.Wait(c.ID, c.Until, to)
	case "open":
		// open launches host programs, so it is served only on the unix
		// socket (POST /v1/sessions/{id}/open), never on /v1/rpc or the uplink.
		return nil, errors.New("open is only served on the unix socket")
	}
	s, err := m.Get(c.ID)
	if err != nil {
		return nil, err
	}
	switch c.Type {
	case "get":
		return s.Info(), nil
	case "input":
		var data []byte
		if c.DataB64 != "" {
			if data, err = base64.StdEncoding.DecodeString(c.DataB64); err != nil {
				return nil, fmt.Errorf("data_b64: %w", err)
			}
		}
		return map[string]bool{"ok": true}, s.SendInput(data, c.Text, c.Keys, c.Submit)
	case "resize":
		return map[string]bool{"ok": true}, s.Resize(c.Cols, c.Rows, false)
	case "kill":
		if c.Signal == "" {
			s.Kill()
			return map[string]bool{"ok": true}, nil
		}
		sig, err := parseSignal(c.Signal)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, s.Signal(sig)
	case "text":
		return map[string]string{"text": s.Text(c.Lines)}, nil
	case "replay":
		n := c.Bytes
		if n <= 0 {
			n = 64 * 1024
		}
		info := s.Info()
		return map[string]any{"data_b64": base64.StdEncoding.EncodeToString(s.Replay(n)), "offset_end": info.Bytes}, nil
	}
	return nil, fmt.Errorf("unknown command type %q", c.Type)
}

// inputBytes validates an input command and returns the bytes it writes,
// in order: data_b64, text, keys, then Enter if submit.
func inputBytes(c Cmd) ([]byte, error) {
	var b []byte
	if c.DataB64 != "" {
		d, err := base64.StdEncoding.DecodeString(c.DataB64)
		if err != nil {
			return nil, fmt.Errorf("data_b64: %w", err)
		}
		b = append(b, d...)
	}
	b = append(b, c.Text...)
	for _, k := range c.Keys {
		kb, err := keyBytes(k)
		if err != nil {
			return nil, err
		}
		b = append(b, kb...)
	}
	if c.Submit {
		b = append(b, '\r')
	}
	return b, nil
}

func parseSignal(n string) (syscall.Signal, error) {
	switch strings.TrimPrefix(strings.ToUpper(n), "SIG") {
	case "INT":
		return syscall.SIGINT, nil
	case "TERM":
		return syscall.SIGTERM, nil
	case "KILL":
		return syscall.SIGKILL, nil
	case "HUP":
		return syscall.SIGHUP, nil
	case "QUIT":
		return syscall.SIGQUIT, nil
	}
	return 0, fmt.Errorf("unsupported signal %q", n)
}

// ---------- HTTP ----------

type API struct {
	m     *Manager
	token string
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *API) run(w http.ResponseWriter, c Cmd) {
	res, err := a.m.Exec(c)
	if err != nil {
		code := http.StatusBadRequest
		if strings.HasPrefix(err.Error(), "no session") {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func decode(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil || len(b) == 0 {
		return err
	}
	return json.Unmarshal(b, v)
}

func qint(r *http.Request, k string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(k)); err == nil {
		return v
	}
	return def
}

// daemonFeatures are the spawn fields this daemon understands. The CLI reads
// them from /v1/health: an older daemon has none and silently ignores
// SpawnOpts.Profile, Account and Unset. "mirror_skip": it honors
// SpawnOpts.MirrorSkip. "viewer": it honors attach viewer=1.
var daemonFeatures = []string{"profiles", "account", "unset", "mirror_skip", "viewer"}

// Handler returns the route table. requireToken is true for the TCP listener
// (Rex, browsers); the unix socket is protected by file permissions.
func (a *API) Handler(requireToken bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": version, "features": daemonFeatures})
	})
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, r *http.Request) { a.run(w, Cmd{Type: "list"}) })
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var o SpawnOpts
		if err := decode(r, &o); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		a.run(w, Cmd{Type: "spawn", Spawn: &o})
	})
	mux.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.run(w, Cmd{Type: "get", ID: r.PathValue("id")})
	})
	mux.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.run(w, Cmd{Type: "remove", ID: r.PathValue("id")})
	})
	for _, t := range []string{"input", "resize", "kill", "wait"} {
		t := t
		mux.HandleFunc("POST /v1/sessions/{id}/"+t, func(w http.ResponseWriter, r *http.Request) {
			var c Cmd
			if err := decode(r, &c); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			c.Type, c.ID = t, r.PathValue("id")
			a.run(w, c)
		})
	}
	mux.HandleFunc("GET /v1/sessions/{id}/text", func(w http.ResponseWriter, r *http.Request) {
		s, err := a.m.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": err.Error()})
			return
		}
		if r.URL.Query().Get("format") == "json" {
			writeJSON(w, 200, map[string]string{"text": s.Text(qint(r, "lines", 50))})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, s.Text(qint(r, "lines", 50))+"\n")
	})
	mux.HandleFunc("GET /v1/sessions/{id}/replay", func(w http.ResponseWriter, r *http.Request) {
		s, err := a.m.Get(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(s.Replay(qint(r, "bytes", 64*1024)))
	})
	mux.HandleFunc("GET /v1/sessions/{id}/attach", a.attach)
	if !requireToken {
		// unix socket only: it launches host programs (hc, rex, herdr)
		mux.HandleFunc("POST /v1/sessions/{id}/open", a.open)
	}
	mux.HandleFunc("GET /v1/events", a.events)
	mux.HandleFunc("POST /v1/rpc", func(w http.ResponseWriter, r *http.Request) {
		var c Cmd
		if err := decode(r, &c); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		a.run(w, c)
	})
	if !requireToken {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.URL.Query().Get("token")
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			got = strings.TrimPrefix(h, "Bearer ")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or bad token"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// attach: bidirectional terminal stream.
//
//	server→client binary = raw PTY bytes;  client→server binary = keystrokes
//	text frames = JSON control: {"type":"resize","cols":..,"rows":..}
//	              server sends {"type":"hello",session}, {"type":"status",...}, {"type":"exit","code":N}
//
// Query: replay=<bytes> (default 65536), passive=1 (never resizes),
// viewer=1 (background view: owns the size only after it typed), cols, rows.
func (a *API) attach(w http.ResponseWriter, r *http.Request) {
	s, err := a.m.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	passive := r.URL.Query().Get("passive") == "1"
	viewer := r.URL.Query().Get("viewer") == "1"
	snap, sb, st, aerr := s.AttachViewer(qint(r, "replay", 64*1024), passive, viewer, uint16(qint(r, "cols", 0)), uint16(qint(r, "rows", 0)))
	hello, _ := json.Marshal(map[string]any{"type": "hello", "session": s.Info()})
	_ = conn.WriteText(hello)
	if len(snap) > 0 {
		_ = conn.WriteBinary(snap)
	}
	if aerr != nil { // already exited: show scrollback + exit
		info := s.Info()
		msg, _ := json.Marshal(map[string]any{"type": "exit", "code": info.ExitCode})
		_ = conn.WriteText(msg)
		conn.Close(1000, "exited")
		return
	}
	// The initial status comes after the replay and before any live byte.
	_ = conn.WriteText(statusJSON(st, s.Agent))
	if !sb.passive {
		// Elect in the background: an input write that holds sizeMu can
		// block while the child does not read, and the output pump below
		// must start anyway. A passive viewer never changes the owner.
		go s.attached(sb)
	}

	readerDone := make(chan struct{})
	go func() {
		defer s.Detach(sb)      // runs second
		defer close(readerDone) // runs first, so the writer knows why ch closed
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch op {
			case ws.OpBin:
				if s.InputFrom(sb, !isTerminalReply(data), func() error { return s.Write(data) }) != nil {
					return
				}
			case ws.OpText:
				var c Cmd
				if json.Unmarshal(data, &c) != nil {
					continue
				}
				switch c.Type {
				case "resize":
					s.ResizeFrom(sb, c.Cols, c.Rows)
				case "input":
					c.ID = s.ID
					b, err := inputBytes(c)
					if err != nil || len(b) == 0 {
						continue // invalid or empty: no write, no ownership change
					}
					_ = s.InputFrom(sb, !isTerminalReply(b), func() error { _, err := a.m.Exec(c); return err })
				}
			}
		}
	}()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case m, ok := <-sb.ch:
			if !ok {
				select {
				case <-readerDone:
					conn.Close(1000, "")
					return
				default:
				}
				info := s.Info()
				if info.Exited {
					msg, _ := json.Marshal(map[string]any{"type": "exit", "code": info.ExitCode})
					_ = conn.WriteText(msg)
					conn.Close(1000, "exited")
				} else {
					msg, _ := json.Marshal(map[string]any{"type": "overflow"})
					_ = conn.WriteText(msg)
					conn.Close(1011, "client too slow; reattach")
				}
				return
			}
			if m.status != nil {
				_ = conn.WriteText(statusJSON(*m.status, s.Agent))
				continue
			}
			if conn.WriteBinary(m.data) != nil {
				s.Detach(sb)
				conn.Close(1011, "")
				return
			}
		case <-ping.C:
			_ = conn.Ping()
		}
	}
}

// statusJSON is the attach "status" message. source and osc are additions:
// an old client ignores them, and a new client treats a missing source as
// heuristic.
func statusJSON(st statusMsg, agent string) []byte {
	m := map[string]any{"type": "status", "status": st.Status, "agent": agent, "source": st.Source}
	if st.OSC != "" {
		m["osc"] = st.OSC
	}
	b, _ := json.Marshal(m)
	return b
}

// open opens a session in hosts: {"targets":["hc","rex"],"focus":true}.
func (a *API) open(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Targets []string `json:"targets"`
		Focus   *bool    `json:"focus"`
		// the caller's HERDR_SOCKET_PATH, used for the herdr target only
		HerdrSocket *string `json:"herdr_socket,omitempty"` // nil = old client: daemon's own
	}
	if err := decode(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Targets) == 0 {
		writeJSON(w, 400, map[string]string{"error": "open: no targets (use hc, rex or herdr)"})
		return
	}
	s, err := a.m.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	if s.Info().Exited {
		writeJSON(w, 400, map[string]string{"error": "session " + s.Name + " has exited"})
		return
	}
	focus := req.Focus == nil || *req.Focus
	writeJSON(w, 200, a.m.OpenWith(s, req.Targets, focus, req.HerdrSocket))
}

// events: Server-Sent Events stream of lifecycle + status changes.
func (a *API) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	ch, unsub := a.m.SubscribeEvents()
	defer unsub()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	snap, _ := json.Marshal(map[string]any{"type": "snapshot", "sessions": a.m.List()})
	fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", snap)
	fl.Flush()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
			fl.Flush()
		case <-t.C:
			io.WriteString(w, ": ping\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" {
			log.Printf("http %s %s", r.Method, r.URL.Path)
		}
		h.ServeHTTP(w, r)
	})
}
