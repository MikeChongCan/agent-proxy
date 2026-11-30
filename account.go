package main

// Claude account quota (docs/design/fleet-subcommands.md, section 2): a port
// of `cc-lb`. The OAuth token is read here (the CLI runs as the user, who has
// Keychain access) and used only in the usage request. It is never printed,
// logged, put in argv or sent to the daemon.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// Seams for tests.
var (
	goos     = runtime.GOOS
	nowFn    = time.Now
	usageURL = "https://api.anthropic.com/api/oauth/usage"
	// no redirects: the Bearer token must never go to another URL; a 3xx is a failed probe
	usageHTTP = &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// userHome is the home folder that holds ~/.claude and ~/.claude-account<N>.
	userHome = func() string { h, _ := os.UserHomeDir(); return h }
	// runSecurity runs the macOS `security` tool: stdout and exit code.
	runSecurity = func(args ...string) ([]byte, int, error) {
		cmd := exec.Command("security", args...)
		out, err := cmd.Output() // stderr is dropped: it must not carry anything into our output
		if err == nil {
			return out, 0, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, ee.ExitCode(), nil
		}
		return nil, -1, err
	}
	currentUser = func() string {
		if u, err := user.Current(); err == nil && u.Username != "" {
			return u.Username
		}
		return os.Getenv("USER")
	}
)

const keychainExitLocked = 36

// Account is one Claude config directory.
type Account struct {
	Name string // "main" or the number: "2"
	Dir  string
}

// AccountStatus is one line of `account ls`.
type AccountStatus struct {
	Name      string   `json:"name"`
	Dir       string   `json:"dir"`
	Remaining *float64 `json:"remaining,omitempty"` // percent; nil when unknown
	Usable    bool     `json:"usable"`
	Note      string   `json:"note,omitempty"`
}

var accountDirRe = regexp.MustCompile(`^\.claude-account([0-9]+)$`)

// discoverAccounts lists main (~/.claude, even if missing it is skipped later
// as "not logged in") and every existing ~/.claude-account<N> directory.
func discoverAccounts() []Account {
	home := userHome()
	accts := []Account{{Name: "main", Dir: filepath.Join(home, ".claude")}}
	ents, _ := os.ReadDir(home)
	type numbered struct {
		n int
		a Account
	}
	var ns []numbered
	for _, e := range ents {
		m := accountDirRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		p := filepath.Join(home, e.Name())
		if st, err := os.Stat(p); err != nil || !st.IsDir() {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		ns = append(ns, numbered{n, Account{Name: m[1], Dir: p}})
	}
	sort.Slice(ns, func(i, j int) bool { return ns[i].n < ns[j].n })
	for _, x := range ns {
		accts = append(accts, x.a)
	}
	return accts
}

// keychainHash is the first 8 hex digits of sha256 of the absolute config dir path.
func keychainHash(dir string) string {
	if a, err := filepath.Abs(dir); err == nil {
		dir = a
	}
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:8]
}

// keychainService is the Keychain service name Claude Code uses for a config dir.
func keychainService(a Account) string {
	if a.Name == "main" {
		return "Claude Code-credentials"
	}
	return "Claude Code-credentials-" + keychainHash(a.Dir)
}

var (
	errNotLoggedIn = errors.New("not logged in")
	errLocked      = errors.New("locked")
	errExpired     = errors.New("expired")
)

type credentials struct {
	ClaudeAiOauth *struct {
		AccessToken string `json:"accessToken"`
		ExpiresAt   int64  `json:"expiresAt"` // ms
	} `json:"claudeAiOauth"`
}

// readToken returns the access token of an account. The error is one of
// errNotLoggedIn, errLocked, errExpired.
func readToken(a Account) (string, error) {
	var raw []byte
	if goos == "darwin" {
		svc := keychainService(a)
		var out []byte
		var code int
		var err error
		for _, withUser := range []bool{true, false} {
			args := []string{"find-generic-password", "-s", svc}
			if withUser {
				args = append(args, "-a", currentUser())
			}
			args = append(args, "-w")
			out, code, err = runSecurity(args...)
			if code == keychainExitLocked {
				return "", errLocked
			}
			if err == nil && code == 0 {
				break
			}
		}
		if err != nil || code != 0 {
			return "", errNotLoggedIn
		}
		raw = []byte(strings.TrimSpace(string(out)))
		if len(raw) > 0 && raw[0] != '{' { // `security -w` prints hex for some items
			if b, err := hex.DecodeString(string(raw)); err == nil {
				raw = b
			}
		}
	} else {
		b, err := os.ReadFile(filepath.Join(a.Dir, ".credentials.json"))
		if err != nil {
			return "", errNotLoggedIn
		}
		raw = b
	}
	var c credentials
	if json.Unmarshal(raw, &c) != nil || c.ClaudeAiOauth == nil || c.ClaudeAiOauth.AccessToken == "" {
		return "", errNotLoggedIn
	}
	if exp := c.ClaudeAiOauth.ExpiresAt; exp > 0 && time.UnixMilli(exp).Before(nowFn()) {
		return "", errExpired
	}
	return c.ClaudeAiOauth.AccessToken, nil
}

type usageWindow struct {
	Utilization  *float64 `json:"utilization"`
	ResetsAt     string   `json:"resets_at"`
	LockedReason any      `json:"locked_reason"`
}

type usageResp struct {
	FiveHour *usageWindow `json:"five_hour"`
	SevenDay *usageWindow `json:"seven_day"`
}

func (w *usageWindow) used() float64 {
	if w == nil || w.Utilization == nil {
		return 0
	}
	return *w.Utilization
}

func (w *usageWindow) locked() (string, bool) {
	if w == nil {
		return "", false
	}
	switch v := w.LockedReason.(type) {
	case nil:
		return "", false
	case string:
		return v, v != ""
	case bool:
		return "", v
	}
	return fmt.Sprint(w.LockedReason), true
}

// remainingQuota applies the cc-lb rules to a usage response.
func remainingQuota(u usageResp, now time.Time) (remaining float64, usable bool, note string) {
	if r, ok := u.FiveHour.locked(); ok {
		if r == "" {
			return 0, false, "locked"
		}
		return 0, false, "locked: " + r
	}
	// A window without a number is unknown: never 0% used.
	if u.FiveHour != nil && u.FiveHour.Utilization == nil {
		return 0, false, "unknown: five_hour utilization missing"
	}
	if u.SevenDay != nil && u.SevenDay.Utilization == nil {
		return 0, false, "unknown: seven_day utilization missing"
	}
	if u.SevenDay != nil && u.SevenDay.used() >= 100 {
		return 0, false, "week used up"
	}
	if u.FiveHour == nil {
		if u.SevenDay == nil {
			return 0, false, "no usage data"
		}
		return pacedQuota(u.SevenDay, now)
	}
	remaining = 100 - u.FiveHour.used()
	if remaining <= 0 {
		return 0, false, "5h used up"
	}
	return remaining, true, ""
}

// pacedQuota: day N of the 7-day window (N from resets_at - 7d) has a budget
// of min(100, N*20) percent; the remaining quota is the budget minus the use.
func pacedQuota(w *usageWindow, now time.Time) (float64, bool, string) {
	reset, err := time.Parse(time.RFC3339, w.ResetsAt)
	if err != nil {
		// without the reset time the day is unknown: do not guess a budget
		return 0, false, "unknown: seven_day resets_at missing or invalid"
	}
	day := int(now.Sub(reset.Add(-7*24*time.Hour))/(24*time.Hour)) + 1
	if day < 1 {
		day = 1
	}
	if day > 7 {
		day = 7
	}
	budget := float64(day * 20)
	if budget > 100 {
		budget = 100
	}
	rem := budget - w.used()
	note := fmt.Sprintf("paced: day %d, budget %.0f%%", day, budget)
	if rem <= 0 {
		return 0, false, "paced out: day " + strconv.Itoa(day) + ", budget " + strconv.FormatFloat(budget, 'f', 0, 64) + "%"
	}
	return rem, true, note
}

// fetchUsage is the only place that uses the token.
func fetchUsage(ctx context.Context, token string) (usageResp, error) {
	var u usageResp
	req, err := http.NewRequestWithContext(ctx, "GET", usageURL, nil)
	if err != nil {
		return u, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	resp, err := usageHTTP.Do(req)
	if err != nil {
		return u, errors.New("request failed")
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return u, fmt.Errorf("request failed: HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(b, &u); err != nil {
		return u, errors.New("request failed: bad response")
	}
	return u, nil
}

func probeAccount(ctx context.Context, a Account) AccountStatus {
	st := AccountStatus{Name: a.Name, Dir: a.Dir}
	tok, err := readToken(a)
	if err != nil {
		st.Note = err.Error()
		return st
	}
	u, err := fetchUsage(ctx, tok)
	if err != nil {
		st.Note = err.Error()
		return st
	}
	rem, ok, note := remainingQuota(u, nowFn())
	st.Usable, st.Note = ok, note
	if ok || note == "5h used up" || strings.HasPrefix(note, "paced out") {
		st.Remaining = &rem
	}
	return st
}

// probeAccounts probes all accounts in parallel; the order is kept.
func probeAccounts(ctx context.Context, accts []Account) []AccountStatus {
	out := make([]AccountStatus, len(accts))
	var wg sync.WaitGroup
	for i, a := range accts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = probeAccount(ctx, a)
		}()
	}
	wg.Wait()
	return out
}

// pickAccount chooses the usable account with the highest remaining quota.
func pickAccount(sts []AccountStatus) (AccountStatus, bool) {
	var best AccountStatus
	found := false
	for _, s := range sts {
		if !s.Usable || s.Remaining == nil {
			continue
		}
		if !found || *s.Remaining > *best.Remaining {
			best, found = s, true
		}
	}
	return best, found
}

// findAccount resolves "main", "<N>" or "account<N>" to an existing account.
func findAccount(spec string) (Account, error) {
	spec = strings.TrimPrefix(strings.ToLower(spec), "account")
	for _, a := range discoverAccounts() {
		if a.Name == spec {
			if a.Name != "main" {
				return a, nil
			}
			if st, err := os.Stat(a.Dir); err != nil || !st.IsDir() {
				return a, fmt.Errorf("account main: %s does not exist", a.Dir)
			}
			return a, nil
		}
	}
	return Account{}, fmt.Errorf("no account %q (see: fleet-central account ls)", spec)
}

// applyAccount makes the spawn options use an account: auto | main | <N>.
// The CLI does this (it has Keychain access); the daemon only sees the
// resulting env. "main" removes CLAUDE_CONFIG_DIR.
func applyAccount(o *SpawnOpts, spec string) error {
	var a Account
	if spec == "auto" {
		sts := probeAccounts(context.Background(), discoverAccounts())
		best, ok := pickAccount(sts)
		if !ok {
			return errors.New("--account auto: no usable account (see: fleet-central account ls)")
		}
		a = Account{Name: best.Name, Dir: best.Dir}
	} else {
		var err error
		if a, err = findAccount(spec); err != nil {
			return err
		}
	}
	o.Account = a.Name
	env := map[string]string{}
	for k, v := range o.Env {
		if envKey(k) != envKey("CLAUDE_CONFIG_DIR") {
			env[k] = v
		}
	}
	if a.Name == "main" {
		o.Unset = append(o.Unset, "CLAUDE_CONFIG_DIR")
	} else {
		env["CLAUDE_CONFIG_DIR"] = a.Dir
	}
	o.Env = env
	if len(env) == 0 {
		o.Env = nil
	}
	return nil
}

func cmdAccount(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: fleet-central account ls [--json] | account pick [--json]")
	}
	// flags may come before the subcommand too: account --json ls
	fl, all := splitFlags(args, map[string]bool{"json": true})
	if len(all) == 0 {
		return errors.New("usage: fleet-central account ls [--json] | account pick [--json]")
	}
	sub, pos := all[0], all[1:]
	fs := flag.NewFlagSet("account "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("usage: fleet-central account %s [--json]", sub)
	}
	switch sub {
	case "ls", "pick":
	default:
		return fmt.Errorf("unknown account command %q (use ls or pick)", sub)
	}
	sts := probeAccounts(context.Background(), discoverAccounts())
	if sub == "pick" {
		best, ok := pickAccount(sts)
		if !ok {
			return errors.New("no usable account (see: fleet-central account ls)")
		}
		if *asJSON {
			return printJSON(best)
		}
		fmt.Fprintln(outW, best.Name)
		return nil
	}
	if *asJSON {
		return printJSON(sts)
	}
	tw := tabwriter.NewWriter(outW, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDIR\tREMAINING\tNOTE")
	for _, s := range sts {
		rem := "-"
		if s.Remaining != nil {
			rem = fmt.Sprintf("%.0f%%", *s.Remaining)
		}
		note := s.Note
		if !s.Usable && note != "" {
			note = "skipped: " + note
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Dir, rem, note)
	}
	return tw.Flush()
}
