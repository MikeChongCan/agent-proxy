package main

import (
	"bufio"
	"bytes"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// statusReporter is used by `fleet-central attach`. A host cannot see the agent
// (the view's foreground process is fleet-central), so the attach client
// reports the session's state for it:
//
//   - OSC 7501 (herdr-core Program Status Protocol) when it runs in an hc
//     terminal (HC_TERMINAL_ID) or a Rex block (REX_BLOCK);
//   - herdr's integration API (report-agent / release-agent) in a herdr pane.
//
// All output to stdout goes through write, so the reporter sees every byte
// and writes a synthetic OSC only where it cannot break an escape sequence.
type statusReporter struct {
	osc       bool
	herdrPane string
	herdrBin  string
	agent     string
	sessionID string
	self      string
	sock      string

	out         *bufio.Writer
	vt          vtScanner
	held        []byte // synthetic OSC waiting for the ground state
	initialSeen bool

	// herdr: one worker sends the reports and then the release, in order.
	// Only the latest pending state is kept (coalesced).
	seq       atomic.Int64
	lastState string
	wake      chan struct{} // capacity 1: tells the worker there is work
	workerEnd chan struct{}
	once      sync.Once
	// mu guards agent, pending and closed: finish can run on the stdin
	// goroutine (detach) while the read loop handles a status.
	mu      sync.Mutex
	pending string // newest state not sent yet ("" = none)
	closed  bool   // finish was called: the worker releases and stops
}

func newStatusReporter(sessionID, self, sock string, forceOSC bool, out *bufio.Writer) *statusReporter {
	r := &statusReporter{sessionID: sessionID, self: self, sock: sock, out: out}
	r.osc = forceOSC || os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("REX_BLOCK") != ""
	if os.Getenv("HERDR_PANE_ID") != "" {
		r.herdrPane = os.Getenv("HERDR_PANE_ID")
		r.herdrBin = herdrBin()
		r.seq.Store(time.Now().UnixMilli() * 1000)
		r.wake = make(chan struct{}, 1)
		r.workerEnd = make(chan struct{})
		go r.worker()
	}
	return r
}

// onHello binds the reporter to the session ID from the server (attach by
// name gives a reporter bound to the ID).
func (r *statusReporter) onHello(info *SessionInfo) {
	if info == nil {
		return
	}
	r.mu.Lock()
	r.agent = info.Agent
	r.mu.Unlock()
	if info.ID != "" {
		r.sessionID = info.ID
	}
}

// write passes PTY bytes to stdout and writes a held synthetic OSC as soon
// as the stream is back in the ground state.
// It checks each byte, so the held OSC goes out at the first ground
// transition, even when the same frame then starts another sequence.
func (r *statusReporter) write(data []byte) {
	start := 0
	for i, c := range data {
		if r.vt.step(c) {
			r.held = nil // the child's own valid record is newer
		}
		if r.held != nil && r.vt.ground() {
			r.out.Write(data[start : i+1])
			r.out.Write(r.held)
			r.held = nil
			start = i + 1
		}
	}
	r.out.Write(data[start:])
	r.out.Flush()
}

// onStatus handles a "status" message. The first one after hello is the
// attach snapshot.
func (r *statusReporter) onStatus(agent, status, source, osc string) {
	if agent != "" {
		r.mu.Lock()
		r.agent = agent
		r.mu.Unlock()
	}
	initial := !r.initialSeen
	r.initialSeen = true
	if source == "" {
		source = "heuristic" // an older daemon
	}
	switch status {
	case "working", "idle", "blocked":
	default:
		return // never report unknown or exited
	}
	if r.osc && r.agent != "" {
		switch {
		case initial && source == "osc" && osc != "":
			r.synthetic(osc) // the child's rich record
		case source == "osc" && !initial:
			// the raw stream already carries the child's record
		default:
			r.synthetic("state=" + status + ":app=" + r.agent)
		}
	}
	if r.herdrPane != "" && r.agent != "" && status != r.lastState {
		r.lastState = status
		r.post(status)
	}
}

func (r *statusReporter) synthetic(payload string) {
	seq := []byte("\x1b]7501;" + payload + "\x1b\\")
	if r.vt.ground() {
		r.out.Write(seq)
		r.out.Flush()
		return
	}
	r.held = seq // keep only the newest
}

// resume is the command herdr runs to re-attach the pane after a restore.
func (r *statusReporter) resume() []string {
	return attachArgv(attachCmdName(r.self), r.sock, r.sessionID)
}

func (r *statusReporter) nextSeq() string { return strconv.FormatInt(r.seq.Add(1), 10) }

// post makes status the latest pending herdr report. A newer status
// replaces one the worker has not sent yet, so a full queue never loses the
// latest state.
func (r *statusReporter) post(status string) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.pending = status
	r.mu.Unlock()
	r.signal()
}

func (r *statusReporter) signal() {
	select {
	case r.wake <- struct{}{}:
	default: // the worker is already woken
	}
}

// worker sends the latest pending report, one at a time. After finish it
// sends the release (after any report in flight) and stops.
func (r *statusReporter) worker() {
	defer close(r.workerEnd)
	for {
		r.mu.Lock()
		st, closed, agent := r.pending, r.closed, r.agent
		r.pending = ""
		r.mu.Unlock()
		switch {
		case closed:
			if agent != "" {
				r.herdr("release-agent", "pane", "release-agent", r.herdrPane,
					"--source", "agentproxy", "--agent", agent, "--seq", r.nextSeq())
			}
			return
		case st != "" && agent != "":
			r.herdr("report-agent", append([]string{"pane", "report-agent", r.herdrPane, "--source", "agentproxy",
				"--agent", agent, "--state", st, "--seq", r.nextSeq(), "--"}, r.resume()...)...)
		default:
			<-r.wake
		}
	}
}

func (r *statusReporter) herdr(what string, args ...string) {
	if out, err := runTimeout(5*time.Second, r.herdrBin, args...); err != nil {
		debugf("herdr %s: %v: %s", what, err, out)
	}
}

// finish runs once, before the client exits (exit, detach, lost
// connection). It drops a status not sent yet (the release makes it
// obsolete), lets the worker send the release after any report in flight,
// and waits at most for one report and the release.
func (r *statusReporter) finish() {
	r.once.Do(func() {
		if r.herdrPane == "" {
			return
		}
		r.mu.Lock()
		r.closed = true
		r.pending = ""
		r.mu.Unlock()
		r.signal()
		select {
		case <-r.workerEnd:
		case <-time.After(11 * time.Second):
		}
	})
}

// ---------- escape-sequence scanner ----------

// vtScanner is a minimal escape-sequence state machine over the bytes the
// client writes. It knows when the stream is in the ground state (outside
// any sequence and any UTF-8 character), where a synthetic OSC is safe.
type vtScanner struct {
	state  int
	osc    []byte // the current OSC payload, at most oscTailMax bytes
	oscBig bool   // the payload was longer: it is not checked
	utf8   int    // UTF-8 continuation bytes still expected
}

const (
	vtGround = iota
	vtEsc
	vtEscInter
	vtCSI
	vtOSC
	vtOSCEsc
	vtStr // DCS, SOS, PM, APC
	vtStrEsc
)

func (v *vtScanner) ground() bool { return v.state == vtGround && v.utf8 == 0 }

// step runs one byte through the machine. It reports whether a valid OSC
// 7501 record (the daemon's rules) completed with this byte.
func (v *vtScanner) step(c byte) bool {
	switch v.state {
	case vtGround:
		switch {
		case c == 0x1b:
			v.utf8 = 0
			v.state = vtEsc
		case v.utf8 > 0 && c&0xc0 == 0x80:
			v.utf8--
		case c >= 0xf0 && c < 0xf8:
			v.utf8 = 3
		case c >= 0xe0 && c < 0xf0:
			v.utf8 = 2
		case c >= 0xc0 && c < 0xe0:
			v.utf8 = 1
		default:
			v.utf8 = 0
		}
	case vtEsc:
		v.esc(c)
	case vtEscInter:
		switch {
		case c == 0x1b:
			v.state = vtEsc
		case c >= 0x20 && c <= 0x2f:
		case c >= 0x30 && c <= 0x7e:
			v.state = vtGround
		case c == 0x18 || c == 0x1a:
			v.state = vtGround
		}
	case vtCSI:
		switch {
		case c == 0x1b:
			v.state = vtEsc
		case c >= 0x40 && c <= 0x7e, c == 0x18, c == 0x1a:
			v.state = vtGround
		}
	case vtOSC:
		switch {
		case c == 0x07:
			v.state = vtGround
			return v.oscIs7501()
		case c == 0x1b:
			v.state = vtOSCEsc
		case c == 0x18 || c == 0x1a:
			v.state = vtGround
		default:
			if len(v.osc) < oscTailMax {
				v.osc = append(v.osc, c)
			} else {
				v.oscBig = true
			}
		}
	case vtOSCEsc:
		if c == '\\' {
			v.state = vtGround
			return v.oscIs7501()
		}
		v.esc(c) // aborted: the ESC starts a new sequence
	case vtStr:
		switch c {
		case 0x1b:
			v.state = vtStrEsc
		case 0x18, 0x1a:
			v.state = vtGround
		}
	case vtStrEsc:
		if c == '\\' {
			v.state = vtGround
		} else {
			v.esc(c)
		}
	}
	return false
}

// esc handles the byte after an ESC.
func (v *vtScanner) esc(c byte) {
	switch {
	case c == '[':
		v.state = vtCSI
	case c == ']':
		v.state = vtOSC
		v.osc = v.osc[:0]
		v.oscBig = false
	case c == 'P' || c == 'X' || c == '^' || c == '_':
		v.state = vtStr
	case c == 0x1b:
		v.state = vtEsc
	case c >= 0x20 && c <= 0x2f:
		v.state = vtEscInter
	default:
		v.state = vtGround
	}
}

// oscIs7501 reports whether the OSC that just ended is a valid OSC 7501
// record: one the daemon and the hosts accept. An invalid one does not
// replace a held status.
func (v *vtScanner) oscIs7501() bool {
	if v.oscBig || !bytes.HasPrefix(v.osc, []byte("7501;")) {
		return false
	}
	_, ok := parseOSC7501(string(v.osc[5:]))
	return ok
}
