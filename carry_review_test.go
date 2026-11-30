package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func carryFiles(t *testing.T) []string {
	t.Helper()
	ents, err := os.ReadDir(carryDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// S14: validate the name and the account before anything is written.
func TestCarryValidatesBeforeWritingTheTranscript(t *testing.T) {
	setHome(t)
	m, _, _, _ := carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	if _, err := m.Spawn(SpawnOpts{Name: "taken", Cmd: []string{"agentx"}, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"duplicate name": {"old", "--name", "taken"},
		"bad name":       {"old", "--name", "Bad Name"},
		"unknown acct":   {"old", "--name", "fresh", "--account", "99"},
		"unknown profil": {"old", "--name", "fresh", "--profile", "nosuchprofile"},
	} {
		if err := cmdCarry(args); err == nil {
			t.Errorf("%s: no error", name)
		}
		if f := carryFiles(t); len(f) != 0 {
			t.Errorf("%s: the transcript was written before the check: %v", name, f)
		}
	}
	// a failed spawn leaves no transcript behind either
	if err := cmdCarry([]string{"old", "--name", "fresh", "--profile", "nosuchprofile"}); err == nil || len(carryFiles(t)) != 0 {
		t.Errorf("failed spawn: %v %v", err, carryFiles(t))
	}
}

// S14, G6: the file is created exclusively with mode 0600, never replaced; the
// line names the path that was really created, and the path is absolute.
func TestCarryCreatesExclusiveAbsolutePrivateFile(t *testing.T) {
	_, home := setHome(t)
	_, _, _, ev := carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	if err := os.MkdirAll(carryDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(carryDir(), "again.md")
	if err := os.WriteFile(existing, []byte("somebody else's file"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "victim")
	os.WriteFile(link, []byte("victim"), 0o600)
	if err := os.Symlink(link, filepath.Join(carryDir(), "linked.md")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	for _, name := range []string{"again", "linked"} {
		out, _ := capture(t)
		if err := cmdCarry([]string{"old", "--name", name}); err != nil {
			t.Fatal(err)
		}
		// the original is untouched
		if b := readFileT(t, filepath.Join(carryDir(), name+".md")); string(b) != map[string]string{"again": "somebody else's file", "linked": "victim"}[name] {
			t.Errorf("%s: the existing file was overwritten: %q", name, b)
		}
		// a new file with a suffix holds the transcript, mode 0600
		var created string
		for _, f := range carryFiles(t) {
			if strings.HasPrefix(f, name+"-") && strings.HasSuffix(f, ".md") {
				created = filepath.Join(carryDir(), f)
			}
		}
		if created == "" {
			t.Fatalf("%s: no suffixed file in %v", name, carryFiles(t))
		}
		if b := readFileT(t, created); string(b) != "line one\nred line\nthe end\n" {
			t.Errorf("%s: transcript = %q", name, b)
		}
		assertPrivate(t, created)
		if !strings.Contains(out.String(), created) {
			t.Errorf("%s: the result does not name %s:\n%s", name, created, out.String())
		}
		sent := ""
		for _, e := range ev.all() {
			if strings.HasPrefix(e, "new write:Read ") && strings.Contains(e, created) {
				sent = e
			}
		}
		if sent == "" {
			t.Errorf("%s: the sent line does not name the created file %s: %v", name, created, ev.all())
		}
	}
}

func TestCarryFileIsAbsoluteWhenHomeIsRelative(t *testing.T) {
	setHome(t)
	_, _, _, ev := carryRig(t, SpawnOpts{Cmd: []string{"agentx"}})
	capture(t)
	wd, _ := os.Getwd()
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	t.Setenv("AGENTPROXY_HOME", "relhome")
	if err := cmdCarry([]string{"old", "--name", "rel"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range ev.all() {
		if rest, ok := strings.CutPrefix(e, "new write:Read "); ok {
			path, _, _ := strings.Cut(rest, ". It is the end")
			if !filepath.IsAbs(path) {
				t.Errorf("the sent path is relative: %q", path)
			}
			return
		}
	}
	t.Error("nothing was sent")
}

// G3: a new --profile must not inherit the old session's account.
func TestCarryInheritsAccountOnlyForTheSameProfile(t *testing.T) {
	_, home := setHome(t)
	os.MkdirAll(filepath.Join(home, ".claude-account2"), 0o700)
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	writeFile(t, profilesPath(), `{"profiles":{"p":{"cmd":["agentp"]},"other":{"cmd":["agento"]}}}`)
	m, _, _, _ := carryRig(t, SpawnOpts{Profile: "p", Account: "2", Env: map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude-account2")}})
	capture(t)
	acct := func(name string) string {
		for _, s := range m.List() {
			if s.Name == name {
				return s.Account
			}
		}
		t.Fatalf("no session %s", name)
		return ""
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"old", "--name", "same1"}, "2"},
		{[]string{"old", "--name", "same2", "--profile", "p"}, "2"},
		{[]string{"old", "--name", "diff", "--profile", "other"}, ""},
		{[]string{"old", "--name", "explicit", "--profile", "other", "--account", "main"}, "main"},
	} {
		if err := cmdCarry(tc.args); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := acct(tc.args[2]); got != tc.want {
			t.Errorf("%v: account = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// G12: the default name stays within 32 characters for any counter.
func TestCarryNameStaysWithin32Chars(t *testing.T) {
	long := strings.Repeat("a", 32)
	taken := map[string]bool{}
	for i := 1; i <= 120; i++ {
		done := make(chan string, 1)
		go func() { done <- carryName(long, taken) }()
		var n string
		select {
		case n = <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("carryName never finished at counter %d", i)
		}
		if len(n) > 32 || checkName(n) != nil {
			t.Fatalf("name %q (counter %d) is not a valid name", n, i)
		}
		if taken[n] {
			t.Fatalf("name %q handed out twice", n)
		}
		taken[n] = true
	}
}

// Round 2: the daemon resolves profiles, not the CLI. AGENTPROXY_SOCK may
// point to a daemon with another AGENTPROXY_HOME, so the CLI's own profiles
// file says nothing about it.
func TestCarryLeavesProfileToTheDaemon(t *testing.T) {
	setHome(t) // the CLI's home has no profiles file
	var mu sync.Mutex
	var posted []SpawnOpts
	var old atomic.Bool // an old daemon has no features
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/v1/health":
			if old.Load() {
				w.Write([]byte(`{"ok":true,"version":"v9"}`))
			} else {
				w.Write([]byte(`{"ok":true,"version":"v9","features":["profiles","account","unset"]}`))
			}
		case p == "/v1/sessions/old":
			w.Write([]byte(`{"id":"s1","name":"old","profile":"daemonprof","cwd":"/work","cmd":["x"]}`))
		case p == "/v1/sessions/old/text":
			w.Write([]byte("tail\n"))
		case p == "/v1/sessions" && r.Method == "GET":
			w.Write([]byte(`[{"id":"s1","name":"old"}]`))
		case p == "/v1/sessions" && r.Method == "POST":
			b, _ := io.ReadAll(r.Body)
			var o SpawnOpts
			json.Unmarshal(b, &o)
			if o.Profile == "rejected" { // the daemon's own answer
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"no profile \"rejected\" (see: fleet-central profile ls)"}`))
				return
			}
			mu.Lock()
			posted = append(posted, o)
			mu.Unlock()
			w.Write([]byte(`{"id":"s2","name":"` + o.Name + `"}`))
		case strings.HasSuffix(p, "/wait"):
			w.Write([]byte(`{"id":"s2"}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	capture(t)
	if err := cmdCarry([]string{"old", "--name", "n1"}); err != nil {
		t.Fatalf("profile only the daemon knows: %v", err)
	}
	if len(posted) != 1 || posted[0].Profile != "daemonprof" {
		t.Errorf("spawn: %+v", posted)
	}
	if err := cmdCarry([]string{"old", "--name", "n2", "--profile", "other-on-daemon"}); err != nil {
		t.Fatalf("--profile only the daemon knows: %v", err)
	}
	if len(posted) != 2 || posted[1].Profile != "other-on-daemon" {
		t.Errorf("spawn: %+v", posted)
	}
	// the daemon's rejection comes through, and leaves no transcript
	before := len(carryFiles(t))
	if err := cmdCarry([]string{"old", "--name", "n3", "--profile", "rejected"}); err == nil || !strings.Contains(err.Error(), "no profile") {
		t.Errorf("daemon rejection: %v", err)
	}
	if len(carryFiles(t)) != before {
		t.Errorf("a transcript is left after a rejected spawn: %v", carryFiles(t))
	}
	// the old-daemon feature check stays
	old.Store(true)
	if err := cmdCarry([]string{"old", "--name", "n4"}); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("old daemon: %v", err)
	}
}
