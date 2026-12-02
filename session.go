package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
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
	// Profile names a launch profile in the daemon's own profiles file. The
	// profile's cmd comes first and Cmd is appended to it.
	Profile string `json:"profile,omitempty"`
	// Account is the Claude account name the CLI chose (recorded in SessionInfo).
	// It also makes the daemon ignore the profile's config_dir.
	Account string `json:"account,omitempty"`
	// Unset lists environment variables removed from the child.
	Unset []string `json:"unset,omitempty"`
	// MirrorSkip lists mirror targets not to open. `run` sends the host it
	// runs in (hc, rex, herdr): the caller's terminal already shows the
	// session there.
	MirrorSkip []string `json:"mirror_skip,omitempty"`
}

type SessionInfo struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Agent    string    `json:"agent"`
	Cmd      []string  `json:"cmd"`
	Cwd      string    `json:"cwd"`
	PID      int       `json:"pid"`
	Origin   string    `json:"origin,omitempty"`
	Profile  string    `json:"profile,omitempty"`
	Account  string    `json:"account,omitempty"`
	Created  time.Time `json:"created"`
	Status   string    `json:"status"`           // working | idle | blocked | exited
	Source   string    `json:"source,omitempty"` // heuristic | osc: where the live status comes from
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

// statusMsg is one status change sent to a subscriber. OSC is the last raw
// OSC 7501 payload the child sent (without "7501;"), if any.
type statusMsg struct {
	Status, Source, OSC string
}

// subMsg is one item in a subscriber's queue: PTY bytes or a status change.
// One queue keeps status events in order with the bytes around them.
type subMsg struct {
	data   []byte
	status *statusMsg
}

// sub is one attached client. passive clients never set the PTY size.
// viewer clients are background views (hc/Rex/herdr mirrors and opens): they
// take the size only when they typed last or no other candidate exists. The
// size fields are guarded by Session.mu.
type sub struct {
	ch         chan subMsg
	passive    bool
	viewer     bool
	cols, rows uint16
	attachSeq  uint64
	typedSeq   uint64
}

type Session struct {
	ID, Name, Agent, Cwd, Origin string
	Profile, Account             string
	Cmd                          []string
	Created                      time.Time

	mgr  *Manager
	proc procIO
	wmu  sync.Mutex

	// sizeMu serializes owner election, PTY resizes, the redraw nudge and
	// the input write that caused an election. Lock order: sizeMu, then mu.
	sizeMu sync.Mutex

	// procMu guards proc.Resize against proc.Close at exit. It is never
	// held across an input write, so exit cannot wait on a blocked write.
	procMu     sync.Mutex
	procClosed bool

	mu         sync.Mutex
	ring       *ring
	subs       map[*sub]struct{}
	cols, rows uint16
	seq        uint64 // monotonic counter for attachSeq / typedSeq
	owner      *sub   // subscriber whose size the PTY has
	lastOut    time.Time
	status     string
	source     string // heuristic | osc
	oscAuth    bool   // agent reports its own status via OSC 7501 (sticky)
	lastOSC    string // last valid raw OSC 7501 payload
	oscTail    []byte
	exited     bool
	exitCode   int
	readDone   chan struct{}
	done       chan struct{}
}

// procIO is the child process on its PTY (ptyProc on each OS). Tests use a fake.
type procIO interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
	Pid() int
	Resize(cols, rows uint16) error
	Signal(sig syscall.Signal) error
	Wait() int
}

// startProcess starts the child. Tests replace it.
var startProcess = func(argv []string, dir string, env []string, cols, rows uint16) (procIO, error) {
	p, err := startProc(argv, dir, env, cols, rows)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Session) Info() *SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() *SessionInfo {
	pid := s.proc.Pid()
	return &SessionInfo{
		ID: s.ID, Name: s.Name, Agent: s.Agent, Cmd: s.Cmd, Cwd: s.Cwd, PID: pid, Origin: s.Origin,
		Profile: s.Profile, Account: s.Account, Created: s.Created, Status: s.status, Source: s.source, Exited: s.exited, ExitCode: s.exitCode,
		Cols: s.cols, Rows: s.rows, Clients: len(s.subs), Bytes: s.ring.total,
	}
}

// ---------- output path ----------

func (s *Session) readLoop() {
	defer close(s.readDone)
	buf := make([]byte, 32*1024)
	for {
		n, err := s.proc.Read(buf)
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
	dropped := false
	for sb := range s.subs {
		select {
		case sb.ch <- subMsg{data: data}:
		default: // slow consumer: drop it; it can reattach and replay
			s.dropLocked(sb)
			dropped = true
		}
	}
	// after the bytes, so a status event follows the record that caused it
	s.scanOSCLocked(data)
	s.mu.Unlock()
	if dropped {
		// Never wait on sizeMu here: an input write that holds it may be
		// blocked until the child reads, and the child may wait for us.
		go s.reelect()
	}
	s.mgr.tap(TapMsg{ID: s.ID, Offset: off, Data: data})
}

// absNoClean makes a relative path absolute against the working directory.
// On Unix it does not Clean the result, so ".." follows symlinks the way the
// OS does. On Windows, filepath.Abs handles "\\work" and "C:work".
func absNoClean(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if runtime.GOOS == "windows" {
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return p
	}
	if wd, err := os.Getwd(); err == nil {
		return wd + string(filepath.Separator) + p
	}
	return p
}

// oscTailMax caps the bytes kept between reads for an unfinished sequence.
const oscTailMax = 4096

// scanOSCLocked finds OSC 7501 "Program Status Protocol" records (herdr-core):
// ESC ] 7501 ; state=blocked:app=x (BEL | ESC \). A record split between two
// reads is kept in oscTail: from the last ESC ] with no terminator, or a lone
// ESC that is the final byte (so a split between ESC and ] or between ESC
// and \ survives), at most oscTailMax bytes.
func (s *Session) scanOSCLocked(data []byte) {
	if len(s.oscTail) == 0 && bytes.IndexByte(data, 0x1b) < 0 {
		return
	}
	b := append(s.oscTail, data...)
	s.oscTail = nil
	i := 0
	for {
		j := bytes.IndexByte(b[i:], 0x1b)
		if j < 0 {
			return
		}
		j += i
		if j+1 == len(b) { // lone ESC at the end: wait for the next byte
			s.oscTail = append([]byte(nil), b[j:]...)
			return
		}
		if b[j+1] != ']' {
			i = j + 1
			continue
		}
		pEnd, next := -1, -1
		for k := j + 2; k < len(b); k++ {
			if b[k] == 0x07 {
				pEnd, next = k, k+1
				break
			}
			if b[k] == 0x18 || b[k] == 0x1a { // CAN or SUB cancels the sequence
				next = k + 1
				break
			}
			if b[k] == 0x1b {
				if k+1 == len(b) {
					break // ESC of a split ST: incomplete
				}
				if b[k+1] == '\\' {
					pEnd, next = k, k+2
				} else {
					next = k // aborted: the ESC starts a new sequence
				}
				break
			}
		}
		if next < 0 { // no terminator yet
			// the payload limit is oscTailMax, as in the viewer; the tail also
			// holds "ESC ]" and maybe the ESC of a split "ESC \\"
			if len(b)-j <= oscTailMax+3 {
				s.oscTail = append([]byte(nil), b[j:]...)
			}
			return
		}
		if pEnd >= 0 {
			// same size limit as the viewer's scanner, so both accept the same records
			if p := b[j+2 : pEnd]; len(p) <= oscTailMax && bytes.HasPrefix(p, []byte("7501;")) {
				s.onOSC7501Locked(string(p[5:]))
			}
		}
		i = next
	}
}

// onOSC7501Locked applies one OSC 7501 payload. A record without a valid
// state is ignored and does not make the OSC status authoritative. So is a
// record whose msg is not base64: hc and Rex reject such a record, and
// fleet-central must not show a state the hosts never see.
func (s *Session) onOSC7501Locked(payload string) {
	st, valid := parseOSC7501(payload)
	if !valid {
		return
	}
	s.oscAuth = true
	s.lastOSC = payload
	s.setStatusLocked(st, "osc")
}

// parseOSC7501 checks one OSC 7501 payload (without "7501;") with the rules
// hosts use: a known state, and a msg (if any) in base64. It returns the
// normalized state.
func parseOSC7501(payload string) (string, bool) {
	st, valid := "", false
	for _, kv := range strings.Split(payload, ":") {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "state":
			st, valid = normalizeState(v)
		case "msg":
			if !isBase64(v) {
				return "", false
			}
		}
	}
	return st, valid
}

// isBase64 reports whether v is standard base64 (padded or not). The Go
// decoder skips CR and LF, so they are rejected first.
func isBase64(v string) bool {
	if strings.ContainsAny(v, "\r\n") {
		return false
	}
	if _, err := base64.StdEncoding.Strict().DecodeString(v); err == nil {
		return true
	}
	_, err := base64.RawStdEncoding.Strict().DecodeString(v)
	return err == nil
}

// normalizeState maps an OSC 7501 state word to working | idle | blocked.
// ok is false for any other word.
func normalizeState(v string) (string, bool) {
	switch strings.ToLower(v) {
	case "working", "busy", "running":
		return "working", true
	case "blocked", "needs_input", "waiting", "needs-you", "error":
		return "blocked", true // the user must look
	case "idle", "done", "ready":
		return "idle", true
	}
	return "", false
}

// setStatusLocked records a status and its source and tells subscribers when
// either one changes.
func (s *Session) setStatusLocked(st, src string) {
	if s.exited || (s.status == st && s.source == src) {
		return
	}
	s.status, s.source = st, src
	msg := &statusMsg{Status: st, Source: src, OSC: s.lastOSC}
	dropped := false
	for sb := range s.subs {
		select {
		case sb.ch <- subMsg{status: msg}:
		default:
			s.dropLocked(sb)
			dropped = true
		}
	}
	if dropped {
		go s.reelect()
	}
	info := s.infoLocked()
	go s.mgr.emit(Event{Type: "session.status", Session: info})
}

func (s *Session) dropLocked(sb *sub) {
	if _, ok := s.subs[sb]; ok {
		delete(s.subs, sb)
		close(sb.ch)
		if s.owner == sb {
			s.owner = nil
		}
	}
}

// Attach registers a live subscriber. Under one lock it captures the
// scrollback tail and the status snapshot, so live bytes and events queued
// after it always come after the snapshot.
func (s *Session) Attach(replay int, passive bool, cols, rows uint16) ([]byte, *sub, statusMsg, error) {
	return s.AttachViewer(replay, passive, false, cols, rows)
}

// AttachViewer is Attach with the viewer mark (a background view).
func (s *Session) AttachViewer(replay int, passive, viewer bool, cols, rows uint16) ([]byte, *sub, statusMsg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.ring.Tail(replay)
	st := statusMsg{Status: s.status, Source: s.source, OSC: s.lastOSC}
	if s.exited {
		return snap, nil, st, errExited
	}
	s.seq++
	sb := &sub{ch: make(chan subMsg, 1024), passive: passive, viewer: viewer, cols: cols, rows: rows, attachSeq: s.seq}
	s.subs[sb] = struct{}{}
	return snap, sb, st, nil
}

// Detach removes a subscriber and elects a new size owner.
func (s *Session) Detach(sb *sub) {
	s.mu.Lock()
	s.dropLocked(sb)
	s.mu.Unlock()
	s.reelect()
}

// ---------- PTY size owner ----------
//
// The PTY size follows the active human (best effort). A candidate is a
// non-passive subscriber with a size. The owner is the candidate that typed
// last, or, if no candidate typed, the one that attached last. In that
// fallback a non-viewer wins over a viewer (a background hc/Rex/herdr view),
// so a mirror that opens later does not take the size from the user's
// terminal.

func (s *Session) reelect() {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	s.electSized(false, nil)
}

// electSized picks the owner. It applies the owner's size only when the
// owner changed or when from (the subscriber that resized) is the owner, so
// a size set by HTTP POST /resize stays until then. The caller holds sizeMu.
// nudge forces a redraw (SIGWINCH) when the size does not change.
func (s *Session) electSized(nudge bool, from *sub) {
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return
	}
	var typed, attached *sub
	for sb := range s.subs {
		if sb.passive || sb.cols == 0 || sb.rows == 0 {
			continue
		}
		if sb.typedSeq > 0 && (typed == nil || sb.typedSeq > typed.typedSeq) {
			typed = sb
		}
		if attached == nil || (attached.viewer && !sb.viewer) ||
			(attached.viewer == sb.viewer && sb.attachSeq > attached.attachSeq) {
			attached = sb
		}
	}
	owner := typed
	if owner == nil {
		owner = attached
	}
	prev := s.owner
	s.owner = owner
	if owner == nil {
		s.mu.Unlock()
		return
	}
	cols, rows := s.cols, s.rows
	if owner != prev || owner == from {
		cols, rows = owner.cols, owner.rows
	}
	same := s.cols == cols && s.rows == rows
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	if same && !nudge {
		return
	}
	if same && rows > 2 {
		_ = s.resizeProc(cols, rows-1)
		time.Sleep(30 * time.Millisecond)
	}
	_ = s.resizeProc(cols, rows)
}

// resizeProc resizes the PTY unless the session has exited.
func (s *Session) resizeProc(cols, rows uint16) error {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	if s.procClosed {
		return errExited
	}
	return s.proc.Resize(cols, rows)
}

// attached elects after a new subscriber joined. A non-passive attach
// nudges a redraw, so full-screen TUIs repaint for the new viewer.
func (s *Session) attached(sb *sub) {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	s.electSized(!sb.passive, nil)
}

// ResizeFrom stores a subscriber's terminal size. Only the owner's size is
// applied; a non-owner's size is applied when it becomes the owner.
func (s *Session) ResizeFrom(sb *sub, cols, rows uint16) {
	if sb.passive || cols == 0 || rows == 0 {
		return
	}
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	s.mu.Lock()
	sb.cols, sb.rows = cols, rows
	s.mu.Unlock()
	s.electSized(false, sb)
}

// InputFrom writes a subscriber's input. Human input makes the subscriber
// the owner, and its size is applied before its bytes are written.
func (s *Session) InputFrom(sb *sub, human bool, write func() error) error {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	if human && !sb.passive {
		s.mu.Lock()
		s.seq++
		sb.typedSeq = s.seq
		s.mu.Unlock()
		s.electSized(false, nil)
	}
	return write()
}

// isTerminalReply reports whether p holds only replies a terminal sends on
// its own (not keys a person typed): CPR ESC[n;mR, DA ESC[?…c / ESC[>…c,
// DSR ESC[…n, focus ESC[I / ESC[O, kitty keyboard flags ESC[?…u, DECRPM
// ESC[?…$y / ESC[…$y, OSC ESC]…(BEL|ESC\), DCS ESCP…ESC\.
// It is a best-effort heuristic.
func isTerminalReply(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	for i := 0; i < len(p); {
		if p[i] != 0x1b || i+1 >= len(p) {
			return false
		}
		switch p[i+1] {
		case '[':
			j := i + 2
			for j < len(p) && p[j] >= 0x30 && p[j] <= 0x3f {
				j++
			}
			k := j
			for k < len(p) && p[k] >= 0x20 && p[k] <= 0x2f { // intermediate bytes
				k++
			}
			if k >= len(p) {
				return false
			}
			params, inter, final := string(p[i+2:j]), string(p[j:k]), p[k]
			switch {
			case inter == "$" && final == 'y' && decrpmRe.MatchString(params): // DECRPM
			case inter != "":
				return false
			case final == 'R' && cprRe.MatchString(params):
			case final == 'c' && (strings.HasPrefix(params, "?") || strings.HasPrefix(params, ">")):
			case final == 'n' && params != "":
			case (final == 'I' || final == 'O') && params == "":
			case final == 'u' && kittyFlagsRe.MatchString(params): // kitty keyboard flags; CSI … u without ? is a key
			default:
				return false
			}
			i = k + 1
		case ']', 'P':
			j, end := i+2, -1
			for ; j < len(p); j++ {
				if p[i+1] == ']' && p[j] == 0x07 {
					end = j + 1
					break
				}
				if p[j] == 0x1b && j+1 < len(p) && p[j+1] == '\\' {
					end = j + 2
					break
				}
			}
			if end < 0 {
				return false
			}
			i = end
		default:
			return false
		}
	}
	return true
}

var (
	cprRe        = regexp.MustCompile(`^[0-9]+;[0-9]+$`)
	decrpmRe     = regexp.MustCompile(`^\??[0-9]+;[0-9]+$`)
	kittyFlagsRe = regexp.MustCompile(`^\?[0-9]+$`)
)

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
	_, err := s.proc.Write(p)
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

// Resize sets the PTY size directly (HTTP POST /resize, an API client with
// no subscriber). It does not change the size owner.
func (s *Session) Resize(cols, rows uint16, nudge bool) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return errExited
	}
	same := s.cols == cols && s.rows == rows
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	if same && nudge && rows > 2 {
		// force a SIGWINCH so full-screen TUIs redraw for the new viewer
		_ = s.resizeProc(cols, rows-1)
		time.Sleep(30 * time.Millisecond)
	}
	return s.resizeProc(cols, rows)
}

func (s *Session) Signal(sig syscall.Signal) error { return s.proc.Signal(sig) }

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
	code := s.proc.Wait()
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
	s.procMu.Lock() // no resize after Close
	s.procClosed = true
	_ = s.proc.Close()
	s.procMu.Unlock()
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
	HerdrSpace string // Herdr app space for hc views ("" = not shown in the Herdr app)
	Self       string
	Sock       string // the daemon's socket, absolute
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
	o, err := o.withProfile()
	if err != nil {
		return nil, err
	}
	if len(o.Cmd) == 0 {
		o.Cmd = defaultShell()
	}
	if o.Cols == 0 || o.Rows == 0 {
		o.Cols, o.Rows = 120, 40
	}
	cwd := expandHome(o.Cwd)
	if cwd == "" {
		cwd, _ = os.UserHomeDir()
	}
	// The child resolves a relative cwd against the daemon's; store that
	// absolute path, so every host view starts in the same directory.
	cwd = absNoClean(cwd)
	agent := filepath.Base(o.Cmd[0])

	m.mu.Lock()
	if o.Name == "" {
		for {
			m.seq++
			o.Name = autoName(agent, m.seq)
			if !m.nameTakenLocked(o.Name) {
				break
			}
		}
	} else if err := checkName(o.Name); err != nil {
		m.mu.Unlock()
		return nil, err
	} else if m.nameTakenLocked(o.Name) {
		m.mu.Unlock()
		return nil, fmt.Errorf("session name %q already in use", o.Name)
	}
	id := "s" + randHex(5)
	proc, err := startProcess(o.Cmd, cwd, childEnv(o, id), o.Cols, o.Rows)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("start %v: %w", o.Cmd, err)
	}
	s := &Session{
		ID: id, Name: o.Name, Agent: agent, Cwd: cwd, Origin: o.Origin, Profile: o.Profile, Account: o.Account,
		Cmd: o.Cmd, Created: time.Now(),
		mgr: m, proc: proc, ring: newRing(m.cfg.Scrollback), subs: map[*sub]struct{}{},
		cols: o.Cols, rows: o.Rows, lastOut: time.Now(), status: "working", source: "heuristic",
		readDone: make(chan struct{}), done: make(chan struct{}),
	}
	m.sessions[id] = s
	m.order = append(m.order, id)
	m.mu.Unlock()

	go s.readLoop()
	go s.waitLoop()
	// argv, profile and account names only: env values (env_files) are never logged
	log.Printf("session %s (%s) started: %v pid=%d origin=%s profile=%s account=%s", s.Name, id, o.Cmd, proc.Pid(), o.Origin, o.Profile, o.Account)
	m.emit(Event{Type: "session.created", Session: s.Info()})

	mirror := o.Mirror
	if mirror == "" {
		mirror = m.cfg.Mirror
	}
	mirror = skipTargets(mirror, o.MirrorSkip)
	if mirror != "" && mirror != "none" {
		go m.mirror(s, mirror)
	}
	return s, nil
}

// Session names are safe for every host: hc allows 1–32 of a-z 0-9 - _.
var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	idRe   = regexp.MustCompile(`^s[0-9a-f]{10}$`)
)

// checkName rejects a name hosts cannot use, or one shaped like a session
// ID (so a name can never capture an ID lookup).
func checkName(n string) error {
	if !nameRe.MatchString(n) {
		return fmt.Errorf("invalid session name %q: use 1-32 of a-z 0-9 - _, starting with a letter or digit", n)
	}
	if idRe.MatchString(n) {
		return fmt.Errorf("invalid session name %q: it looks like a session ID (s + 10 hex digits)", n)
	}
	return nil
}

// autoName makes a host-safe name from a command base name and a counter:
// lower-case it, replace each run of invalid characters with -, strip
// leading characters outside a-z 0-9 (nothing left: "s"), truncate so
// "-<n>" fits in 32, trim a trailing -, then append "-<n>".
func autoName(base string, n int) string {
	var b strings.Builder
	dash := false
	for _, c := range strings.ToLower(base) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteRune(c)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := strings.TrimLeftFunc(b.String(), func(c rune) bool { return !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) })
	if name == "" {
		name = "s"
	}
	suffix := fmt.Sprintf("-%d", n)
	if max := 32 - len(suffix); len(name) > max {
		name = name[:max]
	}
	return strings.TrimRight(name, "-") + suffix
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

// statusLoop derives working/idle from output activity until the agent
// reports its own status via OSC 7501. After the first valid record the OSC
// status is authoritative until the session exits.
func (m *Manager) statusLoop() {
	t := time.NewTicker(300 * time.Millisecond)
	for range t.C {
		m.tickStatus(time.Now())
	}
}

// tickStatus applies the heuristic at time now. Tests call it directly.
func (m *Manager) tickStatus(now time.Time) {
	m.mu.Lock()
	ss := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		ss = append(ss, s)
	}
	m.mu.Unlock()
	for _, s := range ss {
		s.mu.Lock()
		if !s.exited && !s.oscAuth {
			if now.Sub(s.lastOut) < m.cfg.IdleAfter {
				s.setStatusLocked("working", "heuristic")
			} else {
				s.setStatusLocked("idle", "heuristic")
			}
		}
		s.mu.Unlock()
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

// envKey is the name used to compare environment variable names: Windows
// names are case-insensitive.
func envKey(k string) string {
	if goos == "windows" {
		return strings.ToUpper(k)
	}
	return k
}

// putEnv sets k in env. On Windows it first removes a name that differs only
// in case, so the last writer wins and no name is set twice.
func putEnv(env map[string]string, k, v string) {
	if goos == "windows" {
		for ek := range env {
			if ek != k && strings.EqualFold(ek, k) {
				delete(env, ek)
			}
		}
	}
	env[k] = v
}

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
	// Env names are case-insensitive on Windows. Removals (o.Unset) apply to the
	// FINAL env: inherited, profile env, env_files and explicit env alike. The
	// one exception: a numbered account decides CLAUDE_CONFIG_DIR, so that
	// value stays even if a profile lists the name in unset.
	key := envKey
	accountDir := o.Account != "" && o.Account != "main"
	unset := map[string]bool{}
	for _, k := range o.Unset {
		unset[key(k)] = true
	}
	removed := func(k string) bool {
		if accountDir && key(k) == key("CLAUDE_CONFIG_DIR") {
			return false
		}
		return unset[key(k)]
	}
	over := map[string]bool{}
	for k := range o.Env {
		over[key(k)] = true
	}
	var env []string
	has := map[string]bool{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if drop(key(k)) || unset[key(k)] || over[key(k)] {
			continue
		}
		if k == "TERM" && v == "dumb" {
			continue // replaced by the default below
		}
		has[k] = true
		env = append(env, kv)
	}
	if !has["TERM"] && !over[key("TERM")] {
		env = append(env, "TERM=xterm-256color")
	}
	if !has["COLORTERM"] && !over[key("COLORTERM")] {
		env = append(env, "COLORTERM=truecolor")
	}
	env = append(env, "AGENTPROXY_SESSION="+o.Name, "AGENTPROXY_SESSION_ID="+id)
	for _, k := range sortedKeys(o.Env) {
		env = append(env, k+"="+o.Env[k])
	}
	// removals come last, so they also remove the defaults added above
	kept := env[:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !removed(k) {
			kept = append(kept, kv)
		}
	}
	env = kept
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
