package main

// Tests for the hc and Rex plugin design (docs/design/host-plugins.md,
// section 5). Host CLIs are faked through runCmd/runOut/runTimeout, and the
// child process through startProcess, so these run on every OS.

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MikeChongCan/fleet-central/internal/ws"
)

// ---------- fake child process ----------

type fakeProc struct {
	mu     sync.Mutex
	events []string
	size   [2]uint16
	out    chan []byte
	exitCh chan int
	once   sync.Once
	gate   chan struct{} // when set, Write blocks until it is closed
}

func newFakeProc() *fakeProc {
	return &fakeProc{out: make(chan []byte, 16), exitCh: make(chan int, 1)}
}

func (f *fakeProc) Read(p []byte) (int, error) {
	b, ok := <-f.out
	if !ok {
		return 0, io.EOF
	}
	return copy(p, b), nil
}

func (f *fakeProc) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.events = append(f.events, fmt.Sprintf("write:%s@%dx%d", p, f.size[0], f.size[1]))
	g := f.gate
	f.mu.Unlock()
	if g != nil {
		<-g
	}
	return len(p), nil
}

func (f *fakeProc) Resize(c, r uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.size = [2]uint16{c, r}
	f.events = append(f.events, fmt.Sprintf("size:%dx%d", c, r))
	return nil
}

func (f *fakeProc) Signal(sig syscall.Signal) error {
	if sig != syscall.SIGINT {
		f.end(0)
	}
	return nil
}

func (f *fakeProc) end(code int) {
	f.once.Do(func() {
		close(f.out)
		f.exitCh <- code
	})
}

func (f *fakeProc) Wait() int    { return <-f.exitCh }
func (f *fakeProc) Close() error { return nil }
func (f *fakeProc) Pid() int     { return 1 }

func (f *fakeProc) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeProc) curSize() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("%dx%d", f.size[0], f.size[1])
}

func newFakeManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(Config{Scrollback: 1 << 20, IdleAfter: 200 * time.Millisecond, Mirror: "none", Self: "/bin/ap", Sock: "/tmp/ap.sock"})
	t.Cleanup(func() {
		for _, s := range m.List() {
			_ = m.Remove(s.ID)
		}
	})
	return m
}

func spawnFake(t *testing.T, m *Manager, o SpawnOpts) (*Session, *fakeProc) {
	t.Helper()
	fp := newFakeProc()
	old := startProcess
	startProcess = func([]string, string, []string, uint16, uint16) (procIO, error) { return fp, nil }
	defer func() { startProcess = old }()
	if len(o.Cmd) == 0 {
		o.Cmd = []string{"fake"}
	}
	if o.Cwd == "" {
		o.Cwd = "/work"
	}
	s, err := m.Spawn(o)
	if err != nil {
		t.Fatal(err)
	}
	return s, fp
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func osc(p string) string    { return "\x1b]7501;" + p + "\x1b\\" }
func oscBEL(p string) string { return "\x1b]7501;" + p + "\x07" }

func statusOf(s *Session) (string, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.source, s.lastOSC
}

// ---------- scanner ----------

func TestScannerBELAndST(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte("x" + oscBEL("state=blocked:app=a") + "y"))
	if st, src, _ := statusOf(s); st != "blocked" || src != "osc" {
		t.Fatalf("BEL: %s/%s", st, src)
	}
	s.onOutput([]byte(osc("state=idle:app=a")))
	if st, _, last := statusOf(s); st != "idle" || last != "state=idle:app=a" {
		t.Fatalf("ST: %s %q", st, last)
	}
}

func TestScannerSplitST(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte("\x1b]7501;state=blocked:app=a\x1b"))
	s.onOutput([]byte("\\rest"))
	if st, _, _ := statusOf(s); st != "blocked" {
		t.Fatalf("split ESC|\\: %s", st)
	}
}

func TestScannerSplitEscBracket(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte("abc\x1b"))
	s.onOutput([]byte("]7501;state=blocked:app=a\x07"))
	if st, _, _ := statusOf(s); st != "blocked" {
		t.Fatalf("split ESC|]: %s", st)
	}
}

func TestScannerLongRecordAcrossReads(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	p := "state=blocked:app=a:msg=" + strings.Repeat("QUFB", 100) // > 256 bytes
	rec := osc(p)
	s.onOutput([]byte(rec[:300]))
	s.onOutput([]byte(rec[300:]))
	if st, _, last := statusOf(s); st != "blocked" || last != p {
		t.Fatalf("long record: %s %d", st, len(last))
	}
}

func TestScannerUnknownStateIgnored(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte(osc("state=unknown:app=a")))
	s.mu.Lock()
	auth, src, last := s.oscAuth, s.source, s.lastOSC
	s.mu.Unlock()
	if auth || src != "heuristic" || last != "" {
		t.Fatalf("unknown state set authority: auth=%v src=%s last=%q", auth, src, last)
	}
}

func TestScannerMsgMustBeBase64(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte(osc("state=blocked:kind=permission:app=x:msg=hi"))) // hc and Rex reject it
	if _, src, last := statusOf(s); src != "heuristic" || last != "" {
		t.Fatalf("a record with a non-base64 msg was taken: %s %q", src, last)
	}
	s.onOutput([]byte(osc("state=blocked:kind=permission:app=x:msg=aGk=")))
	if st, src, _ := statusOf(s); st != "blocked" || src != "osc" {
		t.Fatalf("valid record: %s/%s", st, src)
	}
}

func TestScannerErrorMapsToBlocked(t *testing.T) {
	if st, ok := normalizeState("error"); !ok || st != "blocked" {
		t.Fatalf("error -> %s %v", st, ok)
	}
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte(osc("state=error:app=a")))
	if st, _, _ := statusOf(s); st != "blocked" {
		t.Fatalf("error: %s", st)
	}
}

// ---------- authority ----------

func TestOSCAuthorityIsSticky(t *testing.T) {
	m := newFakeManager(t) // IdleAfter 200ms
	s, _ := spawnFake(t, m, SpawnOpts{Name: "auth"})
	s.onOutput([]byte(osc("state=blocked:app=a")))
	s.onOutput([]byte("busy output\r\n"))
	// fresh output: the heuristic would say working
	m.tickStatus(time.Now())
	// past the old 30 s OSC cutoff, without waiting: the heuristic would say idle
	m.tickStatus(time.Now().Add(31 * time.Second))
	if st, src, _ := statusOf(s); st != "blocked" || src != "osc" {
		t.Fatalf("heuristic overrode OSC: %s/%s", st, src)
	}
}

func TestLastOSCUpdatedBySameStateMsgChange(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "auth"})
	s.onOutput([]byte(osc("state=blocked:app=a:msg=b25l")))
	s.onOutput([]byte(osc("state=blocked:app=a:msg=dHdv")))
	if _, _, last := statusOf(s); last != "state=blocked:app=a:msg=dHdv" {
		t.Fatalf("lastOSC = %q", last)
	}
}

// ---------- attach snapshot ----------

type wsMsg struct {
	op   byte
	data []byte
}

func readMsgs(t *testing.T, c *ws.Conn, n int) []wsMsg {
	t.Helper()
	var out []wsMsg
	done := make(chan struct{})
	go func() {
		defer close(done)
		for len(out) < n {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			out = append(out, wsMsg{op, data})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout: got %d of %d messages", len(out), n)
	}
	return out
}

func newFakeServer(t *testing.T, m *Manager) *httptest.Server {
	srv := httptest.NewServer((&API{m: m, token: "secret"}).Handler(true))
	t.Cleanup(srv.Close)
	return srv
}

func TestAttachSnapshotOrder(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "snap"})
	p := "state=blocked:kind=permission:app=a:msg=aGk="
	s.onOutput([]byte("before" + osc(p)))
	srv := newFakeServer(t, m)
	c := dialAttach(t, srv, "snap", "&passive=1")
	msgs := readMsgs(t, c, 3)
	if msgs[0].op != ws.OpText || !strings.Contains(string(msgs[0].data), `"hello"`) {
		t.Fatalf("first: %s", msgs[0].data)
	}
	if msgs[1].op != ws.OpBin || !strings.Contains(string(msgs[1].data), "before") {
		t.Fatalf("second is not the replay: %q", msgs[1].data)
	}
	m2 := parseServerMsg(msgs[2].data)
	if m2 == nil || m2.Type != "status" || m2.Status != "blocked" || m2.Source != "osc" || m2.OSC != p {
		t.Fatalf("initial status: %s", msgs[2].data)
	}
	s.onOutput([]byte("LIVE"))
	if live := readMsgs(t, c, 1); string(live[0].data) != "LIVE" {
		t.Fatalf("live: %q", live[0].data)
	}
}

func TestAttachSnapshotRace(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "race"})
	s.onOutput([]byte(osc("state=idle:app=a"))) // the first replay is never empty
	srv := newFakeServer(t, m)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			st := []string{"idle", "working", "blocked"}[i%3]
			s.onOutput([]byte(osc("state=" + st + ":app=a")))
		}
	}()
	for i := 0; i < 20; i++ {
		c := dialAttach(t, srv, "race", "&passive=1&replay=4096")
		msgs := readMsgs(t, c, 3)
		replay := string(msgs[1].data)
		k := strings.LastIndex(replay, "\x1b]7501;state=")
		last := replay[k+len("\x1b]7501;state="):]
		last = last[:strings.IndexByte(last, ':')]
		if m2 := parseServerMsg(msgs[2].data); m2 == nil || m2.Status != last {
			t.Fatalf("initial status %s, newest record in replay %s", msgs[2].data, last)
		}
		c.Close(1000, "")
	}
}

func TestAttachSnapshotOSCOlderThanReplayTail(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "old"})
	p := "state=blocked:app=a:msg=aGk="
	s.onOutput([]byte(osc(p) + strings.Repeat("z", 200)))
	srv := newFakeServer(t, m)
	c := dialAttach(t, srv, "old", "&passive=1&replay=16")
	msgs := readMsgs(t, c, 3)
	if strings.Contains(string(msgs[1].data), "7501") {
		t.Fatal("the replay should not hold the record")
	}
	if m2 := parseServerMsg(msgs[2].data); m2 == nil || m2.OSC != p || m2.Source != "osc" {
		t.Fatalf("initial status: %s", msgs[2].data)
	}
}

// ---------- reporter (attach client) ----------

func newTestReporter(t *testing.T, env map[string]string) (*statusReporter, *bytes.Buffer) {
	t.Helper()
	for _, k := range []string{"HC_TERMINAL_ID", "REX_BLOCK", "HERDR_PANE_ID", "HERDR_ENV"} {
		t.Setenv(k, env[k])
	}
	var buf bytes.Buffer
	return newStatusReporter("rev", "/bin/ap", "/tmp/ap.sock", false, bufio.NewWriter(&buf)), &buf
}

func TestReporterOldStyleStatusIsHeuristic(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "idle", "", "")
	if buf.String() != osc("state=idle:app=claude") {
		t.Fatalf("got %q", buf.String())
	}
}

func TestReporterNeverUnknown(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "unknown", "heuristic", "")
	r.onStatus("claude", "exited", "heuristic", "")
	r.onStatus("claude", "", "", "")
	if buf.Len() != 0 {
		t.Fatalf("wrote %q", buf.String())
	}
}

func TestReporterRexBlockEnablesOSC(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"REX_BLOCK": "block:1"})
	if !r.osc {
		t.Fatal("REX_BLOCK did not enable OSC")
	}
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "working", "heuristic", "")
	if buf.String() != osc("state=working:app=claude") {
		t.Fatalf("got %q", buf.String())
	}
	off, _ := newTestReporter(t, nil)
	if off.osc {
		t.Fatal("OSC on without a host")
	}
}

func TestReporterNoOSCOnLiveOSCSource(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "working", "heuristic", "")
	buf.Reset()
	r.onStatus("claude", "blocked", "osc", "state=blocked:app=claude")
	if buf.Len() != 0 {
		t.Fatalf("wrote %q on a live osc status", buf.String())
	}
}

func TestReporterSnapshotWritesRawOSC(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	p := "state=blocked:kind=permission:app=claude:msg=aGk="
	r.onStatus("claude", "blocked", "osc", p)
	if buf.String() != osc(p) {
		t.Fatalf("got %q", buf.String())
	}
}

func TestReporterSafeBoundaryLongOSCAndDCS(t *testing.T) {
	for _, tc := range []struct{ name, head, tail string }{
		{"osc", "replay\x1b]52;c;QUFB", "QkJC\x07after"},
		{"dcs", "replay\x1bPq#0;2;0;0;0", "#0~~\x1b\\after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
			r.onHello(&SessionInfo{ID: "s0123456789", Agent: "a"})
			r.write([]byte(tc.head)) // the replay ends inside the sequence
			r.onStatus("a", "idle", "heuristic", "")
			if strings.Contains(buf.String(), "7501") {
				t.Fatalf("synthetic OSC written inside a sequence: %q", buf.String())
			}
			r.write([]byte(tc.tail))
			// at the first ground transition: right after the terminator
			cut := strings.Index(tc.tail, "after")
			want := tc.head + tc.tail[:cut] + osc("state=idle:app=a") + tc.tail[cut:]
			if buf.String() != want {
				t.Fatalf("got  %q\nwant %q", buf.String(), want)
			}
		})
	}
}

func TestReporterHeuristicUpdateDuringSplitSequence(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "a"})
	r.onStatus("a", "working", "heuristic", "")
	buf.Reset()
	r.write([]byte("x\x1b[38;5"))
	r.onStatus("a", "idle", "heuristic", "")
	if strings.Contains(buf.String(), "7501") {
		t.Fatalf("written inside CSI: %q", buf.String())
	}
	r.write([]byte(";1mY"))
	if buf.String() != "x\x1b[38;5;1m"+osc("state=idle:app=a")+"Y" {
		t.Fatalf("got %q", buf.String())
	}
}

func TestReporterStaleSnapshotDroppedByChildRecord(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "a"})
	r.write([]byte("x\x1b]7501;state=work")) // a newer child record split across replay and live
	r.onStatus("a", "idle", "osc", "state=idle:app=a")
	r.write([]byte("ing:app=a\x1b\\"))
	if strings.Contains(buf.String(), "state=idle") {
		t.Fatalf("stale snapshot written: %q", buf.String())
	}
}

func TestStatusEventOrderedWithBytes(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "order"})
	_, sb, _, err := s.Attach(0, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.onOutput([]byte("A"))
	s.onOutput([]byte(osc("state=blocked:app=a")))
	s.onOutput([]byte("B"))
	var got []string
	for len(got) < 4 {
		select {
		case msg := <-sb.ch:
			if msg.status != nil {
				got = append(got, "status:"+msg.status.Status)
			} else if strings.Contains(string(msg.data), "7501") {
				got = append(got, "record")
			} else {
				got = append(got, string(msg.data))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("got %v", got)
		}
	}
	if strings.Join(got, ",") != "A,record,status:blocked,B" {
		t.Fatalf("order %v", got)
	}
}

func TestReporterHerdrSeqResumeAndRelease(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	old := runTimeout
	runTimeout = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		return nil, nil
	}
	t.Cleanup(func() { runTimeout = old })
	r, _ := newTestReporter(t, map[string]string{"HERDR_PANE_ID": "w1:p1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "working", "heuristic", "")
	r.onStatus("claude", "unknown", "heuristic", "")
	r.onStatus("claude", "idle", "heuristic", "")
	r.onStatus("claude", "blocked", "osc", "")
	waitFor(t, "blocked reported", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) > 0 && indexOf(calls[len(calls)-1], "blocked") >= 0
	})
	r.finish() // exit
	r.finish() // a detach racing the exit: still one release
	mu.Lock()
	defer mu.Unlock()
	// statuses not sent yet are coalesced, and dropped at finish
	if len(calls) < 2 || len(calls) > 4 {
		t.Fatalf("calls %v", calls)
	}
	var last int64
	for i, c := range calls {
		var seq int64
		for j := range c {
			if c[j] == "--seq" {
				fmt.Sscan(c[j+1], &seq)
			}
			if c[j] == "--state" && c[j+1] == "unknown" {
				t.Fatal("reported unknown")
			}
		}
		if seq <= last {
			t.Fatalf("seq not increasing: %v", calls)
		}
		last = seq
		if i < len(calls)-1 {
			if c[1] != "report-agent" || !strings.HasSuffix(strings.Join(c, " "), "-- fleet-central attach --sock /tmp/ap.sock s0123456789") &&
				!strings.HasSuffix(strings.Join(c, " "), "-- /bin/ap attach --sock /tmp/ap.sock s0123456789") {
				t.Fatalf("report without resume command: %v", c)
			}
		} else if c[1] != "release-agent" {
			t.Fatalf("last call is not release: %v", c)
		}
	}
}

// S24, S25: while a report is in flight, newer statuses coalesce to the
// latest one; finish drops a status not sent yet and releases after the
// report in flight.
func TestReporterHerdrCoalesceAndReleaseAfterInFlight(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	gate := make(chan struct{})
	old := runTimeout
	runTimeout = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		mu.Lock()
		first := len(calls) == 0
		call := args[1]
		for j := range args {
			if args[j] == "--state" {
				call += ":" + args[j+1]
			}
		}
		calls = append(calls, call)
		mu.Unlock()
		if first {
			<-gate
		}
		return nil, nil
	}
	t.Cleanup(func() { runTimeout = old })
	got := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(calls, ",")
	}
	r, _ := newTestReporter(t, map[string]string{"HERDR_PANE_ID": "w1:p1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "working", "heuristic", "")
	waitFor(t, "report in flight", func() bool { return got() == "report-agent:working" })
	for i := 0; i < 600; i++ { // more than any queue would hold
		r.onStatus("claude", []string{"idle", "blocked"}[i%2], "heuristic", "")
	}
	r.onStatus("claude", "idle", "heuristic", "")
	close(gate)
	waitFor(t, "coalesced report", func() bool { return got() == "report-agent:working,report-agent:idle" })
	gate = make(chan struct{}) // not used again: only the first call blocks
	r.onStatus("claude", "blocked", "heuristic", "")
	r.finish()
	if g := got(); g != "report-agent:working,report-agent:idle,release-agent" &&
		g != "report-agent:working,report-agent:idle,report-agent:blocked,release-agent" {
		t.Fatalf("calls %s", g)
	}
}

func TestReporterFinishRacesStatus(t *testing.T) {
	old := runTimeout
	runTimeout = func(time.Duration, string, ...string) ([]byte, error) { return nil, nil }
	t.Cleanup(func() { runTimeout = old })
	r, _ := newTestReporter(t, map[string]string{"HERDR_PANE_ID": "w1:p1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	done := make(chan struct{})
	go func() { // the read loop
		defer close(done)
		for i := 0; i < 200; i++ {
			r.onStatus("claude", []string{"working", "idle"}[i%2], "heuristic", "")
		}
	}()
	r.finish() // a detach on the stdin goroutine
	<-done     // no send on a closed channel
}

func TestNoResizeAfterExit(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "gone"})
	sb := attachSized(t, s, false, 100, 30)
	fp.end(0)
	<-s.done
	n := len(fp.log())
	s.ResizeFrom(sb, 50, 10)
	if err := s.Resize(60, 20, false); err == nil {
		t.Fatal("direct resize after exit did not fail")
	}
	if len(fp.log()) != n {
		t.Fatalf("resize applied after exit: %v", fp.log()[n:])
	}
}

// ---------- IDs ----------

func TestAttachByNameBindsReporterToID(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	srv := newFakeServer(t, m)
	c := dialAttach(t, srv, "rev", "&passive=1")
	msgs := readMsgs(t, c, 1)
	r, _ := newTestReporter(t, nil)
	r.onHello(parseServerMsg(msgs[0].data).Session)
	if r.sessionID != s.ID || r.resume()[len(r.resume())-1] != s.ID {
		t.Fatalf("reporter bound to %q, resume %v; want %s", r.sessionID, r.resume(), s.ID)
	}
}

func TestOldIDDoesNotAttachToReusedName(t *testing.T) {
	m := newFakeManager(t)
	s1, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	if err := m.Remove("rev"); err != nil {
		t.Fatal(err)
	}
	s2, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	if s1.ID == s2.ID {
		t.Fatal("same id")
	}
	srv := newFakeServer(t, m)
	resp, err := http.Get(srv.URL + "/v1/sessions/" + s1.ID + "/attach?token=secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("attach old id: %d", resp.StatusCode)
	}
}

func TestIDShapedNameRejected(t *testing.T) {
	m := newFakeManager(t)
	if _, err := m.Spawn(SpawnOpts{Name: "s0123456789", Cmd: []string{"fake"}}); err == nil || !strings.Contains(err.Error(), "session ID") {
		t.Fatalf("err = %v", err)
	}
}

// ---------- names ----------

func TestCheckNameTable(t *testing.T) {
	for n, ok := range map[string]bool{
		"rev": true, "a": true, "claude-1": true, "x_y-z9": true, strings.Repeat("a", 32): true,
		"": false, "Rev": false, "-x": false, "_x": false, "a b": false, "a/b": false, "a.b": false,
		strings.Repeat("a", 33): false, "s0123456789": false, "s012345678": true, "sabcdefabcd": false,
	} {
		if err := checkName(n); (err == nil) != ok {
			t.Errorf("checkName(%q) = %v, want ok=%v", n, err, ok)
		}
	}
}

func TestAutoNames(t *testing.T) {
	for _, tc := range []struct {
		base string
		n    int
		want string
	}{
		{".tool", 1, "tool-1"}, {"_", 1, "s-1"}, {"Claude Code", 2, "claude-code-2"}, {"cc.app!!x", 3, "cc-app-x-3"},
	} {
		if got := autoName(tc.base, tc.n); got != tc.want {
			t.Errorf("autoName(%q,%d) = %q, want %q", tc.base, tc.n, got, tc.want)
		}
	}
	m := newFakeManager(t)
	long := "/bin/" + strings.Repeat("Abcdefghij", 4) // 40 characters
	a, _ := spawnFake(t, m, SpawnOpts{Cmd: []string{long}})
	b, _ := spawnFake(t, m, SpawnOpts{Cmd: []string{long}})
	if a.Name == b.Name || len(a.Name) > 32 || len(b.Name) > 32 || checkName(a.Name) != nil || checkName(b.Name) != nil {
		t.Fatalf("names %q %q", a.Name, b.Name)
	}
}

// ---------- size ----------

func attachSized(t *testing.T, s *Session, passive bool, c, r uint16) *sub {
	t.Helper()
	_, sb, _, err := s.Attach(0, passive, c, r)
	if err != nil {
		t.Fatal(err)
	}
	s.attached(sb)
	go func() { // drain, as a real client would
		for range sb.ch {
		}
	}()
	return sb
}

func typeFrom(s *Session, sb *sub, data string) {
	_ = s.InputFrom(sb, !isTerminalReply([]byte(data)), func() error { return s.Write([]byte(data)) })
}

func TestSizeLastAttachOwns(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	attachSized(t, s, false, 100, 30)
	attachSized(t, s, false, 80, 24)
	if fp.curSize() != "80x24" {
		t.Fatalf("size %s, want B's 80x24", fp.curSize())
	}
}

func TestSizeTypistSizeBeforeBytes(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	attachSized(t, s, false, 80, 24)
	typeFrom(s, a, "x")
	l := fp.log()
	if l[len(l)-1] != "write:x@100x30" {
		t.Fatalf("A's bytes not at A's size: %v", l)
	}
}

func TestSizeNonOwnerResizeThenType(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	attachSized(t, s, false, 80, 24)
	s.ResizeFrom(a, 120, 40)
	if fp.curSize() != "80x24" {
		t.Fatalf("non-owner resize applied: %s", fp.curSize())
	}
	typeFrom(s, a, "y")
	if l := fp.log(); l[len(l)-1] != "write:y@120x40" {
		t.Fatalf("log %v", l)
	}
}

func TestSizePassiveTypistNoOwnership(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	attachSized(t, s, false, 100, 30)
	p := attachSized(t, s, true, 50, 10)
	typeFrom(s, p, "z")
	if l := fp.log(); l[len(l)-1] != "write:z@100x30" {
		t.Fatalf("log %v", l)
	}
}

func TestSizeTerminalRepliesNoOwnership(t *testing.T) {
	for in, reply := range map[string]bool{
		"\x1b[12;40R": true, "\x1b[?62;22c": true, "\x1b[>1;10;0c": true, "\x1b[0n": true, "\x1b[I": true, "\x1b[O": true,
		"\x1b]11;rgb:0000/0000/0000\x07": true, "\x1b]10;rgb:ffff/ffff/ffff\x1b\\": true, "\x1bP>|xterm\x1b\\": true,
		"\x1b[I\x1b[12;1R": true,
		"\x1b[?1u":         true, "\x1b[?31u": true, "\x1b[?2026;2$y": true, "\x1b[4;1$y": true, "\x1b[?1u\x1b[?2004;1$y": true,
		"\x1b[97u": false, "\x1b[97;5u": false, "\x1b[?u": false, "\x1b[?1;2u": false, "\x1b[?2026$y": false, "\x1b[1;2#y": false, "\x1b[?1$": false,
		"a": false, "\x1b[A": false, "\r": false, "\x1b[12;40Rx": false, "": false, "\x1b": false, "\x1b[3~": false,
	} {
		if got := isTerminalReply([]byte(in)); got != reply {
			t.Errorf("isTerminalReply(%q) = %v", in, got)
		}
	}
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	attachSized(t, s, false, 80, 24)
	typeFrom(s, a, "\x1b[5;1R")
	typeFrom(s, a, "\x1b[I")
	if fp.curSize() != "80x24" {
		t.Fatalf("a terminal reply took ownership: %s", fp.curSize())
	}
}

func TestSizeOwnerLeavesOrOverflows(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	b := attachSized(t, s, false, 80, 24)
	s.Detach(b)
	if fp.curSize() != "100x30" {
		t.Fatalf("after owner detach: %s", fp.curSize())
	}
	// an owner that never reads overflows
	_, c, _, _ := s.Attach(0, false, 90, 20)
	s.attached(c)
	if fp.curSize() != "90x20" {
		t.Fatalf("c not owner: %s", fp.curSize())
	}
	for i := 0; i < cap(c.ch)+1; i++ {
		s.onOutput([]byte("x"))
		if len(a.ch) > cap(a.ch)/2 {
			// let a's reader catch up: only c (which never reads) may
			// overflow, even on a loaded machine
			waitFor(t, "a drains", func() bool { return len(a.ch) < cap(a.ch)/4 })
		}
	}
	waitFor(t, "fallback after overflow", func() bool { return fp.curSize() == "100x30" })
}

func TestSizeConcurrentHandoffAndResize(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	b := attachSized(t, s, false, 80, 24)
	for i := 0; i < 50; i++ {
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); typeFrom(s, a, "a") }()
		go func() { defer wg.Done(); s.ResizeFrom(b, uint16(60+i), 20) }()
		go func() { defer wg.Done(); typeFrom(s, b, "b") }()
		wg.Wait()
		s.mu.Lock()
		want := fmt.Sprintf("%dx%d", s.owner.cols, s.owner.rows)
		s.mu.Unlock()
		if got := fp.curSize(); got != want {
			t.Fatalf("round %d: size %s, final owner has %s", i, got, want)
		}
	}
}

func TestSizeTwoConcurrentTypists(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	b := attachSized(t, s, false, 80, 24)
	var wg sync.WaitGroup
	for _, x := range []struct {
		sb *sub
		k  string
	}{{a, "A"}, {b, "B"}} {
		x := x
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				typeFrom(s, x.sb, x.k)
			}
		}()
	}
	wg.Wait()
	for _, e := range fp.log() {
		if (strings.HasPrefix(e, "write:A") && e != "write:A@100x30") || (strings.HasPrefix(e, "write:B") && e != "write:B@80x24") {
			t.Fatalf("bytes at the wrong size: %s", e)
		}
	}
}

func TestOverflowWhileInputBlockedKeepsDraining(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "drain"})
	gate := make(chan struct{})
	fp.mu.Lock()
	fp.gate = gate
	fp.mu.Unlock()
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	_, owner, _, _ := s.Attach(0, false, 100, 30) // never reads: it will overflow
	s.attached(owner)
	go typeFrom(s, owner, "stuck") // holds sizeMu while the write blocks
	waitFor(t, "blocked write", func() bool {
		for _, e := range fp.log() {
			if strings.HasPrefix(e, "write:stuck") {
				return true
			}
		}
		return false
	})
	done := make(chan struct{})
	go func() {
		for i := 0; i < cap(owner.ch)+200; i++ {
			s.onOutput([]byte("out"))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the output loop waited on the blocked input write")
	}
	if s.Info().Clients != 0 {
		t.Fatal("overflowed owner not dropped")
	}
	close(gate)
}

// ---------- paths ----------

func TestRelativeSockGivesAbsoluteViewerSock(t *testing.T) {
	t.Setenv("AGENTPROXY_SOCK", "rel.sock")
	want, _ := filepath.Abs("rel.sock")
	if absSockPath() != want {
		t.Fatalf("absSockPath = %q", absSockPath())
	}
	f := newFakeHosts(t)
	m := NewManager(Config{Scrollback: 1024, IdleAfter: time.Second, Mirror: "none", Self: "/bin/ap"})
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	t.Cleanup(func() { _ = m.Remove(s.ID) })
	m.Open(s, []string{"hc"}, true)
	run := f.find("hc", "run")
	if run == nil || !strings.Contains(strings.Join(run, " "), "attach --viewer --sock "+want+" "+s.ID) {
		t.Fatalf("hc run %v", run)
	}
}

// ---------- old daemon ----------

func shortSockDir(t *testing.T) string {
	base := ""
	if runtime.GOOS != "windows" {
		base = "/tmp"
	}
	d, err := os.MkdirTemp(base, "apt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func serveUnix(t *testing.T, h http.Handler) {
	sock := filepath.Join(shortSockDir(t), "s.sock")
	t.Setenv("AGENTPROXY_SOCK", sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets: %v", err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

func TestHerdrOpenFallsBackOnOldDaemon(t *testing.T) {
	info := SessionInfo{ID: "s0123456789", Name: "rev", Cwd: "/w"}
	mux := http.NewServeMux() // an old daemon: no open route
	mux.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, info) })
	serveUnix(t, mux)
	t.Setenv("HERDR_BIN_PATH", "herdr")
	f := newFakeHosts(t)
	if _, err := openInDaemon("rev", []string{"herdr"}, true); err != errOldDaemon {
		t.Fatalf("err = %v", err)
	}
	if err := openHerdr("rev"); err != nil {
		t.Fatal(err)
	}
	run := f.find("herdr", "pane")
	if f.find("herdr", "tab") == nil || run == nil || run[len(run)-1] != shellJoin(viewerArgv(selfPath(), absSockPath(), "s0123456789")) {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestOpenOverUnixSocket(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	serveUnix(t, (&API{m: m}).Handler(false))
	f := newFakeHosts(t)
	res, err := openInDaemon("rev", []string{"hc"}, true)
	if err != nil || len(res) != 1 || res[0].Action != "created" {
		t.Fatalf("res %v err %v", res, err)
	}
	f.hcLive[s.ID] = "rev"
	if res, _ := openInDaemon(s.ID, []string{"hc"}, true); res[0].Action != "exists" {
		t.Fatalf("second open %v", res)
	}
}

// ---------- open: fake hosts ----------

type fakeHosts struct {
	mu    sync.Mutex
	calls [][]string
	// hc
	hcLive    map[string]string // session id -> terminal name (labeled live terminals)
	hcNames   map[string]bool   // names of live terminals
	hcTakenRu map[string]bool   // names whose `hc run` fails with name_taken
	// rex
	rexSessions string            // `rex ls --json` output
	rexWindows  string            // `rex window ls --json` output
	rexProc     map[string]string // block id -> process JSON
}

func newFakeHosts(t *testing.T) *fakeHosts {
	f := &fakeHosts{hcLive: map[string]string{}, hcNames: map[string]bool{}, hcTakenRu: map[string]bool{},
		rexSessions: `{"sessions":[]}`, rexWindows: `{"windows":[]}`, rexProc: map[string]string{}}
	oldCmd, oldOut := runCmd, runOut
	runCmd, runOut = f.run, f.run
	t.Cleanup(func() { runCmd, runOut = oldCmd, oldOut })
	return f
}

func (f *fakeHosts) run(name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	fail := fmt.Errorf("exit status 1")
	switch {
	case name == "hc" && args[0] == "ls":
		id := strings.TrimPrefix(args[len(args)-1], hcLabel+"=")
		if n, ok := f.hcLive[id]; ok {
			return []byte(`{"terminals":[{"name":"` + n + `","state":"live"}]}`), nil
		}
		return []byte(`{"terminals":[]}`), nil
	case name == "hc" && args[0] == "get":
		if f.hcNames[args[1]] {
			return []byte(`{"name":"` + args[1] + `","state":"live"}`), nil
		}
		return []byte(`{"error":{"kind":"not_found"}}`), fail
	case name == "hc" && args[0] == "run":
		n := args[indexOf(args, "--name")+1]
		if f.hcTakenRu[n] {
			return []byte(`{"error":{"kind":"name_taken","message":"a live terminal is already named"}}`), fail
		}
		return []byte(`{"address":"t1"}`), nil
	case name == "rex" && args[0] == "ls":
		return []byte(f.rexSessions), nil
	case name == "rex" && args[0] == "window":
		return []byte(f.rexWindows), nil
	case name == "rex" && args[0] == "api":
		method := args[len(args)-2]
		if method == "com.superlogical.terminal.process" {
			var req struct {
				Block string `json:"block_id"`
			}
			_ = json.Unmarshal([]byte(args[len(args)-1]), &req)
			if e, ok := strings.CutPrefix(f.rexProc[req.Block], "ERR:"); ok {
				return nil, fmt.Errorf("%s", e)
			}
			return []byte(f.rexProc[req.Block]), nil
		}
		return []byte(`{}`), nil
	case name == "herdr" && args[0] == "tab":
		return []byte(`{"result":{"root_pane":{"pane_id":"w1:p9"}}}`), nil
	}
	return []byte(`{}`), nil
}

func indexOf(a []string, s string) int {
	for i, x := range a {
		if x == s {
			return i
		}
	}
	return -1
}

// find returns the last call whose program and first argument match.
func (f *fakeHosts) find(name, arg0 string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if c := f.calls[i]; c[0] == name && len(c) > 1 && c[1] == arg0 {
			return c
		}
	}
	return nil
}

func (f *fakeHosts) findAPI(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if c := f.calls[i]; c[0] == "rex" && c[1] == "api" && c[len(c)-2] == method {
			return c
		}
	}
	return nil
}

func openOne(t *testing.T, m *Manager, s *Session, target string, focus bool) OpenResult {
	t.Helper()
	res := m.Open(s, []string{target}, focus)
	if len(res) != 1 {
		t.Fatalf("res %v", res)
	}
	return res[0]
}

func TestOpenHCExistingLabelGivesExists(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	f := newFakeHosts(t)
	f.hcLive[s.ID] = "rev"
	if r := openOne(t, m, s, "hc", true); r.Action != "exists" || f.find("hc", "run") != nil {
		t.Fatalf("r %v calls %v", r, f.calls)
	}
}

func TestOpenHCNameClash(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "a-name-that-is-longer-than-20"})
	f := newFakeHosts(t)
	f.hcNames[s.Name] = true // another terminal holds the name
	if r := openOne(t, m, s, "hc", true); r.Action != "created" {
		t.Fatalf("r %v", r)
	}
	run := f.find("hc", "run")
	want := "a-name-that-is-longe-" + s.ID
	if got := run[indexOf(run, "--name")+1]; got != want || len(got) > 32 {
		t.Fatalf("name %q, want %q", got, want)
	}
	f.hcLive[s.ID] = want
	if r := openOne(t, m, s, "hc", true); r.Action != "exists" {
		t.Fatalf("second open %v", r)
	}
}

// testDir is an absolute directory on every OS ("/w" is not absolute on Windows).
var testDir = func() string { d, _ := filepath.Abs(filepath.FromSlash("/w")); return d }()

func TestOpenHCRunArgv(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev", Cwd: testDir})
	f := newFakeHosts(t)
	openOne(t, m, s, "hc", false)
	got := strings.Join(f.find("hc", "run"), " ")
	want := "hc run --bg --rm --no-parent --outlive-parent --cwd " + testDir + " --name rev --label agentproxy.session=" + s.ID +
		" -- /bin/ap attach --viewer --sock /tmp/ap.sock " + s.ID
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// With a Herdr space set, hc views carry herdr.space and herdr.tab, so the
// Herdr desktop app shows them (one tab per session).
func TestOpenHCHerdrAppLabels(t *testing.T) {
	m := newFakeManager(t)
	m.cfg.HerdrSpace = "agentproxy"
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev", Cwd: testDir})
	f := newFakeHosts(t)
	openOne(t, m, s, "hc", false)
	got := strings.Join(f.find("hc", "run"), " ")
	if !strings.Contains(got, "--label herdr.space=agentproxy --label herdr.tab="+s.ID+" --") {
		t.Fatalf("hc run %q has no Herdr labels", got)
	}
}

func TestOpenHCConflictOnBothNamesRetriesAP(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	f := newFakeHosts(t)
	f.hcNames["rev"] = true
	f.hcTakenRu["rev-"+s.ID] = true // another hc client won the race
	if r := openOne(t, m, s, "hc", true); r.Action != "created" {
		t.Fatalf("r %v", r)
	}
	run := f.find("hc", "run")
	if got := run[indexOf(run, "--name")+1]; got != "ap-"+s.ID {
		t.Fatalf("retry name %q", got)
	}
}

func rexWindowsJSON(blocks map[string]string) string {
	var bs []string
	for id, label := range blocks {
		bs = append(bs, `{"block_id":"`+id+`","label":"`+label+`"}`)
	}
	return `{"windows":[{"window_id":"window:1","label":"rev","layers":[{"blocks":[` + strings.Join(bs, ",") + `]}]}]}`
}

const rexLive = `{"last_exit":null,"child":{"pid":5,"name":"login"}}`

func newRexFake(t *testing.T) (*Manager, *Session, *fakeHosts) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev", Cwd: testDir})
	f := newFakeHosts(t)
	f.rexSessions = `{"sessions":[{"session_id":"session:9","label":"agentproxy"}]}`
	return m, s, f
}

func TestOpenRexExistingBlockGivesFocus(t *testing.T) {
	m, s, f := newRexFake(t)
	f.rexWindows = rexWindowsJSON(map[string]string{"block:1": "agentproxy:" + s.ID})
	f.rexProc["block:1"] = rexLive
	if r := openOne(t, m, s, "rex", true); r.Action != "focused" {
		t.Fatalf("r %v", r)
	}
	if c := f.findAPI("session.focus_block"); c == nil || !strings.Contains(c[len(c)-1], "block:1") {
		t.Fatalf("no focus_block: %v", f.calls)
	}
	if f.findAPI("session.new_window") != nil {
		t.Fatal("new window created")
	}
}

func TestOpenRexSameNameOtherIDGivesNewWindow(t *testing.T) {
	m, s, f := newRexFake(t)
	f.rexWindows = rexWindowsJSON(map[string]string{"block:1": "agentproxy:s9999999999"})
	f.rexProc["block:1"] = rexLive
	if r := openOne(t, m, s, "rex", true); r.Action != "created" || f.findAPI("session.new_window") == nil {
		t.Fatalf("r %v calls %v", r, f.calls)
	}
}

func TestOpenRexLiveDeadStarting(t *testing.T) {
	m, s, f := newRexFake(t)
	f.rexWindows = rexWindowsJSON(map[string]string{"block:1": "agentproxy:" + s.ID})
	f.rexProc["block:1"] = rexLive
	if r := openOne(t, m, s, "rex", false); r.Action != "exists" || f.findAPI("session.focus_block") != nil {
		t.Fatalf("live, focus off: %v", r)
	}
	f.rexProc["block:1"] = `{"last_exit":{"exit_code":0},"home":"/Users/x"}`
	if r := openOne(t, m, s, "rex", true); r.Action != "created" {
		t.Fatalf("dead: %v", r)
	}
	if c := f.findAPI("block.close"); c == nil || !strings.Contains(c[len(c)-1], "block:1") {
		t.Fatalf("dead block not closed: %v", f.calls)
	}
	f.calls = nil
	f.rexProc["block:1"] = `{"last_exit":null,"home":"/Users/x"}`
	if r := openOne(t, m, s, "rex", true); r.Action != "focused" || f.findAPI("block.close") != nil {
		t.Fatalf("starting: %v", r)
	}
}

func TestOpenRexFullSessionIDAndCwd(t *testing.T) {
	m, s, f := newRexFake(t)
	m.cfg.RexSession = "session:9"
	f.rexSessions = `{"sessions":[{"session_id":"session:9","label":"work"}]}`
	if r := openOne(t, m, s, "rex", true); r.Action != "created" {
		t.Fatalf("r %v", r)
	}
	c := f.findAPI("session.new_window")
	if c == nil || c[indexOf(c, "-s")+1] != "session:9" {
		t.Fatalf("calls %v", f.calls)
	}
	var req struct {
		Label  string `json:"window_label"`
		Focus  bool   `json:"focus"`
		Layout struct {
			Block struct {
				Flavor, Label string
				Options       struct {
					Command []string `json:"command"`
					Shell   string   `json:"shell"`
					Cwd     string   `json:"cwd"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(c[len(c)-1]), &req); err != nil {
		t.Fatal(err)
	}
	b := req.Layout.Block
	if req.Label != "rev" || !req.Focus || b.Flavor != rexShellFlavor || b.Label != "agentproxy:"+s.ID ||
		b.Options.Shell != "none" || b.Options.Cwd != testDir ||
		strings.Join(b.Options.Command, " ") != "/bin/ap attach --viewer --sock /tmp/ap.sock "+s.ID {
		t.Fatalf("request %s", c[len(c)-1])
	}
}

func TestOpenRexCreatesMissingSession(t *testing.T) {
	m, s, f := newRexFake(t)
	f.rexSessions = `{"sessions":[{"session_id":"session:1","label":"other"}]}`
	if r := openOne(t, m, s, "rex", false); r.Action != "created" {
		t.Fatalf("r %v", r)
	}
	c := f.findAPI("session.create")
	if c == nil || !strings.Contains(c[len(c)-1], `"label":"agentproxy"`) || !strings.Contains(c[len(c)-1], `"agentproxy:`+s.ID+`"`) {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestMirrorFocus(t *testing.T) {
	m, s, f := newRexFake(t)
	m.mirror(s, "rex")
	c := f.findAPI("session.new_window")
	if c == nil || !strings.Contains(c[len(c)-1], `"focus":false`) {
		t.Fatalf("mirror took focus: %v", c)
	}
	t.Setenv("HERDR_BIN_PATH", "herdr")
	p, _ := spawnFake(t, m, SpawnOpts{Name: "plug", Origin: "herdr-plugin"})
	m.mirror(p, "herdr")
	if c := f.find("herdr", "tab"); c == nil || indexOf(c, "--focus") < 0 {
		t.Fatalf("herdr-plugin spawn lost focus: %v", c)
	}
	m.mirror(s, "herdr")
	if c := f.find("herdr", "tab"); indexOf(c, "--no-focus") < 0 {
		t.Fatalf("herdr mirror took focus: %v", c)
	}
}

func TestOpenExitedSessionRejected(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "gone"})
	f := newFakeHosts(t)
	fp.end(3)
	<-s.done
	if r := openOne(t, m, s, "hc", true); r.Error == "" || len(f.calls) != 0 {
		t.Fatalf("r %v calls %v", r, f.calls)
	}
	srv := httptest.NewServer((&API{m: m}).Handler(false))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/sessions/gone/open", "application/json", strings.NewReader(`{"targets":["hc"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestOpenRefusedOnTCPAndUplink(t *testing.T) {
	m := newFakeManager(t)
	spawnFake(t, m, SpawnOpts{Name: "rev"})
	srv := newFakeServer(t, m)
	req, _ := http.NewRequest("POST", srv.URL+"/v1/sessions/rev/open", strings.NewReader(`{"targets":["hc"]}`))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("TCP open: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/v1/rpc", strings.NewReader(`{"type":"open","id":"rev"}`))
	req.Header.Set("Authorization", "Bearer secret")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("/v1/rpc served open")
	}
	if _, err := m.Exec(Cmd{Type: "open", ID: "rev"}); err == nil { // the uplink runs Exec
		t.Fatal("Exec served open")
	}
}

// ---------- lifecycle ----------

func TestClosingViewerLeavesChildRunning(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "life"})
	srv := newFakeServer(t, m)
	c := dialAttach(t, srv, "life", "&cols=80&rows=24")
	readMsgs(t, c, 2)
	waitFor(t, "client attached", func() bool { return s.Info().Clients == 1 })
	c.Close(1000, "detach")
	waitFor(t, "client gone", func() bool { return s.Info().Clients == 0 })
	time.Sleep(100 * time.Millisecond)
	if s.Info().Exited {
		t.Fatal("closing the viewer ended the session")
	}
}

// ---------- review round 5 ----------

// S19: herdr-open via the daemon carries the caller's herdr socket, and the
// daemon still uses its own --herdr-bin.
func TestOpenHerdrPassesCallerSocket(t *testing.T) {
	m := newFakeManager(t)
	m.cfg.HerdrBin = "/opt/herdr"
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	serveUnix(t, (&API{m: m}).Handler(false))
	f := newFakeHosts(t)
	type call struct {
		name string
		env  []string
		args []string
	}
	var mu sync.Mutex
	var calls []call
	old := runEnv
	runEnv = func(env []string, out bool, name string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, call{name, env, args})
		mu.Unlock()
		return f.run("herdr", args...)
	}
	t.Cleanup(func() { runEnv = old })
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/caller-herdr.sock")
	if err := openHerdr(s.Name); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("herdr calls %v (runCmd/runOut calls %v)", calls, f.calls)
	}
	for _, c := range calls {
		if c.name != "/opt/herdr" || indexOf(c.env, "HERDR_SOCKET_PATH=/tmp/caller-herdr.sock") < 0 {
			t.Fatalf("herdr call %s %v env %v", c.name, c.args, c.env)
		}
	}
}

// S19 (round 2): a caller with no HERDR_SOCKET_PATH gets herdr's default
// socket, not the daemon's own.
func TestOpenHerdrCallerWithoutSocketDropsDaemonSocket(t *testing.T) {
	m := newFakeManager(t)
	m.cfg.HerdrBin = "/opt/herdr"
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rev"})
	serveUnix(t, (&API{m: m}).Handler(false))
	f := newFakeHosts(t)
	var mu sync.Mutex
	var envs [][]string
	old := runEnv
	runEnv = func(env []string, out bool, name string, args ...string) ([]byte, error) {
		mu.Lock()
		envs = append(envs, env)
		mu.Unlock()
		return f.run("herdr", args...)
	}
	t.Cleanup(func() { runEnv = old })
	t.Setenv("HERDR_SOCKET_PATH", "")
	if err := openHerdr(s.Name); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(envs) != 2 {
		t.Fatalf("herdr calls %v", envs)
	}
	for _, e := range envs {
		if indexOf(e, "-HERDR_SOCKET_PATH") < 0 {
			t.Fatalf("env %v keeps the daemon's herdr socket", e)
		}
	}
}

// S22 (round 2): ".." in a relative cwd follows symlinks like the OS does;
// it is not cleaned away lexically.
func TestSpawnRelativeCwdKeepsDotDotThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. lexically (filepath.Abs), like Win32; see TestAbsNoCleanWindows")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real", "inner")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "lnk")); err != nil {
		t.Skip("no symlinks:", err)
	}
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "dotdot", Cwd: "lnk" + string(filepath.Separator) + ".."})
	got, err := filepath.EvalSymlinks(s.Info().Cwd)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(dir, "real"))
	if got != want {
		t.Fatalf("cwd %s resolves to %s, want %s", s.Info().Cwd, got, want)
	}
}

// S26 (round 2): the daemon ignores a complete record longer than the
// viewer's limit, so both accept the same records.
func TestScannerRecordOverLimitIgnored(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	s.onOutput([]byte(osc("state=blocked:app=a:msg=" + strings.Repeat("QUFB", oscTailMax/4+1))))
	if st, _, _ := statusOf(s); st == "blocked" {
		t.Fatal("record over the limit was accepted")
	}
}

// S31: shutdown waits for a herdr report that is already in flight, then
// releases.
func TestReporterFinishWaitsForInFlightReport(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	gate := make(chan struct{})
	old := runTimeout
	runTimeout = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		mu.Lock()
		first := len(calls) == 0
		calls = append(calls, args[1])
		mu.Unlock()
		if first {
			<-gate
		}
		return nil, nil
	}
	t.Cleanup(func() { runTimeout = old })
	got := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(calls, ",")
	}
	r, _ := newTestReporter(t, map[string]string{"HERDR_PANE_ID": "w1:p1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "claude"})
	r.onStatus("claude", "working", "heuristic", "")
	waitFor(t, "report in flight", func() bool { return got() == "report-agent" })
	done := make(chan struct{})
	go func() { r.finish(); close(done) }()
	time.Sleep(150 * time.Millisecond)
	if g := got(); g != "report-agent" {
		t.Fatalf("release ran while a report was in flight: %s", g)
	}
	select {
	case <-done:
		t.Fatal("finish returned while a report was in flight")
	default:
	}
	close(gate)
	<-done
	if g := got(); g != "report-agent,release-agent" {
		t.Fatalf("calls %s", g)
	}
}

// S20: a client blocked writing to a child that does not read stdin must not
// stop a new viewer from getting live output.
func TestBlockedInputDoesNotStallNewAttach(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "stall"})
	gate := make(chan struct{})
	fp.mu.Lock()
	fp.gate = gate
	fp.mu.Unlock()
	defer close(gate)
	srv := newFakeServer(t, m)
	a := dialAttach(t, srv, "stall", "&cols=100&rows=30")
	readMsgs(t, a, 2) // hello, status
	if err := a.WriteBinary([]byte("stuck")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "blocked write", func() bool {
		for _, e := range fp.log() {
			if strings.HasPrefix(e, "write:stuck") {
				return true
			}
		}
		return false
	})
	p := dialAttach(t, srv, "stall", "&passive=1")
	readMsgs(t, p, 2)
	b := dialAttach(t, srv, "stall", "&cols=80&rows=24")
	readMsgs(t, b, 2)
	waitFor(t, "three clients", func() bool { return s.Info().Clients == 3 })
	s.onOutput([]byte("LIVE"))
	if got := readMsgs(t, p, 1); string(got[0].data) != "LIVE" {
		t.Fatalf("passive viewer got %q", got[0].data)
	}
	if got := readMsgs(t, b, 1); string(got[0].data) != "LIVE" {
		t.Fatalf("active viewer got %q", got[0].data)
	}
}

// S21: a JSON input that holds only a terminal reply, or that is invalid or
// empty, does not take ownership.
func TestJSONInputReplyOrInvalidNoOwnership(t *testing.T) {
	m := newFakeManager(t)
	_, fp := spawnFake(t, m, SpawnOpts{Name: "json"})
	srv := newFakeServer(t, m)
	a := dialAttach(t, srv, "json", "&cols=100&rows=30")
	readMsgs(t, a, 2)
	waitFor(t, "A size", func() bool { return fp.curSize() == "100x30" })
	b := dialAttach(t, srv, "json", "&cols=80&rows=24")
	readMsgs(t, b, 2)
	waitFor(t, "B owns", func() bool { return fp.curSize() == "80x24" })
	runtime.GC() // a GC here must not close b's connection (it did once in CI)
	time.Sleep(50 * time.Millisecond)
	cpr := base64.StdEncoding.EncodeToString([]byte("\x1b[5;1R"))
	for _, msg := range []string{
		`{"type":"input","data_b64":"!!!"}`,
		`{"type":"input"}`,
		`{"type":"input","keys":["no-such-key"]}`,
		`{"type":"input","data_b64":"` + cpr + `"}`,
	} {
		if err := a.WriteText([]byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "CPR written", func() bool {
		for _, e := range fp.log() {
			if strings.HasPrefix(e, "write:\x1b[5;1R") {
				return true
			}
		}
		return false
	})
	if got := fp.curSize(); got != "80x24" {
		t.Fatalf("a JSON reply or invalid input took ownership: size %s, log %q", got, fp.log())
	}
}

// S22: a relative spawn cwd is stored absolute, so every host gets it.
func TestSpawnRelativeCwdIsAbsolute(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "rel", Cwd: "some/dir"})
	want, _ := filepath.Abs("some/dir")
	if got := s.Info().Cwd; got != want {
		t.Fatalf("cwd %q, want %q", got, want)
	}
}

// S23: a size set by HTTP POST /resize stays until the owner resizes or the
// owner changes; a non-owner's resize or detach does not reapply the
// owner's old size.
func TestHTTPResizeKeptOnNonOwnerResizeAndDetach(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	a := attachSized(t, s, false, 100, 30)
	b := attachSized(t, s, false, 80, 24)
	if err := s.Resize(70, 20, false); err != nil {
		t.Fatal(err)
	}
	s.ResizeFrom(a, 120, 40)
	if got := fp.curSize(); got != "70x20" {
		t.Fatalf("non-owner resize reapplied the owner's size: %s", got)
	}
	s.Detach(a)
	if got := fp.curSize(); got != "70x20" {
		t.Fatalf("non-owner detach reapplied the owner's size: %s", got)
	}
	s.ResizeFrom(b, 90, 25)
	if got := fp.curSize(); got != "90x25" {
		t.Fatalf("owner resize not applied: %s", got)
	}
}

// S26: a held synthetic OSC is dropped only by a valid child record.
func TestReporterHeldOSCKeptOnInvalidChildRecord(t *testing.T) {
	for _, bad := range []string{"state=bogus:app=a", "state=idle:app=a:msg=hi"} {
		r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
		r.onHello(&SessionInfo{ID: "s0123456789", Agent: "a"})
		r.write([]byte("x\x1b]7501;" + bad[:4]))
		r.onStatus("a", "blocked", "heuristic", "")
		r.write([]byte(bad[4:] + "\x1b\\"))
		if !strings.HasSuffix(buf.String(), osc("state=blocked:app=a")) {
			t.Fatalf("%q: held status dropped by an invalid record: %q", bad, buf.String())
		}
	}
}

// S27: the held status goes out at the first ground transition, even when
// the same frame then starts another unfinished sequence.
func TestReporterHeldOSCAtFirstGroundTransition(t *testing.T) {
	r, buf := newTestReporter(t, map[string]string{"HC_TERMINAL_ID": "t1"})
	r.onHello(&SessionInfo{ID: "s0123456789", Agent: "a"})
	r.write([]byte("x\x1b[38;5"))
	r.onStatus("a", "idle", "heuristic", "")
	r.write([]byte(";1mA\x1b]52;c;QQ"))
	if want := "x\x1b[38;5;1m" + osc("state=idle:app=a") + "A\x1b]52;c;QQ"; buf.String() != want {
		t.Fatalf("got  %q\nwant %q", buf.String(), want)
	}
}

// S28: CAN or SUB cancels an OSC record in the daemon scanner.
func TestScannerCANSUBAbort(t *testing.T) {
	for _, c := range []string{"\x18", "\x1a"} {
		m := newFakeManager(t)
		s, _ := spawnFake(t, m, SpawnOpts{Name: "can"})
		s.onOutput([]byte("\x1b]7501;state=blocked:app=a" + c + "\x07"))
		if _, src, last := statusOf(s); src != "heuristic" || last != "" {
			t.Fatalf("%q: canceled record taken: %s %q", c, src, last)
		}
	}
}

// G7: base64 with CR or LF is rejected, as hosts do.
func TestIsBase64RejectsNewlines(t *testing.T) {
	for v, ok := range map[string]bool{"aGk=": true, "aGk": true, "aGk=\n": false, "aG\rk=": false, "hi": false} {
		if isBase64(v) != ok {
			t.Errorf("isBase64(%q) = %v", v, !ok)
		}
	}
}

// S29: a block Rex reports as not found is skipped; another probe error is
// returned; "starting" needs a good reply.
func TestOpenRexProbeErrors(t *testing.T) {
	m, s, f := newRexFake(t)
	f.rexWindows = rexWindowsJSON(map[string]string{"block:1": "agentproxy:" + s.ID})
	f.rexProc["block:1"] = "ERR:exit status 3: block not found: block:1 (status=404 code=not_found)"
	if r := openOne(t, m, s, "rex", true); r.Action != "created" || f.findAPI("session.new_window") == nil {
		t.Fatalf("missing block: %v", r)
	}
	f.rexProc["block:1"] = "ERR:exit status 1: connection refused"
	if r := openOne(t, m, s, "rex", true); r.Error == "" {
		t.Fatalf("probe error not returned: %v", r)
	}
	f.rexProc["block:1"] = "not json"
	if r := openOne(t, m, s, "rex", true); r.Error == "" {
		t.Fatalf("bad probe reply not returned: %v", r)
	}
	f.rexProc["block:1"] = "null"
	if r := openOne(t, m, s, "rex", true); r.Error == "" {
		t.Fatalf("null probe reply not returned: %v", r)
	}
}

// S26 (round 3): a payload at the limit is accepted even when its BEL comes
// in the next read, as in the viewer.
func TestScannerRecordAtLimitSplitTerminator(t *testing.T) {
	m := newFakeManager(t)
	s, _ := spawnFake(t, m, SpawnOpts{Name: "scan"})
	head := "7501;state=blocked:app=abcd:msg=" // msg length is a multiple of 4
	p := head + strings.Repeat("A", oscTailMax-len(head)-4) + "QUE="
	if len(p) != oscTailMax {
		t.Fatalf("payload %d", len(p))
	}
	s.onOutput([]byte("\x1b]" + p))
	s.onOutput([]byte("\x07"))
	if st, _, _ := statusOf(s); st != "blocked" {
		t.Fatal("payload at the limit with a split terminator was dropped")
	}
}
