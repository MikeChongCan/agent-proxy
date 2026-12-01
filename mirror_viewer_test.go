package main

import (
	"slices"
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
			deadline := time.Now().Add(5 * time.Second)
			for {
				f.mu.Lock()
				var hc, rex bool
				for _, c := range f.calls {
					hc = hc || c[0] == "hc"
					rex = rex || c[0] == "rex"
				}
				f.mu.Unlock()
				if hc {
					t.Fatalf("mirrored into the skipped host hc: %v", f.calls)
				}
				if rex { // hc comes before rex in the list, so it would have run
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("no rex mirror")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
