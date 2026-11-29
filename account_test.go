package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func TestRemainingQuotaFiveHour(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	rem, ok, _ := remainingQuota(usageResp{
		FiveHour: &usageWindow{Utilization: f64(30)},
		SevenDay: &usageWindow{Utilization: f64(90)},
	}, now)
	if !ok || rem != 70 {
		t.Errorf("five hour: rem=%v ok=%v", rem, ok)
	}
	if rem, ok, note := remainingQuota(usageResp{FiveHour: &usageWindow{Utilization: f64(100)}}, now); ok || rem != 0 || note != "5h used up" {
		t.Errorf("5h full: %v %v %q", rem, ok, note)
	}
}

func TestRemainingQuotaLockedAndWeekUsedUp(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	rem, ok, note := remainingQuota(usageResp{
		FiveHour: &usageWindow{Utilization: f64(10), LockedReason: "rate_limited"},
	}, now)
	if ok || rem != 0 || !strings.HasPrefix(note, "locked") {
		t.Errorf("locked: %v %v %q", rem, ok, note)
	}
	// an empty locked_reason is not locked
	if _, ok, _ := remainingQuota(usageResp{FiveHour: &usageWindow{Utilization: f64(10), LockedReason: ""}}, now); !ok {
		t.Error("empty locked_reason must not lock")
	}
	// week used up beats a free five-hour window
	_, ok, note = remainingQuota(usageResp{
		FiveHour: &usageWindow{Utilization: f64(1)},
		SevenDay: &usageWindow{Utilization: f64(100)},
	}, now)
	if ok || note != "week used up" {
		t.Errorf("week used up: %v %q", ok, note)
	}
}

// Day N of the 7-day window has a budget of min(100, N*20).
func TestRemainingQuotaPacedDays(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		day    int
		used   float64
		want   float64
		usable bool
	}{
		{1, 5, 15, true},  // budget 20
		{3, 5, 55, true},  // budget 60
		{7, 5, 95, true},  // budget 100 (min(100, 140))
		{1, 25, 0, false}, // already past the day-1 budget
		{3, 60, 0, false}, // exactly at budget: nothing left
	} {
		// resets_at - 7d is the start; now is (day-1) days and 1 hour after it
		start := now.Add(-time.Duration(tc.day-1)*24*time.Hour - time.Hour)
		reset := start.Add(7 * 24 * time.Hour)
		rem, ok, _ := remainingQuota(usageResp{SevenDay: &usageWindow{Utilization: f64(tc.used), ResetsAt: reset.Format(time.RFC3339)}}, now)
		if ok != tc.usable || rem != tc.want {
			t.Errorf("day %d used %v: rem=%v ok=%v, want %v %v", tc.day, tc.used, rem, ok, tc.want, tc.usable)
		}
	}
}

func TestKeychainServiceHash(t *testing.T) {
	dir := filepath.Join(string(filepath.Separator), "Users", "test", ".claude-account2")
	abs, _ := filepath.Abs(dir) // on Windows this adds the drive letter
	sum := sha256.Sum256([]byte(abs))
	want := hex.EncodeToString(sum[:])[:8]
	if got := keychainHash(dir); got != want {
		t.Errorf("hash = %s, want %s", got, want)
	}
	if got := keychainService(Account{Name: "2", Dir: dir}); got != "Claude Code-credentials-"+want {
		t.Errorf("service = %s", got)
	}
	if got := keychainService(Account{Name: "main", Dir: "/Users/test/.claude"}); got != "Claude Code-credentials" {
		t.Errorf("main service = %s", got)
	}
	// a known vector, computed once: sha256("/Users/test/.claude-account2")[:8]
	if filepath.Separator == '/' {
		if got := keychainHash("/Users/test/.claude-account2"); got != "837d7ab1" {
			t.Errorf("known vector: %s", got)
		}
	}
}

func fakeSecurity(t *testing.T, fn func(args []string) ([]byte, int)) *[][]string {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	old, oldOS, oldUser := runSecurity, goos, currentUser
	runSecurity = func(args ...string) ([]byte, int, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		out, code := fn(args)
		return out, code, nil
	}
	goos, currentUser = "darwin", func() string { return "tester" }
	t.Cleanup(func() { runSecurity, goos, currentUser = old, oldOS, oldUser })
	return &calls
}

func TestReadTokenKeychain(t *testing.T) {
	setHome(t)
	creds := `{"claudeAiOauth":{"accessToken":"tok-123","expiresAt":` + fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()) + `}}`
	calls := fakeSecurity(t, func(args []string) ([]byte, int) {
		for _, a := range args {
			if a == "-a" {
				return nil, 44 // not found for the user: the second call has no -a
			}
		}
		return []byte(creds + "\n"), 0
	})
	a := Account{Name: "2", Dir: "/Users/test/.claude-account2"}
	tok, err := readToken(a)
	if err != nil || tok != "tok-123" {
		t.Fatalf("token = %q, %v", tok, err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls: %v", *calls)
	}
	want1 := []string{"find-generic-password", "-s", keychainService(a), "-a", "tester", "-w"}
	want2 := []string{"find-generic-password", "-s", keychainService(a), "-w"}
	if strings.Join((*calls)[0], " ") != strings.Join(want1, " ") || strings.Join((*calls)[1], " ") != strings.Join(want2, " ") {
		t.Errorf("security args: %v", *calls)
	}
}

func TestReadTokenLockedExpiredNotLoggedIn(t *testing.T) {
	_, home := setHome(t)
	// locked: exit code 36
	fakeSecurity(t, func([]string) ([]byte, int) { return nil, 36 })
	if _, err := readToken(Account{Name: "main", Dir: filepath.Join(home, ".claude")}); !errors.Is(err, errLocked) {
		t.Errorf("locked: %v", err)
	}
	// not found anywhere
	fakeSecurity(t, func([]string) ([]byte, int) { return nil, 44 })
	if _, err := readToken(Account{Name: "main", Dir: filepath.Join(home, ".claude")}); !errors.Is(err, errNotLoggedIn) {
		t.Errorf("not logged in: %v", err)
	}
	// expired, from the Keychain
	fakeSecurity(t, func([]string) ([]byte, int) {
		return []byte(`{"claudeAiOauth":{"accessToken":"x","expiresAt":1000}}`), 0
	})
	if _, err := readToken(Account{Name: "main", Dir: filepath.Join(home, ".claude")}); !errors.Is(err, errExpired) {
		t.Errorf("expired: %v", err)
	}
	// other OSes: the credentials file
	oldOS := goos
	goos = "linux"
	defer func() { goos = oldOS }()
	dir := filepath.Join(home, ".claude-account2")
	writeFile(t, filepath.Join(dir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"x","expiresAt":1000}}`)
	if _, err := readToken(Account{Name: "2", Dir: dir}); !errors.Is(err, errExpired) {
		t.Errorf("expired file: %v", err)
	}
	writeFile(t, filepath.Join(dir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"ok","expiresAt":`+fmt.Sprint(time.Now().Add(time.Hour).UnixMilli())+`}}`)
	if tok, err := readToken(Account{Name: "2", Dir: dir}); err != nil || tok != "ok" {
		t.Errorf("file token: %q %v", tok, err)
	}
	if _, err := readToken(Account{Name: "9", Dir: filepath.Join(home, "none")}); !errors.Is(err, errNotLoggedIn) {
		t.Errorf("no file: %v", err)
	}
}

// accountFixture makes ~/.claude and three more accounts with file
// credentials, and a usage server that answers by token.
func accountFixture(t *testing.T, usage map[string]string) (home string, reqs *[]*http.Request) {
	t.Helper()
	_, home = setHome(t)
	oldOS := goos
	goos = "linux"
	t.Cleanup(func() { goos = oldOS })
	exp := fmt.Sprint(time.Now().Add(time.Hour).UnixMilli())
	for _, d := range []struct{ dir, tok string }{
		{".claude", "tokMAIN"}, {".claude-account2", "tokTWO"}, {".claude-account3", "tokTHREE"}, {".claude-account4", ""},
	} {
		if d.tok == "" { // a directory with no credentials: not logged in
			writeFile(t, filepath.Join(home, d.dir, "settings.json"), "{}")
			continue
		}
		writeFile(t, filepath.Join(home, d.dir, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"`+d.tok+`","expiresAt":`+exp+`}}`)
	}
	var mu sync.Mutex
	got := &[]*http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*got = append(*got, r)
		mu.Unlock()
		body, ok := usage[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok || body == "500" {
			http.Error(w, "boom", 500)
			return
		}
		w.Write([]byte(body))
	}))
	old := usageURL
	usageURL = srv.URL + "/api/oauth/usage"
	t.Cleanup(func() { usageURL = old; srv.Close() })
	return home, got
}

func TestAccountPickChoosesMaxAndLsHidesTokens(t *testing.T) {
	_, reqs := accountFixture(t, map[string]string{
		"tokMAIN":  `{"five_hour":{"utilization":80},"seven_day":{"utilization":20}}`,
		"tokTWO":   `{"five_hour":{"utilization":10},"seven_day":{"utilization":20}}`,
		"tokTHREE": "500",
	})
	out, _ := capture(t)
	if err := cmdAccount([]string{"pick"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "2" {
		t.Errorf("pick = %q, want 2", out.String())
	}
	if len(*reqs) != 3 {
		t.Errorf("each logged-in account is probed once: %d requests", len(*reqs))
	}
	if r := (*reqs)[0]; r.Header.Get("anthropic-beta") != "oauth-2025-04-20" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok") {
		t.Errorf("headers: %v", r.Header)
	}

	out.b.Reset()
	if err := cmdAccount([]string{"ls"}); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"main", "90%", "20%", "skipped: not logged in", "skipped: request failed: HTTP 500"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("account ls lacks %q:\n%s", w, out.String())
		}
	}
	out.b.Reset()
	if err := cmdAccount([]string{"ls", "--json"}); err != nil {
		t.Fatal(err)
	}
	var sts []AccountStatus
	if err := json.Unmarshal([]byte(out.String()), &sts); err != nil || len(sts) != 4 {
		t.Fatalf("json: %v %s", err, out.String())
	}
	for _, tok := range []string{"tokMAIN", "tokTWO", "tokTHREE"} {
		if strings.Contains(out.String(), tok) {
			t.Errorf("token text %s in output", tok)
		}
	}
}

func TestAccountPickNoneUsable(t *testing.T) {
	accountFixture(t, map[string]string{
		"tokMAIN":  `{"five_hour":{"utilization":10,"locked_reason":"x"}}`,
		"tokTWO":   `{"five_hour":{"utilization":10},"seven_day":{"utilization":100}}`,
		"tokTHREE": "500",
	})
	capture(t)
	err := cmdAccount([]string{"pick"})
	if err == nil {
		t.Fatal("pick must fail (exit 1) when no account is usable")
	}
	var ee errExit
	if errors.As(err, &ee) && ee.Code != 1 {
		t.Errorf("exit code %d", ee.Code)
	}
	if err := cmdAccount([]string{"frob"}); err == nil {
		t.Error("unknown subcommand must fail")
	}
}

func TestAccountMainRemovesConfigDir(t *testing.T) {
	_, home := setHome(t)
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), "{}")
	writeFile(t, filepath.Join(home, ".claude-account2", "settings.json"), "{}")
	o := SpawnOpts{Env: map[string]string{"CLAUDE_CONFIG_DIR": "/x", "KEEP": "1"}}
	if err := applyAccount(&o, "main"); err != nil {
		t.Fatal(err)
	}
	if _, ok := o.Env["CLAUDE_CONFIG_DIR"]; ok || o.Env["KEEP"] != "1" {
		t.Errorf("env = %v", o.Env)
	}
	if len(o.Unset) != 1 || o.Unset[0] != "CLAUDE_CONFIG_DIR" || o.Account != "main" {
		t.Errorf("unset/account = %v %q", o.Unset, o.Account)
	}
	// the daemon strips it from its own environment too
	t.Setenv("CLAUDE_CONFIG_DIR", "/from-daemon")
	env := childEnv(o, "s0")
	for _, kv := range env {
		if strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			t.Errorf("child env has %s", kv)
		}
	}
	// a numbered account sets it
	o = SpawnOpts{}
	if err := applyAccount(&o, "2"); err != nil {
		t.Fatal(err)
	}
	if o.Env["CLAUDE_CONFIG_DIR"] != filepath.Join(home, ".claude-account2") || o.Account != "2" {
		t.Errorf("account 2: %v %q", o.Env, o.Account)
	}
	if err := applyAccount(&SpawnOpts{}, "7"); err == nil {
		t.Error("an unknown account must fail")
	}
}

func TestSpawnAccountAutoThroughCLI(t *testing.T) {
	accountFixture(t, map[string]string{
		"tokMAIN":  `{"five_hour":{"utilization":80}}`,
		"tokTWO":   `{"five_hour":{"utilization":10}}`,
		"tokTHREE": `{"five_hour":{"utilization":50}}`,
	})
	m := newFakeManager(t)
	pl := fakeStart(t, nil)
	useDaemon(t, m)
	out, _ := capture(t)
	if err := cmdRun([]string{"--profile", "shell", "--account", "auto", "--name", "acc"}, false); err != nil {
		t.Fatal(err)
	}
	var info SessionInfo
	if err := json.Unmarshal([]byte(out.String()), &info); err != nil {
		t.Fatal(err)
	}
	if info.Account != "2" || info.Profile != "shell" {
		t.Errorf("info = %+v", info)
	}
	if v, _ := pl.last(t).envValue("CLAUDE_CONFIG_DIR"); !strings.HasSuffix(v, ".claude-account2") {
		t.Errorf("CLAUDE_CONFIG_DIR = %q", v)
	}
	out.b.Reset()
	if err := cmdLs(nil); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if !strings.Contains(lines[0], "ACCOUNT") || !strings.Contains(lines[1], "acc") || len(strings.Fields(lines[1])) < 7 || strings.Fields(lines[1])[5] != "2" {
		t.Errorf("ls must show the ACCOUNT column:\n%s", out.String())
	}
}
