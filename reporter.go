package main

import (
	"bufio"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// statusReporter is used by `agentproxy attach`. A host cannot see the agent
// (the view's foreground process is agentproxy), so the attach client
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

	// herdr: one worker sends report/release in order.
	seq       atomic.Int64
	lastState string
	jobs      chan []string
	workerEnd chan struct{}
	once      sync.Once
	// mu guards agent, closed and the jobs channel: finish can run on the
	// stdin goroutine (detach) while the read loop handles a status.
	mu     sync.Mutex
	closed bool
}

func newStatusReporter(sessionID, self, sock string, forceOSC bool, out *bufio.Writer) *statusReporter {
	r := &statusReporter{sessionID: sessionID, self: self, sock: sock, out: out}
	r.osc = forceOSC || os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("REX_BLOCK") != ""
	if os.Getenv("HERDR_PANE_ID") != "" {
		r.herdrPane = os.Getenv("HERDR_PANE_ID")
		r.herdrBin = herdrBin()
		r.seq.Store(time.Now().UnixMilli() * 1000)
		r.jobs = make(chan []string, 256)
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
func (r *statusReporter) write(data []byte) {
	r.out.Write(data)
	if r.vt.feed(data) {
		r.held = nil // the child's own record is newer
	}
	if r.held != nil && r.vt.ground() {
		r.out.Write(r.held)
		r.held = nil
	}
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
		r.enqueue(append([]string{"pane", "report-agent", r.herdrPane, "--source", "agentproxy",
			"--agent", r.agent, "--state", status, "--seq", r.nextSeq(), "--"}, r.resume()...))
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

func (r *statusReporter) enqueue(args []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	select {
	case r.jobs <- args:
	default:
		debugf("herdr report queue full; dropped %v", args)
	}
}

func (r *statusReporter) worker() {
	defer close(r.workerEnd)
	for args := range r.jobs {
		if out, err := runTimeout(5*time.Second, r.herdrBin, args...); err != nil {
			debugf("herdr %s: %v: %s", args[1], err, out)
		}
	}
}

// finish runs once, before the client exits (exit, detach, lost
// connection): it waits for queued reports, then releases the pane.
func (r *statusReporter) finish() {
	r.once.Do(func() {
		if r.herdrPane == "" {
			return
		}
		r.mu.Lock()
		r.closed = true
		close(r.jobs)
		agent := r.agent
		r.mu.Unlock()
		select {
		case <-r.workerEnd:
		case <-time.After(6 * time.Second):
		}
		if agent == "" {
			return
		}
		_, _ = runTimeout(5*time.Second, r.herdrBin, "pane", "release-agent", r.herdrPane,
			"--source", "agentproxy", "--agent", agent, "--seq", r.nextSeq())
	})
}

// ---------- escape-sequence scanner ----------

// vtScanner is a minimal escape-sequence state machine over the bytes the
// client writes. It knows when the stream is in the ground state (outside
// any sequence and any UTF-8 character), where a synthetic OSC is safe.
type vtScanner struct {
	state   int
	oscHead []byte // first bytes of the current OSC payload
	utf8    int    // UTF-8 continuation bytes still expected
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

// feed runs the bytes through the machine. It reports whether an OSC 7501
// record completed in them.
func (v *vtScanner) feed(p []byte) (osc7501 bool) {
	for _, c := range p {
		if v.step(c) {
			osc7501 = true
		}
	}
	return
}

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
			if len(v.oscHead) < 5 {
				v.oscHead = append(v.oscHead, c)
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
		v.oscHead = v.oscHead[:0]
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

func (v *vtScanner) oscIs7501() bool { return string(v.oscHead) == "7501;" }
