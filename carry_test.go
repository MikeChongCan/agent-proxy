package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// orderedProc is a fake process that tells a shared log when it gets input
// or a kill signal, so a test can check which came first.
type orderedProc struct {
	*fakeProc
	name string
	ev   *eventLog
}

type eventLog struct {
	mu sync.Mutex
	l  []string
}

func (e *eventLog) add(s string) {
	e.mu.Lock()
	e.l = append(e.l, s)
	e.mu.Unlock()
}

func (e *eventLog) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.l...)
}

func (o *orderedProc) Write(p []byte) (int, error) {
	o.ev.add(o.name + " write:" + string(p))
	return o.fakeProc.Write(p)
}

func (o *orderedProc) Signal(sig syscall.Signal) error {
	if sig != syscall.SIGINT {
		o.ev.add(o.name + " kill")
	}
	return o.fakeProc.Signal(sig)
}

func TestCarryWritesFileSpawnsSameProfileAndSendsLine(t *testing.T) {
	_, home := setHome(t)
	writeFile(t, profilesPath(), `{"profiles":{"p":{"cmd":["agentx","--flag"],"env":{"P_ENV":"1"}}}}`)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, old, pl, ev := carryRig(t, SpawnOpts{Profile: "p", Account: "main", Unset: []string{"CLAUDE_CONFIG_DIR"}})
	out, _ := capture(t)

	if err := cmdCarry([]string{"old", "--lines", "2", "--name", "next"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(carryDir(), "next.md")
	b := readFileT(t, file)
	if string(b) != "red line\nthe end\n" {
		t.Errorf("file = %q (plain-text tail, 2 lines)", b)
	}
	assertPrivate(t, file)

	calls := pl.all()
	if len(calls) != 2 {
		t.Fatalf("processes started: %d", len(calls))
	}
	// the new session has the same profile: same argv, same env, same account
	if strings.Join(calls[1].argv, " ") != "agentx --flag" {
		t.Errorf("argv = %v", calls[1].argv)
	}
	if v, _ := calls[1].envValue("P_ENV"); v != "1" {
		t.Error("profile env missing in the new session")
	}
	var ni *SessionInfo
	for _, s := range m.List() {
		if s.Name == "next" {
			ni = s
		}
	}
	if ni == nil || ni.Profile != "p" || ni.Account != "main" {
		t.Fatalf("new session: %+v", ni)
	}
	// the line names the file and the old session
	want := `Read ` + file + `. It is the end of my previous session "old". Continue that work from there.` + "\r"
	sent := ""
	for _, e := range ev.all() {
		if strings.HasPrefix(e, "new write:") {
			sent += strings.TrimPrefix(e, "new write:")
		}
	}
	if sent != want {
		t.Errorf("sent %q, want %q", sent, want)
	}
	if !strings.Contains(out.String(), "next") || !strings.Contains(out.String(), ni.ID) {
		t.Errorf("result must name the new session and its ID:\n%s", out.String())
	}
	// no --kill-old: the old session stays
	for _, e := range ev.all() {
		if e == "old kill" {
			t.Error("the old session was killed without --kill-old")
		}
	}
	if info := old.Info(); info.Exited {
		t.Error("old session exited")
	}
}

// carryRig starts a daemon with an old session "old" (output: three lines).
// New sessions are logged as "new" in the event log. The test calls setHome first.
func carryRig(t *testing.T, oldOpts SpawnOpts) (*Manager, *Session, *procLog, *eventLog) {
	t.Helper()
	ev := &eventLog{}
	m := newFakeManager(t)
	m.cfg.IdleAfter = 100 * time.Millisecond
	var mu sync.Mutex
	first := true
	pl := fakeStart(t, func(argv []string) procIO {
		mu.Lock()
		defer mu.Unlock()
		name := "new"
		if first {
			name, first = "old", false
		}
		return &orderedProc{fakeProc: newFakeProc(), name: name, ev: ev}
	})
	oldOpts.Name = "old"
	oldOpts.Cwd = t.TempDir()
	old, err := m.Spawn(oldOpts)
	if err != nil {
		t.Fatal(err)
	}
	pl.last(t).fp.out <- []byte("line one\r\n\x1b[31mred line\x1b[0m\r\nthe end\r\n")
	waitFor(t, "old output", func() bool { return strings.Contains(old.Text(10), "the end") })
	useDaemon(t, m)
	oldTimeout := carryIdleTimeout
	carryIdleTimeout = 5 * time.Second
	t.Cleanup(func() { carryIdleTimeout = oldTimeout })
	return m, old, pl, ev
}

func TestCarryPlainCmdFlagsChangeIt(t *testing.T) {
	setHome(t)
	writeFile(t, profilesPath(), `{"profiles":{"other":{"cmd":["agenty"]}}}`)
	m, _, pl, _ := carryRig(t, SpawnOpts{Cmd: []string{"agentx", "a b"}})
	capture(t)
	// no profile on the old session: the same cmd
	if err := cmdCarry([]string{"old"}); err != nil {
		t.Fatal(err)
	}
	if got := pl.all()[1].argv; strings.Join(got, "|") != "agentx|a b" {
		t.Errorf("argv = %v", got)
	}
	var auto string
	for _, s := range m.List() {
		if s.Name != "old" {
			auto = s.Name
		}
	}
	if auto != "old-c1" {
		t.Errorf("default name = %q", auto)
	}
	if !fileExists(filepath.Join(carryDir(), "old-c1.md")) {
		t.Error("file for the default name missing")
	}
	// --profile changes it
	if err := cmdCarry([]string{"old", "--profile", "other", "--name", "viaprofile"}); err != nil {
		t.Fatal(err)
	}
	if got := pl.all()[2].argv; strings.Join(got, "|") != "agenty" {
		t.Errorf("--profile argv = %v", got)
	}
	// a second default name does not collide with the first
	if err := cmdCarry([]string{"old"}); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(carryDir(), "old-c2.md")) {
		t.Error("second default name should be old-c2")
	}
	if err := cmdCarry([]string{"nosuch"}); err == nil {
		t.Error("carry of an unknown session must fail")
	}
	if err := cmdCarry([]string{"old", "--name", "Bad Name"}); err == nil {
		t.Error("a bad --name must fail")
	}
	if err := cmdCarry(nil); err == nil {
		t.Error("usage error expected")
	}
}

func TestCarryKillOldOnlyAfterSend(t *testing.T) {
	setHome(t)
	_, old, _, ev := carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	if err := cmdCarry([]string{"old", "--kill-old", "--name", "n1"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "old exit", func() bool { return old.Info().Exited })
	var order []string
	for _, e := range ev.all() {
		switch {
		case strings.HasPrefix(e, "new write:Read "):
			order = append(order, "send")
		case e == "old kill":
			if len(order) == 0 || order[len(order)-1] != "kill" { // HUP and TERM both count
				order = append(order, "kill")
			}
		}
	}
	if strings.Join(order, ",") != "send,kill" {
		t.Errorf("order = %v (events %v)", order, ev.all())
	}
}

func TestCarryNoKillWhenNewSessionNeverIdle(t *testing.T) {
	setHome(t)
	m, old, _, ev := carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	// the new process keeps printing: it never becomes idle
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				for _, s := range m.List() {
					if s.Name == "n2" {
						if ss, err := m.Get("n2"); err == nil {
							ss.onOutput([]byte("."))
						}
					}
				}
			}
		}
	}()
	carryIdleTimeout = 600 * time.Millisecond
	err := cmdCarry([]string{"old", "--kill-old", "--name", "n2"})
	if err == nil || !strings.Contains(err.Error(), "not idle") || !strings.Contains(err.Error(), "n2.md") {
		t.Fatalf("err = %v", err)
	}
	for _, e := range ev.all() {
		if e == "old kill" || strings.HasPrefix(e, "new write:Read") {
			t.Errorf("nothing may be sent or killed: %s", e)
		}
	}
	if old.Info().Exited {
		t.Error("old session was killed")
	}
}

// An existing file is never opened for writing: the transcript goes to a new
// file with mode 0600 (see also TestCarryCreatesExclusiveAbsolutePrivateFile).
func TestCarryFileModeWhenFileExists(t *testing.T) {
	setHome(t)
	carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	f := filepath.Join(carryDir(), "again.md")
	if err := os.MkdirAll(carryDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdCarry([]string{"old", "--name", "again"}); err != nil {
		t.Fatal(err)
	}
	if b := readFileT(t, f); string(b) != "old" {
		t.Errorf("the existing file was changed: %q", b)
	}
	assertPrivate(t, filepath.Join(carryDir(), "again-2.md"))
}

func TestCarryNameAndLine(t *testing.T) {
	if n := carryName("old", map[string]bool{"old-c1": true}); n != "old-c2" {
		t.Errorf("name = %s", n)
	}
	long := strings.Repeat("a", 32)
	if n := carryName(long, nil); len(n) > 32 || checkName(n) != nil {
		t.Errorf("long name = %s", n)
	}
	if l := carryLine("/h/carry/x.md", "rev"); l != `Read /h/carry/x.md. It is the end of my previous session "rev". Continue that work from there.` {
		t.Errorf("line = %q", l)
	}
}
