//go:build windows

package main

import (
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWindowsConPTY(t *testing.T) {
	m, srv := newTestServer(t)

	// one-shot command: output and exit code come through the ConPTY
	s, err := m.Spawn(SpawnOpts{Name: "once", Cmd: []string{"cmd", "/c", "echo hi-from-conpty& exit 7"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		t.Fatalf("cmd /c did not exit; text=%q", s.Text(20))
	}
	if txt := s.Text(20); !strings.Contains(txt, "hi-from-conpty") {
		t.Fatalf("output missing: %q", txt)
	}
	if info := s.Info(); !info.Exited || info.ExitCode != 7 {
		t.Fatalf("want exited code 7, got exited=%v code=%d", info.Exited, info.ExitCode)
	}

	// resize after exit must fail cleanly, not use the closed pseudo console
	if err := s.Resize(100, 30, false); err == nil {
		t.Fatal("resize of an exited session did not fail")
	}

	// interactive cmd: input, attach, resize, kill
	i, err := m.Spawn(SpawnOpts{Name: "cmd", Cmd: []string{"cmd"}})
	if err != nil {
		t.Fatal(err)
	}
	a := dialAttach(t, srv, "cmd", "&cols=90&rows=25")
	if err := i.SendInput(nil, "echo hello-win", nil, true); err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello-win", 15*time.Second)
	if info := i.Info(); info.Cols != 90 || info.Rows != 25 {
		t.Fatalf("resize not applied: %dx%d", info.Cols, info.Rows)
	}
	// Ctrl-C stops a running program; cmd keeps running
	_ = i.SendInput(nil, "ping -t 127.0.0.1", nil, true)
	readUntil(t, a, "TTL=", 15*time.Second)
	if err := i.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = i.SendInput(nil, "echo after-ctrl-c", nil, true)
	readUntil(t, a, "after-ctrl-c", 15*time.Second)
	if err := i.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-i.done:
	case <-time.After(15 * time.Second):
		t.Fatal("cmd not killed")
	}
}
