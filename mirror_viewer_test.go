package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// attachViewerSized attaches a background viewer (an hc/Rex/herdr mirror).
func attachViewerSized(t *testing.T, s *Session, c, r uint16) *sub {
	t.Helper()
	_, sb, _, err := s.AttachViewer(0, false, true, c, r)
	if err != nil {
		t.Fatal(err)
	}
	s.attached(sb)
	go func() {
		for range sb.ch {
		}
	}()
	return sb
}

func TestSizeViewerDoesNotStealSize(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	user := attachSized(t, s, false, 100, 30)
	v := attachViewerSized(t, s, 80, 24) // the mirror opens later
	if fp.curSize() != "100x30" {
		t.Fatalf("viewer took the size: %s", fp.curSize())
	}
	s.ResizeFrom(v, 70, 20)
	if fp.curSize() != "100x30" {
		t.Fatalf("viewer resize applied: %s", fp.curSize())
	}
	typeFrom(s, v, "a") // a person typed in the viewer: it owns the size
	if l := fp.log(); l[len(l)-1] != "write:a@70x20" {
		t.Fatalf("log %v", l)
	}
	typeFrom(s, user, "b")
	if l := fp.log(); l[len(l)-1] != "write:b@100x30" {
		t.Fatalf("log %v", l)
	}
}

func TestSizeViewerTerminalReplyNoOwnership(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	attachSized(t, s, false, 100, 30)
	v := attachViewerSized(t, s, 80, 24)
	typeFrom(s, v, "\x1b[5;1R")
	if fp.curSize() != "100x30" {
		t.Fatalf("viewer terminal reply took the size: %s", fp.curSize())
	}
}

func TestSizeViewerOwnsWhenNoOtherCandidate(t *testing.T) {
	m := newFakeManager(t)
	s, fp := spawnFake(t, m, SpawnOpts{Name: "size"})
	attachSized(t, s, true, 50, 10) // passive: never a candidate
	v1 := attachViewerSized(t, s, 90, 25)
	if fp.curSize() != "90x25" {
		t.Fatalf("size %s, want the viewer's 90x25", fp.curSize())
	}
	attachViewerSized(t, s, 80, 24) // between viewers, the last attach wins
	if fp.curSize() != "80x24" {
		t.Fatalf("size %s, want 80x24", fp.curSize())
	}
	user := attachSized(t, s, false, 100, 30) // a real terminal wins over viewers
	if fp.curSize() != "100x30" {
		t.Fatalf("size %s, want 100x30", fp.curSize())
	}
	s.Detach(user)
	if fp.curSize() != "80x24" {
		t.Fatalf("after the user left: size %s, want 80x24", fp.curSize())
	}
	_ = v1
}

func TestSkipTargets(t *testing.T) {
	for _, tc := range []struct {
		list string
		skip []string
		want string
	}{
		{"hc,rex", nil, "hc,rex"},
		{"hc,rex", []string{"hc"}, "rex"},
		{"hc, rex,herdr", []string{"rex"}, "hc,herdr"},
		{"hc,rex", []string{"hc", "rex"}, "none"},
		{"rex", []string{"rex", "herdr"}, "none"},
		{"none", []string{"hc"}, "none"},
		{"herdr", []string{"hc"}, "herdr"},
	} {
		if got := skipTargets(tc.list, tc.skip); got != tc.want {
			t.Errorf("skipTargets(%q, %v) = %q, want %q", tc.list, tc.skip, got, tc.want)
		}
	}
}

func TestCallerHosts(t *testing.T) {
	for _, k := range []string{"HC_TERMINAL_ID", "REX_BLOCK", "HERDR_PANE_ID"} {
		t.Setenv(k, "")
	}
	if got := callerHosts(); len(got) != 0 {
		t.Fatalf("no host: %v", got)
	}
	t.Setenv("HC_TERMINAL_ID", "t1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if got := callerHosts(); !slices.Equal(got, []string{"hc", "herdr"}) {
		t.Fatalf("got %v", got)
	}
	t.Setenv("REX_BLOCK", "b1")
	if got := callerHosts(); !slices.Equal(got, []string{"hc", "rex", "herdr"}) {
		t.Fatalf("got %v", got)
	}
}

// Spawn drops the skipped hosts from the mirror list, also from an explicit
// --mirror and from the daemon default.
func TestSpawnMirrorSkip(t *testing.T) {
	for _, tc := range []struct {
		name, mirror, daemon string
	}{
		{"explicit", "hc,rex", "none"},
		{"daemon-default", "", "hc,rex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHosts(t)
			m := newFakeManager(t)
			m.cfg.Mirror = tc.daemon
			spawnFake(t, m, SpawnOpts{Name: "skip", Mirror: tc.mirror, MirrorSkip: []string{"hc"}})
			// Wait for rex's last call (session.create), so the mirror
			// goroutine is done with the fake before cleanup restores the
			// real runCmd.
			deadline := time.Now().Add(5 * time.Second)
			for f.findAPI("session.create") == nil {
				if time.Now().After(deadline) {
					t.Fatalf("no rex session.create: %v", f.calls)
				}
				time.Sleep(10 * time.Millisecond)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, c := range f.calls {
				if c[0] == "hc" { // hc comes before rex in the list, so it would have run
					t.Fatalf("mirrored into the skipped host hc: %v", f.calls)
				}
			}
		})
	}
}

// A herdr view runs the daemon's own binary, not a bare fleet-central on
// PATH (that one can be older and not know --viewer).
func TestHerdrViewUsesDaemonBinary(t *testing.T) {
	dir := t.TempDir()
	name := "fleet-central"
	if runtime.GOOS == "windows" {
		name += ".exe" // LookPath on Windows finds only files with a PATHEXT extension
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := newFakeHosts(t)
	info := SessionInfo{ID: "s0123456789", Name: "rev", Cwd: "/w"}
	if _, err := herdrOpen("herdr", "/bin/ap", "/tmp/ap.sock", nil, &info, false); err != nil {
		t.Fatal(err)
	}
	run := f.find("herdr", "pane")
	if run == nil || run[len(run)-1] != "/bin/ap attach --viewer --sock /tmp/ap.sock s0123456789" {
		t.Fatalf("calls %v", f.calls)
	}
	if got := attachArgv(attachCmdName("/bin/ap"), "/s", "s0123456789"); got[0] != "fleet-central" || slices.Contains(got, "--viewer") {
		t.Fatalf("resume argv changed: %v", got)
	}
}

func TestWarnMirrorSkipOldDaemon(t *testing.T) {
	for _, tc := range []struct {
		health string
		skip   []string
		warn   bool
	}{
		{`{"ok":true,"version":"v0.5.0","features":["profiles","account","unset"]}`, []string{"hc"}, true},
		{`{"ok":true,"version":"v0.4.0"}`, []string{"rex", "herdr"}, true},
		{`{"ok":true,"version":"v0.6.0","features":["mirror_skip","viewer"]}`, []string{"hc"}, false},
		{`{"ok":true,"version":"v0.4.0"}`, nil, false},
	} {
		oldDaemon(t, tc.health)
		_, errb := capture(t)
		warnMirrorSkip(newClient(), SpawnOpts{MirrorSkip: tc.skip})
		got := errb.String()
		if want := "the running daemon is old; restart it to stop duplicate views in " + strings.Join(tc.skip, ", "); tc.warn != strings.Contains(got, want) || (!tc.warn && got != "") {
			t.Errorf("%s %v: stderr %q", tc.health, tc.skip, got)
		}
	}
}
