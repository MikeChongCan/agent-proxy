// fleet-central: one daemon owns the PTYs of your terminal / coding-agent CLIs
// (claude, codex, amp, shells...). herdr panes, herdr-core terminals, Rex and
// the CLI all attach to the same live session and can all type into it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/MikeChongCan/fleet-central/internal/pty"
	"github.com/MikeChongCan/fleet-central/internal/ws"
)

// version is set at release time with -ldflags "-X main.version=v1.2.3".
var version = "0.1.0-dev"

func usage() {
	fmt.Fprint(os.Stderr, `fleet-central `+version+` — share live agent terminals between herdr, herdr-core, Rex and you

daemon:
  fleet-central serve [--listen 127.0.0.1:7777] [--rex ws://127.0.0.1:9000/agents] [--mirror none|herdr|hc|rex|hc,rex...] (default hc,rex)
  fleet-central serve --daemon ...         start in background if not already running

sessions:
  fleet-central run   [--name N] [--cwd D] [--mirror T] -- claude [args]   start + attach here
  fleet-central spawn [--name N] [--cwd D] [--mirror T] -- codex           start in background (prints JSON)
  fleet-central spawn --profile P [--account auto|main|N] [-- extra args]  start a launch profile
  fleet-central attach [--passive] [--viewer] [--replay BYTES] [--sock P] NAME|ID              attach (Ctrl-\ detaches)
  fleet-central ls [--json]
  fleet-central send NAME [--submit] [--keys enter,esc] [TEXT...]
  fleet-central text NAME [--lines 50]
  fleet-central wait NAME [--until idle|working|blocked|attention] [--timeout 10m]
  fleet-central kill NAME | rm NAME
  fleet-central carry NAME [--lines 400] [--profile P] [--account A] [--name NEW] [--kill-old]
                                         hand a session over to a new one

fleet:
  fleet-central profile ls|show [NAME] [--json]     launch profiles (~/.agentproxy/profiles.json)
  fleet-central account ls|pick [--json]            Claude accounts and their quota left
  fleet-central machine add NAME [--ssh T] [--os darwin|linux|windows] | ls | rm NAME
  fleet-central status [--all] [--json]             sessions of this machine (--all: every machine)
  fleet-central sync [--check] [--on NAME] [--profiles]   put this release on the machines
  --on NAME after spawn ls send text wait kill rm open profile ls account ls|pick version
  fleet-central attach --on NAME X                  attach over ssh

integration:
  fleet-central open NAME|ID --in hc,rex,herdr   open a session in hosts (exists/focused if it is open)
  fleet-central herdr-open NAME            same as: open NAME --in herdr
  fleet-central pick [--herdr]             interactive picker (used by the herdr plugin popup)
  fleet-central token                      print the HTTP API token (for Rex)
  fleet-central version [--json]
`)
}

// ---------- paths ----------

func homeDir() string {
	if d := os.Getenv("AGENTPROXY_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".agentproxy")
}
func sockPath() string {
	if p := os.Getenv("AGENTPROXY_SOCK"); p != "" {
		return p
	}
	return filepath.Join(homeDir(), "agentproxy.sock")
}

func loadToken() (string, error) {
	if t := os.Getenv("AGENTPROXY_TOKEN"); t != "" {
		return t, nil
	}
	p := filepath.Join(homeDir(), "token")
	if b, err := os.ReadFile(p); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(bytes.TrimSpace(b)), nil
	}
	if err := os.MkdirAll(homeDir(), 0o700); err != nil {
		return "", err
	}
	t := randHex(24)
	return t, os.WriteFile(p, []byte(t+"\n"), 0o600)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || (goos == "windows" && strings.HasPrefix(p, `~\`)) {
		h, _ := os.UserHomeDir()
		rest := strings.TrimPrefix(p, "~")
		if goos == "windows" {
			rest = strings.ReplaceAll(rest, `\`, "/") // Join then uses the OS separator
		}
		return filepath.Join(h, rest)
	}
	return p
}

var debug = os.Getenv("AGENTPROXY_DEBUG") != ""

func debugf(f string, a ...any) {
	if debug {
		log.Printf(f, a...)
	}
}

func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return "fleet-central"
	}
	return p
}

// outW and errW are where the fleet subcommands print. Tests replace them.
var (
	outW io.Writer = os.Stdout
	errW io.Writer = os.Stderr
)

func die(err error) {
	var ee errExit
	if errors.As(err, &ee) {
		if ee.Msg != "" {
			fmt.Fprintln(os.Stderr, "fleet-central:", ee.Msg)
		}
		os.Exit(ee.Code)
	}
	fmt.Fprintln(os.Stderr, "fleet-central:", err)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if err := dispatch(os.Args[1], os.Args[2:]); err != nil {
		die(err)
	}
}

// dispatch runs one command. __exec calls it again with the argv it received.
func dispatch(cmd string, args []string) error {
	if cmd != "sync" && cmd != "machine" {
		host, rest, err := extractOn(cmd, args)
		if err != nil {
			return err
		}
		if host != "" {
			return runOn(host, cmd, rest)
		}
	}
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "run":
		err = cmdRun(args, true)
	case "spawn":
		err = cmdRun(args, false)
	case "attach":
		err = cmdAttach(args)
	case "ls", "list":
		err = cmdLs(args)
	case "send":
		err = cmdSend(args)
	case "text":
		err = cmdText(args)
	case "wait":
		err = cmdWait(args)
	case "kill", "rm":
		err = cmdKill(cmd, args)
	case "open":
		err = cmdOpen(args)
	case "herdr-open":
		err = cmdHerdrOpen(args)
	case "pick":
		err = cmdPick(args)
	case "profile":
		err = cmdProfile(args)
	case "account":
		err = cmdAccount(args)
	case "machine":
		err = cmdMachine(args)
	case "status":
		err = cmdStatus(args)
	case "sync":
		err = cmdSync(args)
	case "carry":
		err = cmdCarry(args)
	case "__exec":
		err = cmdExec(stdinR)
	case "__write-profiles":
		err = cmdWriteProfiles()
	case "token":
		var t string
		if t, err = loadToken(); err == nil {
			fmt.Fprintln(outW, t)
		}
	case "version", "--version":
		err = cmdVersion(args)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		return errExit{Code: 2}
	}
	return err
}

// cmdVersion prints the version; --json adds the OS and CPU (sync and
// machine add read it on the remote side).
// daemonProbeTimeout is how long `version --json` waits for the daemon.
var daemonProbeTimeout = time.Second

// probeDaemon asks the daemon for its version. A daemon that is not running
// (no socket, connection refused) is ("", nil); a probe that failed (timeout,
// bad answer) is an error, so a stale daemon is never mistaken for none.
func probeDaemon(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://agentproxy/v1/health", nil)
	resp, err := newClient().hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("no answer in %s", daemonProbeTimeout)
		}
		// a socket path that is too long cannot have a daemon behind it
		if noDaemon(err) || checkSockPath(absSockPath()) != nil {
			return "", nil
		}
		return "", fmt.Errorf("probe failed: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil { // cut off or stalled: what arrived may look complete but is not
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("no answer in %s", daemonProbeTimeout)
		}
		return "", fmt.Errorf("probe failed: reading the answer: %v", err)
	}
	var h daemonHealth
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &h) != nil || h.Version == "" {
		return "", fmt.Errorf("bad health answer (HTTP %d)", resp.StatusCode)
	}
	return h.Version, nil
}

// noDaemon says that a dial error means nothing is listening.
func noDaemon(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection refused") || strings.Contains(s, "no such file or directory") ||
		strings.Contains(s, "cannot find the file") || strings.Contains(s, "actively refused")
}

func cmdVersion(args []string) error {
	for _, a := range args {
		if a == "--json" || a == "-json" {
			rv := RemoteVersion{Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}
			ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
			defer cancel()
			v, err := probeDaemon(ctx)
			rv.Daemon = v
			if err != nil {
				rv.DaemonError = err.Error()
			}
			return printJSON(rv)
		}
	}
	fmt.Fprintln(outW, version)
	return nil
}

// ---------- serve ----------

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", envOr("AGENTPROXY_LISTEN", "127.0.0.1:7777"), "TCP address for the HTTP/WS API (\"\" to disable)")
	rex := fs.String("rex", os.Getenv("AGENTPROXY_REX_URL"), "Rex WebSocket URL to dial out to (optional)")
	rexToken := fs.String("rex-token", os.Getenv("AGENTPROXY_REX_TOKEN"), "bearer token sent to Rex (default: fleet-central token)")
	mirror := fs.String("mirror", envOr("AGENTPROXY_MIRROR", "hc,rex"), "auto-open new sessions in: none|herdr|hc|rex, or a list like hc,rex")
	scroll := fs.Int("scrollback", 4<<20, "scrollback bytes kept per session")
	idle := fs.Duration("idle-after", 1500*time.Millisecond, "no output for this long => status idle")
	herdr := fs.String("herdr-bin", "", "herdr binary (default $HERDR_BIN_PATH or herdr)")
	hc := fs.String("hc-bin", "hc", "herdr-core binary")
	rexBin := fs.String("rex-bin", envOr("AGENTPROXY_REX_BIN", "rex"), "Rex binary (for --mirror rex)")
	herdrSpace := fs.String("herdr-space", envOr("AGENTPROXY_HERDR_SPACE", "agentproxy"), "Herdr app space that shows hc views (\"\" = do not show them in the Herdr app)")
	rexSession := fs.String("rex-session", envOr("AGENTPROXY_REX_SESSION", "agentproxy"), "Rex session (label or ID) that holds mirrored windows")
	daemon := fs.Bool("daemon", false, "start in background if not already running, then exit")
	_ = fs.Parse(args)

	if *daemon {
		var rest []string
		for _, a := range args {
			if a != "--daemon" && a != "-daemon" {
				rest = append(rest, a)
			}
		}
		return ensureDaemon(rest)
	}

	if err := os.MkdirAll(homeDir(), 0o700); err != nil {
		return err
	}
	token, err := loadToken()
	if err != nil {
		return err
	}
	if *rexToken == "" {
		*rexToken = token
	}
	// Viewers run in the session's cwd, so the socket they get must be absolute.
	sp := absSockPath()
	m := NewManager(Config{Scrollback: *scroll, IdleAfter: *idle, Mirror: *mirror, HerdrBin: *herdr, HCBin: *hc, RexBin: *rexBin, RexSession: *rexSession, HerdrSpace: *herdrSpace, Self: selfPath(), Sock: sp})
	api := &API{m: m, token: token}

	if err := checkSockPath(sp); err != nil {
		return err
	}
	if c, err := net.DialTimeout("unix", sp, 300*time.Millisecond); err == nil {
		c.Close()
		return fmt.Errorf("already running (socket %s)", sp)
	}
	_ = os.Remove(sp)
	ul, err := net.Listen("unix", sp)
	if err != nil {
		return err
	}
	_ = os.Chmod(sp, 0o600)
	go func() { log.Fatal((&http.Server{Handler: logRequests(api.Handler(false))}).Serve(ul)) }()
	log.Printf("fleet-central %s listening on unix:%s", version, sp)

	if *listen != "" {
		host, _, _ := net.SplitHostPort(*listen)
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			log.Printf("WARNING: API exposed on non-loopback %s — anyone with the token can type into your terminals", *listen)
		}
		tl, err := net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		go func() { log.Fatal((&http.Server{Handler: logRequests(api.Handler(true))}).Serve(tl)) }()
		log.Printf("HTTP/WS API on http://%s (token: fleet-central token)", *listen)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if *rex != "" {
		go runUplink(ctx, m, *rex, *rexToken)
	}
	<-ctx.Done()
	log.Printf("shutting down; killing %d sessions", len(m.List()))
	for _, s := range m.List() {
		if !s.Exited {
			_ = m.Remove(s.ID)
		}
	}
	time.Sleep(300 * time.Millisecond)
	_ = os.Remove(sp)
	return nil
}

// checkSockPath rejects socket paths longer than the OS allows (sun_path:
// 104 bytes on macOS, 108 on Linux, including the NUL byte). Without this
// check, bind fails with a confusing "invalid argument".
func checkSockPath(p string) error {
	max := 107
	if runtime.GOOS == "darwin" {
		max = 103
	}
	if len(p) > max {
		return fmt.Errorf("socket path is %d bytes, the limit on %s is %d: %s — set AGENTPROXY_SOCK or AGENTPROXY_HOME to a shorter path", len(p), runtime.GOOS, max, p)
	}
	return nil
}

func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

func ensureDaemon(serveArgs []string) error {
	c := newClient()
	if c.alive() {
		return nil
	}
	if err := checkSockPath(absSockPath()); err != nil {
		return err
	}
	if err := os.MkdirAll(homeDir(), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(homeDir(), "agentproxy.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := startDetached(append([]string{"serve"}, serveArgs...), lf); err != nil {
		return err
	}
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if c.alive() {
			return nil
		}
	}
	return fmt.Errorf("daemon did not start; see %s", filepath.Join(homeDir(), "agentproxy.log"))
}

// ---------- unix-socket client ----------

type client struct{ hc *http.Client }

// newClient is a variable so tests can point the client at a test server.
var newClient = func() *client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sockPath())
	}}
	return &client{hc: &http.Client{Transport: tr}}
}

func (c *client) alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://agentproxy/v1/health", nil)
	resp, err := c.hc.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// daemonHealth is the answer of /v1/health.
type daemonHealth struct {
	Version  string   `json:"version"`
	Features []string `json:"features"`
}

func (c *client) health(ctx context.Context) (daemonHealth, error) {
	var h daemonHealth
	err := c.doCtx(ctx, "GET", "/v1/health", nil, &h)
	return h, err
}

// requireDaemonFeatures fails when o uses profile, account or unset and the
// running daemon is too old to know them (it would ignore them and start
// something else). It never restarts the daemon: that would kill sessions.
func requireDaemonFeatures(c *client, o SpawnOpts) error {
	var need, flags []string
	if o.Profile != "" {
		need, flags = append(need, "profiles"), append(flags, "--profile")
	}
	if o.Account != "" {
		need, flags = append(need, "account"), append(flags, "--account")
	}
	if len(o.Unset) > 0 && o.Account == "" {
		need, flags = append(need, "unset"), append(flags, "--profile/--account")
	}
	if len(need) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h, err := c.health(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, f := range h.Features {
		have[f] = true
	}
	for _, n := range need {
		if !have[n] {
			v := h.Version
			if v == "" {
				v = "unknown version"
			}
			return fmt.Errorf("the running daemon (%s) is too old for %s: restart it when its sessions are done (pkill -f 'fleet-central serve'; fleet-central serve --daemon ...)", v, strings.Join(flags, "/"))
		}
	}
	return nil
}

// warnMirrorSkip prints one warning when o skips a mirror host and the
// daemon does not know mirror_skip (an old daemon ignores it). It never fails.
func warnMirrorSkip(c *client, o SpawnOpts) {
	if len(o.MirrorSkip) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h, err := c.health(ctx)
	if err != nil || slices.Contains(h.Features, "mirror_skip") {
		return
	}
	fmt.Fprintf(errW, "fleet-central: the running daemon is old; restart it to stop duplicate views in %s\n", strings.Join(o.MirrorSkip, ", "))
}

func (c *client) do(method, path string, body, out any) error {
	_, err := c.doStatus(context.Background(), method, path, body, out)
	return err
}

// doCtx is do with a context (a deadline or a cancel).
func (c *client) doCtx(ctx context.Context, method, path string, body, out any) error {
	_, err := c.doStatus(ctx, method, path, body, out)
	return err
}

// errRouteNotFound is a 404 from the router itself (an older daemon), not a
// "no session" error.
var errRouteNotFound = errors.New("404 page not found")

func (c *client) doStatus(ctx context.Context, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, "http://agentproxy"+path, rd)
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("daemon not reachable (%v) — start it with: fleet-central serve --daemon", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return resp.StatusCode, errors.New(e.Error)
		}
		if resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(b)) == "404 page not found" {
			return resp.StatusCode, errRouteNotFound
		}
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, b)
	}
	if out != nil {
		if s, ok := out.(*string); ok {
			*s = string(b)
			return resp.StatusCode, nil
		}
		return resp.StatusCode, json.Unmarshal(b, out)
	}
	return resp.StatusCode, nil
}

// ---------- CLI commands ----------

func cmdRun(args []string, attach bool) error {
	name := "run"
	if !attach {
		name = "spawn"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	sname := fs.String("name", "", "session name")
	cwd := fs.String("cwd", "", "working directory (default: current dir)")
	cwdHerdr := fs.Bool("cwd-from-herdr", false, "take cwd from HERDR_PLUGIN_CONTEXT_JSON")
	mirror := fs.String("mirror", "", "open in: none|herdr|hc|rex, or a list like hc,rex (default: daemon setting, hc,rex)")
	origin := fs.String("origin", "cli", "origin label (herdr-plugin focuses the new herdr tab)")
	profile := fs.String("profile", "", "launch profile (see: profile ls); the args after -- are added to its command")
	account := fs.String("account", "", "Claude account: auto|main|N (see: account ls)")
	var env multiFlag
	fs.Var(&env, "env", "KEY=VALUE (repeatable)")
	_ = fs.Parse(args)
	argv := fs.Args()
	if len(argv) == 0 && *profile == "" {
		return errors.New("missing command, e.g. fleet-central " + name + " -- claude")
	}
	if *cwd == "" && *cwdHerdr {
		if *cwd = cwdFromHerdrContext(); *cwd == "" {
			*cwd, _ = os.UserHomeDir() // plugin cwd is the plugin dir; don't use it
		}
	}
	if *cwd == "" {
		*cwd, _ = os.Getwd()
	} else {
		// relative to the caller, not to the daemon's working directory
		*cwd = absNoClean(expandHome(*cwd))
	}
	if err := ensureDaemon(nil); err != nil {
		return err
	}
	o := SpawnOpts{Name: *sname, Cmd: argv, Cwd: *cwd, Mirror: *mirror, Origin: *origin, Env: env.m(), Profile: *profile}
	if *account != "" {
		if err := applyAccount(&o, *account); err != nil {
			return err
		}
	}
	if attach && pty.IsTerminal(os.Stdout) {
		o.Cols, o.Rows, _ = pty.GetSize(os.Stdout)
	}
	if attach {
		// this terminal already shows the session in its own host
		o.MirrorSkip = callerHosts()
	}
	if err := requireDaemonFeatures(newClient(), o); err != nil {
		return err
	}
	warnMirrorSkip(newClient(), o)
	var info SessionInfo
	if err := newClient().do("POST", "/v1/sessions", o, &info); err != nil {
		return err
	}
	if !attach {
		return printJSON(info)
	}
	return attachSession(info.ID, 0, false, false, true, false)
}

// callerHosts lists the mirror hosts this process runs in: an hc terminal,
// a Rex block or a herdr pane.
func callerHosts() []string {
	var out []string
	for _, h := range []struct{ env, target string }{
		{"HC_TERMINAL_ID", "hc"}, {"REX_BLOCK", "rex"}, {"HERDR_PANE_ID", "herdr"},
	} {
		if os.Getenv(h.env) != "" {
			out = append(out, h.target)
		}
	}
	return out
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
func (m multiFlag) m() map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, kv := range m {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func cwdFromHerdrContext() string {
	var v any
	if json.Unmarshal([]byte(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON")), &v) != nil {
		return ""
	}
	var walk func(any) string
	walk = func(x any) string {
		switch t := x.(type) {
		case map[string]any:
			for _, k := range []string{"cwd", "path", "root"} {
				if s, ok := t[k].(string); ok && strings.HasPrefix(s, "/") {
					return s
				}
			}
			for _, c := range t {
				if s := walk(c); s != "" {
					return s
				}
			}
		case []any:
			for _, c := range t {
				if s := walk(c); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(v)
}

func cmdAttach(args []string) error {
	fs := flag.NewFlagSet("attach", flag.ExitOnError)
	passive := fs.Bool("passive", false, "never resize the session (viewer)")
	viewer := fs.Bool("viewer", false, "background view (hc/Rex/herdr mirror): take the size only after you type here")
	replay := fs.Int("replay", 64*1024, "scrollback bytes to replay")
	noDetach := fs.Bool("no-detach-key", false, "pass Ctrl-\\ through to the program")
	osc := fs.Bool("osc-status", false, "emit OSC 7501 status (auto inside herdr-core)")
	sock := fs.String("sock", "", "daemon socket (default $AGENTPROXY_SOCK or ~/.agentproxy/agentproxy.sock)")
	_ = fs.Parse(args)
	if *sock != "" {
		os.Setenv("AGENTPROXY_SOCK", *sock)
	}
	if fs.NArg() != 1 {
		return errors.New("usage: fleet-central attach NAME")
	}
	return attachSession(fs.Arg(0), *replay, *passive, *viewer, !*noDetach, *osc)
}

func attachSession(name string, replay int, passive, viewer, detachKey, osc bool) error {
	conn, err := net.Dial("unix", sockPath())
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	q := url.Values{}
	if replay > 0 {
		q.Set("replay", strconv.Itoa(replay))
	}
	tty := pty.IsTerminal(os.Stdin) && pty.IsTerminal(os.Stdout)
	if passive || !tty {
		q.Set("passive", "1")
	}
	if viewer {
		q.Set("viewer", "1")
	}
	if tty {
		if c, r, err := pty.GetSize(os.Stdout); err == nil {
			q.Set("cols", strconv.Itoa(int(c)))
			q.Set("rows", strconv.Itoa(int(r)))
		}
	}
	wc, err := ws.Dial(conn, "agentproxy", "/v1/sessions/"+url.PathEscape(name)+"/attach?"+q.Encode(), nil)
	if err != nil {
		conn.Close()
		return err
	}
	restore := func() {}
	if tty {
		if r, err := pty.MakeRaw(os.Stdin); err == nil {
			restore = r
		}
	}
	out := bufio.NewWriterSize(os.Stdout, 64*1024)
	rep := newStatusReporter(name, selfPath(), absSockPath(), osc, out)
	// exitMu makes the first exit win: after a detach closes the WebSocket,
	// the output loop must not exit first with "connection closed".
	var exitMu sync.Mutex
	exitLocked := func(msg string, code int) {
		restore()
		rep.finish()
		if msg != "" {
			fmt.Fprintf(os.Stderr, "\r\n[fleet-central] %s\r\n", msg)
		}
		os.Exit(code)
	}
	finish := func(msg string, code int) {
		exitMu.Lock()
		exitLocked(msg, code)
	}

	if tty && !passive {
		watchResize(func() {
			if c, r, err := pty.GetSize(os.Stdout); err == nil {
				b, _ := json.Marshal(map[string]any{"type": "resize", "cols": c, "rows": r})
				_ = wc.WriteText(b)
			}
		})
	}
	go func() {
		in := pty.InputReader(os.Stdin)
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				data := buf[:n]
				if detachKey && tty {
					if i := bytes.IndexByte(data, 0x1c); i >= 0 { // Ctrl-\
						if i > 0 {
							_ = wc.WriteBinary(append([]byte(nil), data[:i]...))
						}
						exitMu.Lock()
						wc.Close(1000, "detach")
						exitLocked("detached from "+name+" (still running)", 0)
					}
				}
				if wc.WriteBinary(append([]byte(nil), data...)) != nil {
					return
				}
			}
			if err != nil {
				if !tty { // stdin EOF on a pipe: keep viewing
					return
				}
				exitMu.Lock()
				wc.Close(1000, "")
				exitLocked("", 0)
			}
		}
	}()

	for {
		op, data, err := wc.ReadMessage()
		if err != nil {
			out.Flush()
			finish("connection closed", 1)
		}
		switch op {
		case ws.OpBin:
			rep.write(data)
		case ws.OpText:
			if m := parseServerMsg(data); m != nil {
				switch m.Type {
				case "hello":
					rep.onHello(m.Session)
				case "status":
					rep.onStatus(m.Agent, m.Status, m.Source, m.OSC)
				case "exit":
					out.Flush()
					finish(fmt.Sprintf("%s exited (code %d)", name, m.Code), m.Code)
				case "overflow":
					out.Flush()
					finish("terminal too slow, dropped; reattach with: fleet-central attach "+rep.sessionID, 1)
				}
			}
		}
	}
}

// serverMsg is a JSON control message from the attach WebSocket.
type serverMsg struct {
	Type, Status, Agent, Source, OSC string
	Code                             int
	Session                          *SessionInfo
}

func parseServerMsg(b []byte) *serverMsg {
	var m serverMsg
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

func cmdLs(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	_ = fs.Parse(args)
	var list []SessionInfo
	if err := newClient().do("GET", "/v1/sessions", nil, &list); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(list)
	}
	tw := tabwriter.NewWriter(outW, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSTATUS\tCLIENTS\tAGE\tACCOUNT\tPROFILE\tCWD\tCMD")
	for _, s := range list {
		st := s.Status
		if s.Exited {
			st = fmt.Sprintf("exited(%d)", s.ExitCode)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.ID, st, s.Clients,
			time.Since(s.Created).Round(time.Second), dash(s.Account), dash(s.Profile), s.Cwd, strings.Join(s.Cmd, " "))
	}
	return tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Go's flag package stops at the first positional, so pull flags out of any position.
func splitFlags(args []string, boolFlags map[string]bool) (flags, pos []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && !boolFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return
}

func cmdSend(args []string) error {
	fl, pos := splitFlags(args, map[string]bool{"submit": true})
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	submit := fs.Bool("submit", false, "press Enter after the text")
	keys := fs.String("keys", "", "comma-separated keys: enter,esc,ctrl+c,up,tab...")
	_ = fs.Parse(fl)
	if len(pos) < 1 {
		return errors.New("usage: fleet-central send NAME [--submit] [--keys k1,k2] [TEXT...]")
	}
	c := Cmd{Text: strings.Join(pos[1:], " "), Submit: *submit}
	if *keys != "" {
		c.Keys = strings.Split(*keys, ",")
	}
	return newClient().do("POST", "/v1/sessions/"+url.PathEscape(pos[0])+"/input", c, nil)
}

func cmdText(args []string) error {
	fl, pos := splitFlags(args, nil)
	fs := flag.NewFlagSet("text", flag.ExitOnError)
	lines := fs.Int("lines", 50, "lines")
	_ = fs.Parse(fl)
	if len(pos) != 1 {
		return errors.New("usage: fleet-central text NAME [--lines N]")
	}
	s, err := fetchText(newClient(), pos[0], *lines)
	if err != nil {
		return err
	}
	fmt.Fprint(outW, s)
	return nil
}

func cmdWait(args []string) error {
	fl, pos := splitFlags(args, nil)
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	until := fs.String("until", "idle", "idle|working|blocked|attention")
	to := fs.Duration("timeout", 0, "timeout (0 = forever)")
	_ = fs.Parse(fl)
	if len(pos) != 1 {
		return errors.New("usage: fleet-central wait NAME [--until idle] [--timeout 10m]")
	}
	var info SessionInfo
	err := newClient().do("POST", "/v1/sessions/"+url.PathEscape(pos[0])+"/wait", Cmd{Until: *until, TimeoutMs: int(to.Milliseconds())}, &info)
	if err != nil {
		return err
	}
	fmt.Fprintln(outW, info.Status)
	return nil
}

func cmdKill(cmd string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: fleet-central %s NAME", cmd)
	}
	if cmd == "rm" {
		return newClient().do("DELETE", "/v1/sessions/"+url.PathEscape(args[0]), nil, nil)
	}
	return newClient().do("POST", "/v1/sessions/"+url.PathEscape(args[0])+"/kill", Cmd{}, nil)
}

func cmdOpen(args []string) error {
	fl, pos := splitFlags(args, map[string]bool{"json": true})
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	in := fs.String("in", "", "hosts: hc, rex, herdr (comma-separated)")
	asJSON := fs.Bool("json", false, "JSON output")
	_ = fs.Parse(fl)
	if len(pos) != 1 || *in == "" {
		return errors.New("usage: fleet-central open NAME|ID --in hc,rex,herdr")
	}
	res, err := openInDaemon(pos[0], splitTargets(*in), true)
	if errors.Is(err, errOldDaemon) {
		return errors.New("daemon too old: restart it (fleet-central serve --daemon after stopping the old one)")
	}
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Fprintln(outW, string(b))
	}
	failed := false
	for _, r := range res {
		if r.Error != "" {
			failed = true
			fmt.Fprintf(os.Stderr, "%s: error: %s\n", r.Target, r.Error)
		} else if !*asJSON {
			fmt.Fprintf(outW, "%s: %s\n", r.Target, r.Action)
		}
	}
	if failed {
		return errors.New("open failed")
	}
	return nil
}

var errOldDaemon = errors.New("daemon has no open endpoint")

// openInDaemon asks the daemon to open a session in hosts. The daemon runs
// the host CLIs, so its --hc-bin, --rex-bin, --rex-session and --herdr-bin
// apply.
func openInDaemon(key string, targets []string, focus bool) ([]OpenResult, error) {
	var res []OpenResult
	req := map[string]any{"targets": targets, "focus": focus}
	for _, t := range targets {
		// a herdr tab must land in the caller's herdr session, not the daemon's
		// sent even when empty: an unset caller socket means herdr's default,
		// not the daemon's own HERDR_SOCKET_PATH
		if t == "herdr" {
			req["herdr_socket"] = os.Getenv("HERDR_SOCKET_PATH")
		}
	}
	code, err := newClient().doStatus(context.Background(), "POST", "/v1/sessions/"+url.PathEscape(key)+"/open", req, &res)
	if code == http.StatusNotFound && errors.Is(err, errRouteNotFound) {
		return nil, errOldDaemon
	}
	return res, err
}

func cmdHerdrOpen(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: fleet-central herdr-open NAME")
	}
	return openHerdr(args[0])
}

// openHerdr is `open --in herdr`. An older daemon has no open endpoint;
// then it falls back to the old local path.
func openHerdr(key string) error {
	res, err := openInDaemon(key, []string{"herdr"}, true)
	if errors.Is(err, errOldDaemon) {
		var info SessionInfo
		if err := newClient().do("GET", "/v1/sessions/"+url.PathEscape(key), nil, &info); err != nil {
			return err
		}
		_, err = herdrOpen("", selfPath(), absSockPath(), nil, &info, true)
		return err
	}
	if err != nil {
		return err
	}
	for _, r := range res {
		if r.Error != "" {
			return errors.New(r.Error)
		}
	}
	return nil
}

func cmdPick(args []string) error {
	fs := flag.NewFlagSet("pick", flag.ExitOnError)
	toHerdr := fs.Bool("herdr", false, "open the choice in a new herdr tab instead of attaching here")
	_ = fs.Parse(args)
	if err := ensureDaemon(nil); err != nil {
		return err
	}
	var list []SessionInfo
	if err := newClient().do("GET", "/v1/sessions", nil, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("no fleet-central sessions. start one: fleet-central spawn -- claude")
		time.Sleep(2 * time.Second)
		return nil
	}
	for i, s := range list {
		fmt.Printf("  %d) %-20s %-8s %s  (%s)\n", i+1, s.Name, s.Status, strings.Join(s.Cmd, " "), s.Cwd)
	}
	fmt.Print("\nattach to #: ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(list) {
		return nil
	}
	s := list[n-1]
	if *toHerdr {
		return openHerdr(s.ID)
	}
	return attachSession(s.ID, 64*1024, false, false, true, false)
}
