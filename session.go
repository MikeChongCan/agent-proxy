package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MikeChongCan/agent-proxy/internal/pty"
)

// ---------- ring buffer (scrollback) ----------

type ring struct {
	buf   []byte
	total int64
}

func newRing(n int) *ring { return &ring{buf: make([]byte, n)} }

func (r *ring) Write(p []byte) {
	n := int64(len(r.buf))
	for len(p) > 0 {
		i := int(r.total % n)
		c := copy(r.buf[i:], p)
		p = p[c:]
		r.total += int64(c)
	}
}

func (r *ring) Tail(max int) []byte {
	n := int64(len(r.buf))
	have := r.total
	if have > n {
		have = n
	}
	if max <= 0 || int64(max) > have {
		max = int(have)
	}
	out := make([]byte, max)
	start := r.total - int64(max)
	for k := 0; k < max; {
		i := int((start + int64(k)) % n)
		k += copy(out[k:], r.buf[i:])
	}
	return out
}

// ---------- types ----------

type SpawnOpts struct {
	Name   string            `json:"name,omitempty"`
	Cmd    []string          `json:"cmd"`
	Cwd    string            `json:"cwd,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
	Cols   uint16            `json:"cols,omitempty"`
	Rows   uint16            `json:"rows,omitempty"`
	Mirror string            `json:"mirror,omitempty"` // "" = daemon default, "none", "herdr", "hc", "rex", or a list like "hc,rex"
	Origin string            `json:"origin,omitempty"` // free-form: "cli", "rex", "herdr-plugin"...
}

type SessionInfo struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Agent    string    `json:"agent"`
	Cmd      []string  `json:"cmd"`
	Cwd      string    `json:"cwd"`
	PID      int       `json:"pid"`
	Origin   string    `json:"origin,omitempty"`
	Created  time.Time `json:"created"`
	Status   string    `json:"status"` // working | idle | blocked | exited
	Exited   bool      `json:"exited"`
	ExitCode int       `json:"exit_code"`
	Cols     uint16    `json:"cols"`
	Rows     uint16    `json:"rows"`
	Clients  int       `json:"clients"`
	Bytes    int64     `json:"bytes"` // total output bytes so far (stream offset)
}

type Event struct {
	Type    string       `json:"type"` // session.created | session.status | session.exited | session.removed
	Session *SessionInfo `json:"session,omitempty"`
	Time    time.Time    `json:"time"`
}

type TapMsg struct {
	ID     string
	Offset int64
	Data   []byte
}

type sub struct {
	ch     chan []byte
	status chan string
}

type Session struct {
	ID, Name, Agent, Cwd, Origin string
	Cmd                          []string
	Created                      time.Time

	mgr  *Manager
	ptmx *os.File
	cmd  *exec.Cmd
	wmu  sync.Mutex

	mu         sync.Mutex
	ring       *ring
	subs       map[*sub]struct{}
	cols, rows uint16
	lastOut    time.Time
	status     string
	oscAuth    bool      // agent reports its own status via OSC 7501
	oscAt      time.Time // last OSC report
	oscTail    []byte
	exited     bool
	exitCode   int
	readDone   chan struct{}
	done       chan struct{}
}

func (s *Session) Info() *SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() *SessionInfo {
	pid := 0
	if s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	return &SessionInfo{
		ID: s.ID, Name: s.Name, Agent: s.Agent, Cmd: s.Cmd, Cwd: s.Cwd, PID: pid, Origin: s.Origin,
		Created: s.Created, Status: s.status, Exited: s.exited, ExitCode: s.exitCode,
		Cols: s.cols, Rows: s.rows, Clients: len(s.subs), Bytes: s.ring.total,
	}
}

// ---------- output path ----------

var oscStatusRe = regexp.MustCompile(`\x1b\]7501;([^\x07\x1b]*)(?:\x07|\x1b\\)`)

func (s *Session) readLoop() {
	defer close(s.readDone)
	buf := make([]byte, 32*1024)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			s.onOutput(data)
		}
		if err != nil {
			return
		}
	}
}

func (s *Session) onOutput(data []byte) {
	s.mu.Lock()
	off := s.ring.total
	s.ring.Write(data)
	s.lastOut = time.Now()
	s.scanOSCLocked(data)
	for sb := range s.subs {
		select {
		case sb.ch <- data:
		default: // slow consumer: drop it; it can reattach and replay
			s.dropLocked(sb)
		}
	}
	s.mu.Unlock()
	s.mgr.tap(TapMsg{ID: s.ID, Offset: off, Data: data})
}

// OSC 7501 "Program Status Protocol" (herdr-core): ESC ] 7501 ; state=blocked:app=x ST
func (s *Session) scanOSCLocked(data []byte) {
	if len(s.oscTail) == 0 && !containsByte(data, 0x1b) {
		return
	}
	b := append(s.oscTail, data...)
	ms := oscStatusRe.FindAllSubmatchIndex(b, -1)
	end := 0
	for _, m := range ms {
		end = m[1]
		for _, kv := range strings.Split(string(b[m[2]:m[3]]), ":") {
			if k, v, ok := strings.Cut(kv, "="); ok && k == "state" {
				s.oscAuth = true
				s.oscAt = time.Now()
				s.setStatusLocked(normalizeState(v))
			}
		}
	}
	rest := b[end:]
	if i := lastIndexByte(rest, 0x1b); i >= 0 && len(rest)-i < 256 {
		s.oscTail = append([]byte(nil), rest[i:]...)
	} else {
		s.oscTail = nil
	}
}

func normalizeState(v string) string {
	switch strings.ToLower(v) {
	case "working", "busy", "running":
		return "working"
	case "blocked", "needs_input", "waiting", "needs-you":
		return "blocked"
	case "idle", "done", "ready":
		return "idle"
	}
	return "unknown"
}

func (s *Session) setStatusLocked(st string) {
	if s.status == st || s.exited {
		return
	}
	s.status = st
	for sb := range s.subs {
		select {
		case sb.status <- st:
		default:
		}
	}
	info := s.infoLocked()
	go s.mgr.emit(Event{Type: "session.status", Session: info})
}

func (s *Session) dropLocked(sb *sub) {
	if _, ok := s.subs[sb]; ok {
		delete(s.subs, sb)
		close(sb.ch)
	}
}

// Attach registers a live subscriber and returns the scrollback tail atomically.
func (s *Session) Attach(replay int) ([]byte, *sub, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.ring.Tail(replay)
	if s.exited {
		return snap, nil, errExited
	}
	sb := &sub{ch: make(chan []byte, 1024), status: make(chan string, 8)}
	s.subs[sb] = struct{}{}
	return snap, sb, nil
}

func (s *Session) Detach(sb *sub) {
	s.mu.Lock()
	s.dropLocked(sb)
	s.mu.Unlock()
}

// ---------- input / control ----------

var errExited = errors.New("session has exited")

func (s *Session) Write(p []byte) error {
	s.mu.Lock()
	ex := s.exited
	s.mu.Unlock()
	if ex {
		return errExited
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.ptmx.Write(p)
	return err
}

// SendInput writes raw data, then text, then named keys, then (optionally) Enter.
func (s *Session) SendInput(data []byte, text string, keys []string, submit bool) error {
	if len(data) > 0 {
		if err := s.Write(data); err != nil {
			return err
		}
	}
	if text != "" {
		if err := s.Write([]byte(text)); err != nil {
			return err
		}
	}
	for _, k := range keys {
		b, err := keyBytes(k)
		if err != nil {
			return err
		}
		if err := s.Write(b); err != nil {
			return err
		}
	}
	if submit {
		// TUIs like Claude Code treat text+CR in one burst as a paste; a short gap
		// makes the CR register as a real Enter.
		time.Sleep(80 * time.Millisecond)
		return s.Write([]byte("\r"))
	}
	return nil
}

func (s *Session) Resize(cols, rows uint16, nudge bool) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.mu.Lock()
	same := s.cols == cols && s.rows == rows
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	if same && nudge && rows > 2 {
		// force a SIGWINCH so full-screen TUIs redraw for the new viewer
		_ = pty.SetSize(s.ptmx, cols, rows-1)
		time.Sleep(30 * time.Millisecond)
	}
	return pty.SetSize(s.ptmx, cols, rows)
}

func (s *Session) Signal(sig syscall.Signal) error {
	if s.cmd.Process == nil {
		return errors.New("no process")
	}
	// negative pid = whole process group (child is a session leader)
	if err := syscall.Kill(-s.cmd.Process.Pid, sig); err != nil {
		return s.cmd.Process.Signal(sig)
	}
	return nil
}

func (s *Session) Kill() {
	_ = s.Signal(syscall.SIGHUP)
	_ = s.Signal(syscall.SIGTERM)
	go func() {
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			_ = s.Signal(syscall.SIGKILL)
		}
	}()
}

func (s *Session) waitLoop() {
	err := s.cmd.Wait()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			} else {
				code = ee.ExitCode()
			}
		} else {
			code = -1
		}
	}
	select {
	case <-s.readDone:
	case <-time.After(2 * time.Second):
		_ = s.Signal(syscall.SIGKILL) // stray descendants holding the tty
	}
	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.status = "exited"
	for sb := range s.subs {
		s.dropLocked(sb)
	}
	info := s.infoLocked()
	s.mu.Unlock()
	_ = s.ptmx.Close()
	close(s.done)
	log.Printf("session %s (%s) exited code=%d", s.Name, s.ID, code)
	s.mgr.emit(Event{Type: "session.exited", Session: info})
}

func (s *Session) Text(lines int) string {
	s.mu.Lock()
	raw := s.ring.Tail(256 * 1024)
	s.mu.Unlock()
	txt := stripANSI(raw)
	ls := strings.Split(txt, "\n")
	for i := range ls {
		ls[i] = strings.TrimRight(ls[i], " \t")
	}
	for len(ls) > 0 && ls[len(ls)-1] == "" {
		ls = ls[:len(ls)-1]
	}
	if lines > 0 && len(ls) > lines {
		ls = ls[len(ls)-lines:]
	}
	return strings.Join(ls, "\n")
}

func (s *Session) Replay(n int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ring.Tail(n)
}

// ---------- manager ----------

type Config struct {
	Scrollback int
	IdleAfter  time.Duration
	Mirror     string
	HerdrBin   string
	HCBin      string
	RexBin     string
	RexSession string
	Self       string
}

type Manager struct {
	cfg      Config
	mu       sync.Mutex
	sessions map[string]*Session
	order    []string
	seq      int
	evSubs   map[chan Event]struct{}
	taps     map[chan TapMsg]struct{}
}

func NewManager(cfg Config) *Manager {
	m := &Manager{cfg: cfg, sessions: map[string]*Session{}, evSubs: map[chan Event]struct{}{}, taps: map[chan TapMsg]struct{}{}}
	go m.statusLoop()
	return m
}

func (m *Manager) Get(key string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[key]; ok {
		return s, nil
	}
	for _, id := range m.order {
		if s := m.sessions[id]; s != nil && s.Name == key {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no session %q", key)
}

func (m *Manager) List() []*SessionInfo {
	m.mu.Lock()
	ss := make([]*Session, 0, len(m.order))
	for _, id := range m.order {
		if s := m.sessions[id]; s != nil {
			ss = append(ss, s)
		}
	}
	m.mu.Unlock()
	out := make([]*SessionInfo, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.Info())
	}
	return out
}

func (m *Manager) nameTakenLocked(name string) bool {
	for _, s := range m.sessions {
		if s.Name == name {
			return true
		}
	}
	return false
}

func (m *Manager) Spawn(o SpawnOpts) (*Session, error) {
	if len(o.Cmd) == 0 {
		sh := os.Getenv("SHELL")
		if sh == "" {
			sh = "/bin/sh"
		}
		o.Cmd = []string{sh, "-l"}
	}
	if o.Cols == 0 || o.Rows == 0 {
		o.Cols, o.Rows = 120, 40
	}
	cwd := expandHome(o.Cwd)
	if cwd == "" {
		cwd, _ = os.UserHomeDir()
	}
	agent := filepath.Base(o.Cmd[0])

	m.mu.Lock()
	if o.Name == "" {
		for {
			m.seq++
			o.Name = fmt.Sprintf("%s-%d", agent, m.seq)
			if !m.nameTakenLocked(o.Name) {
				break
			}
		}
	} else if m.nameTakenLocked(o.Name) {
		m.mu.Unlock()
		return nil, fmt.Errorf("session name %q already in use", o.Name)
	}
	if strings.ContainsAny(o.Name, " /\t\n") || strings.HasPrefix(o.Name, "-") {
		m.mu.Unlock()
		return nil, fmt.Errorf("invalid session name %q", o.Name)
	}
	id := "s" + randHex(5)
	cmd := exec.Command(o.Cmd[0], o.Cmd[1:]...)
	cmd.Dir = cwd
	cmd.Env = childEnv(o, id)
	ptmx, err := pty.Start(cmd, o.Cols, o.Rows)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("start %v: %w", o.Cmd, err)
	}
	s := &Session{
		ID: id, Name: o.Name, Agent: agent, Cwd: cwd, Origin: o.Origin, Cmd: o.Cmd, Created: time.Now(),
		mgr: m, ptmx: ptmx, cmd: cmd, ring: newRing(m.cfg.Scrollback), subs: map[*sub]struct{}{},
		cols: o.Cols, rows: o.Rows, lastOut: time.Now(), status: "working",
		readDone: make(chan struct{}), done: make(chan struct{}),
	}
	m.sessions[id] = s
	m.order = append(m.order, id)
	m.mu.Unlock()

	go s.readLoop()
	go s.waitLoop()
	log.Printf("session %s (%s) started: %v pid=%d origin=%s", s.Name, id, o.Cmd, cmd.Process.Pid, o.Origin)
	m.emit(Event{Type: "session.created", Session: s.Info()})

	mirror := o.Mirror
	if mirror == "" {
		mirror = m.cfg.Mirror
	}
	if mirror != "" && mirror != "none" {
		go m.mirror(s, mirror)
	}
	return s, nil
}

func (m *Manager) Remove(key string) error {
	s, err := m.Get(key)
	if err != nil {
		return err
	}
	s.Kill()
	m.mu.Lock()
	delete(m.sessions, s.ID)
	for i, id := range m.order {
		if id == s.ID {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	m.emit(Event{Type: "session.removed", Session: s.Info()})
	return nil
}

func (m *Manager) Wait(key, until string, timeout time.Duration) (*SessionInfo, error) {
	s, err := m.Get(key)
	if err != nil {
		return nil, err
	}
	if until == "" {
		until = "idle"
	}
	deadline := time.Now().Add(timeout)
	// Require the state to be observed after a short settle period, so a
	// "wait idle" right after sending a prompt doesn't return instantly.
	time.Sleep(300 * time.Millisecond)
	for {
		info := s.Info()
		if info.Exited || info.Status == until || (until == "attention" && (info.Status == "idle" || info.Status == "blocked")) {
			return info, nil
		}
		if timeout > 0 && time.Now().After(deadline) {
			return info, fmt.Errorf("timeout waiting for %s (status=%s)", until, info.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// statusLoop derives working/idle from output activity unless the agent
// reports its own status via OSC 7501 (which then wins for 30s per report).
func (m *Manager) statusLoop() {
	t := time.NewTicker(300 * time.Millisecond)
	for range t.C {
		m.mu.Lock()
		ss := make([]*Session, 0, len(m.sessions))
		for _, s := range m.sessions {
			ss = append(ss, s)
		}
		m.mu.Unlock()
		now := time.Now()
		for _, s := range ss {
			s.mu.Lock()
			if !s.exited && !(s.oscAuth && now.Sub(s.oscAt) < 30*time.Second) {
				if now.Sub(s.lastOut) < m.cfg.IdleAfter {
					s.setStatusLocked("working")
				} else {
					s.setStatusLocked("idle")
				}
			}
			s.mu.Unlock()
		}
	}
}

func (m *Manager) SubscribeEvents() (chan Event, func()) {
	ch := make(chan Event, 256)
	m.mu.Lock()
	m.evSubs[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.evSubs, ch)
		m.mu.Unlock()
	}
}

func (m *Manager) emit(ev Event) {
	ev.Time = time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.evSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (m *Manager) Tap() (chan TapMsg, func()) {
	ch := make(chan TapMsg, 4096)
	m.mu.Lock()
	m.taps[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.taps, ch)
		m.mu.Unlock()
	}
}

func (m *Manager) tap(t TapMsg) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.taps {
		select {
		case ch <- t:
		default: // consumer sees a gap via Offset and can resync with replay
		}
	}
}

// ---------- helpers ----------

func childEnv(o SpawnOpts, id string) []string {
	drop := func(k string) bool {
		switch k {
		case "HERDR_ENV", "HERDR_PANE_ID", "HERDR_TAB_ID", "HERDR_WORKSPACE_ID", "HC_TERMINAL_ID", "AGENTPROXY_TOKEN",
			"REX_BLOCK",
			// markers of the Claude Code session that started the daemon; a child
			// that inherits them thinks it is a sub-session of that session
			"CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH",
			"CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_BRIDGE_SESSION_ID",
			"CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_CHILD_NOTES_DIR",
			"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN":
			return true
		}
		return strings.HasPrefix(k, "HERDR_PLUGIN_")
	}
	var env []string
	has := map[string]bool{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if drop(k) {
			continue
		}
		if _, over := o.Env[k]; over {
			continue
		}
		has[k] = true
		env = append(env, kv)
	}
	if !has["TERM"] || os.Getenv("TERM") == "dumb" {
		env = append(env, "TERM=xterm-256color")
	}
	if !has["COLORTERM"] {
		env = append(env, "COLORTERM=truecolor")
	}
	env = append(env, "AGENTPROXY_SESSION="+o.Name, "AGENTPROXY_SESSION_ID="+id)
	for k, v := range o.Env {
		env = append(env, k+"="+v)
	}
	return env
}

func keyBytes(k string) ([]byte, error) {
	named := map[string]string{
		"enter": "\r", "return": "\r", "tab": "\t", "esc": "\x1b", "escape": "\x1b",
		"backspace": "\x7f", "space": " ", "up": "\x1b[A", "down": "\x1b[B", "right": "\x1b[C",
		"left": "\x1b[D", "home": "\x1b[H", "end": "\x1b[F", "pageup": "\x1b[5~", "pagedown": "\x1b[6~",
		"delete": "\x1b[3~", "shift+tab": "\x1b[Z",
	}
	lk := strings.ToLower(strings.TrimSpace(k))
	if v, ok := named[lk]; ok {
		return []byte(v), nil
	}
	for _, p := range []string{"ctrl+", "control+", "c-"} {
		if strings.HasPrefix(lk, p) && len(lk) == len(p)+1 {
			c := lk[len(p)]
			switch {
			case c >= 'a' && c <= 'z':
				return []byte{c & 0x1f}, nil
			case strings.IndexByte("@[\\]^_", c) >= 0:
				return []byte{c & 0x1f}, nil
			case c == ' ':
				return []byte{0}, nil
			}
		}
	}
	if strings.HasPrefix(lk, "alt+") && len(k) == 5 {
		return []byte{0x1b, k[4]}, nil
	}
	if len(k) == 1 {
		return []byte(k), nil
	}
	return nil, fmt.Errorf("unknown key %q", k)
}

// stripANSI converts terminal output into approximate plain text. It is not a
// terminal emulator: full-screen redraws are flattened, not rendered.
func stripANSI(b []byte) string {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == 0x1b && i+1 < len(b) {
			n := b[i+1]
			switch {
			case n == '[':
				j := i + 2
				for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
					j++
				}
				if j < len(b) {
					switch b[j] {
					case 'C':
						out = append(out, ' ')
					case 'H', 'f', 'B', 'E':
						out = append(out, '\n')
					}
				}
				i = j
				continue
			case n == ']' || n == 'P' || n == '_' || n == '^':
				j := i + 2
				for j < len(b) {
					if b[j] == 0x07 {
						break
					}
					if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
						j++
						break
					}
					j++
				}
				i = j
				continue
			case n == '(' || n == ')' || n == '#':
				i += 2
				continue
			default:
				i++
				continue
			}
		}
		switch {
		case c == '\r':
			if i+1 < len(b) && (b[i+1] == '\n' || b[i+1] == '\r') {
				continue
			}
			out = append(out, '\n')
		case c == '\n' || c == '\t' || (c >= 0x20 && c != 0x7f):
			out = append(out, c)
		}
	}
	return string(out)
}

func containsByte(b []byte, c byte) bool {
	for _, x := range b {
		if x == c {
			return true
		}
	}
	return false
}

func lastIndexByte(b []byte, c byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == c {
			return i
		}
	}
	return -1
}
