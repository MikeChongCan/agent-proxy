package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// mirror opens a viewer for a session in herdr, herdr-core and/or Rex so a
// session started anywhere shows up in every frontend automatically.
func (m *Manager) mirror(s *Session, targets string) {
	for _, t := range strings.Split(targets, ",") {
		var err error
		switch strings.TrimSpace(t) {
		case "herdr":
			err = herdrOpen(m.cfg.HerdrBin, m.cfg.Self, s.Name, s.Cwd, s.Origin == "herdr-plugin")
		case "hc":
			err = hcOpen(m.cfg.HCBin, m.cfg.Self, s.Name)
		case "rex":
			err = rexOpen(m.cfg.RexBin, m.cfg.RexSession, m.cfg.Self, s.Name, s.Cwd)
		case "", "none":
		default:
			err = fmt.Errorf("unknown mirror target %q", t)
		}
		if err != nil {
			log.Printf("mirror %s -> %s: %v", s.Name, t, err)
		}
	}
}

// herdrOpen creates a herdr tab whose root pane runs `agentproxy attach NAME`.
//
//	herdr tab create --label NAME --cwd DIR [--no-focus]  → .result.root_pane.pane_id
//	herdr pane run <pane_id> "agentproxy attach NAME"
func herdrOpen(bin, self, name, cwd string, focus bool) error {
	if bin == "" {
		bin = herdrBin()
	}
	args := []string{"tab", "create", "--label", name}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	if focus {
		args = append(args, "--focus")
	} else {
		args = append(args, "--no-focus")
	}
	out, err := exec.Command(bin, args...).Output()
	if err != nil {
		return fmt.Errorf("%s %s: %w", bin, strings.Join(args, " "), errDetail(err))
	}
	pane := findPaneID(out)
	if pane == "" {
		return fmt.Errorf("could not find pane_id in herdr output: %s", out)
	}
	var parts []string
	for _, a := range attachArgv(attachCmdName(self), name) {
		parts = append(parts, shellQuote(a))
	}
	cmdline := strings.Join(parts, " ")
	if out, err := exec.Command(bin, "pane", "run", pane, cmdline).CombinedOutput(); err != nil {
		return fmt.Errorf("herdr pane run: %w: %s", err, out)
	}
	return nil
}

// hcOpen starts a persistent herdr-core terminal that views the session.
func hcOpen(bin, self, name string) error {
	if bin == "" {
		bin = "hc"
	}
	args := append([]string{"run", "--bg", "--name", name}, attachArgv(viewerCmd(self), name)...)
	out, err := runCmd(bin, args...)
	if err != nil {
		return fmt.Errorf("hc run: %w: %s", err, out)
	}
	return nil
}

// runCmd runs a frontend CLI and returns its combined output. Tests replace it.
var runCmd = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// runOut runs a frontend CLI and returns only its stdout (for JSON output).
// Tests replace it.
var runOut = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

// rexMu serializes rexOpen, so that two sessions spawned at the same time
// cannot both create the Rex session.
var rexMu sync.Mutex

// rexOpen opens a viewer for the session as a new window in one Rex session
// (default label "agentproxy"). The Rex session is created on first use.
//
//	rex ls --json                                   → find .sessions[].label == SESSION
//	rex window new -s ID NAME --focus=false --shell=none [-c DIR] -- agentproxy attach NAME
//	rex new SESSION --window NAME --shell=none [-c DIR] -- agentproxy attach NAME   (if missing)
func rexOpen(bin, session, self, name, cwd string) error {
	if bin == "" {
		bin = "rex"
	}
	if session == "" {
		session = "agentproxy"
	}
	argv := attachArgv(viewerCmd(self), name)
	opts := []string{"--shell=none"}
	if cwd != "" {
		opts = append(opts, "-c", cwd)
	}
	rexMu.Lock()
	defer rexMu.Unlock()
	out, err := runOut(bin, "ls", "--json")
	if err != nil {
		return fmt.Errorf("rex ls: %w", errDetail(err))
	}
	var ls struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return fmt.Errorf("rex ls: bad JSON: %v", err)
	}
	id := ""
	for _, s := range ls.Sessions {
		if s.Label == session || s.ID == session { // label or full session ID
			id = s.ID
			break
		}
	}
	var args []string
	if id == "" {
		args = append([]string{"new", session, "--window", name}, opts...)
	} else {
		args = append([]string{"window", "new", "-s", id, name, "--focus=false"}, opts...)
	}
	args = append(append(args, "--"), argv...)
	if out, err := runCmd(bin, args...); err != nil {
		return fmt.Errorf("rex %s: %w: %s", args[0], err, out)
	}
	return nil
}

// viewerCmd is the agentproxy binary a frontend server (hc, Rex) runs. Those
// servers have their own PATH, so prefer the absolute path of this binary.
func viewerCmd(self string) string {
	if self != "" {
		return self
	}
	return "agentproxy"
}

// attachArgv is the viewer command line. When the daemon uses a non-default
// home or socket, it passes the socket on, so the viewer finds this daemon.
func attachArgv(cmd, name string) []string {
	argv := []string{cmd, "attach", name}
	if os.Getenv("AGENTPROXY_SOCK") != "" || os.Getenv("AGENTPROXY_HOME") != "" {
		if runtime.GOOS == "windows" { // no env(1) there
			return []string{cmd, "attach", "--sock", sockPath(), name}
		}
		argv = append([]string{"env", "AGENTPROXY_SOCK=" + sockPath()}, argv...)
	}
	return argv
}

func herdrBin() string {
	if b := os.Getenv("HERDR_BIN_PATH"); b != "" {
		return b
	}
	return "herdr"
}

// attachCmdName prefers the bare command name when agentproxy is on PATH, so
// herdr's resume command ("first word must be a plain command on PATH") works.
func attachCmdName(self string) string {
	if p, err := exec.LookPath("agentproxy"); err == nil && p != "" {
		return "agentproxy"
	}
	return self
}

// findPaneID returns .result.root_pane.pane_id, else the first "pane_id" anywhere.
func findPaneID(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	if m, ok := v.(map[string]any); ok {
		if r, ok := m["result"].(map[string]any); ok {
			if rp, ok := r["root_pane"].(map[string]any); ok {
				if id, ok := rp["pane_id"].(string); ok {
					return id
				}
			}
		}
	}
	var walk func(any) string
	walk = func(x any) string {
		switch t := x.(type) {
		case map[string]any:
			if id, ok := t["pane_id"].(string); ok {
				return id
			}
			for _, c := range t {
				if id := walk(c); id != "" {
					return id
				}
			}
		case []any:
			for _, c := range t {
				if id := walk(c); id != "" {
					return id
				}
			}
		}
		return ""
	}
	return walk(v)
}

// ---------- status reporting from inside a herdr pane / hc terminal ----------

// statusReporter is used by `agentproxy attach`. herdr can't see the agent
// process (the pane's foreground process is agentproxy), so we report state
// through herdr's integration API and herdr-core's OSC 7501.
type statusReporter struct {
	herdrPane string
	herdrBin  string
	hc        bool
	agent     string
	session   string
	self      string
	sentFirst bool
	last      string
}

func newStatusReporter(session, self string, forceOSC bool) *statusReporter {
	r := &statusReporter{session: session, self: self}
	if os.Getenv("HERDR_ENV") == "1" && os.Getenv("HERDR_PANE_ID") != "" {
		r.herdrPane = os.Getenv("HERDR_PANE_ID")
		r.herdrBin = herdrBin()
	}
	r.hc = forceOSC || os.Getenv("HC_TERMINAL_ID") != ""
	return r
}

func (r *statusReporter) active() bool { return r.herdrPane != "" || r.hc }

func (r *statusReporter) report(agent, status string) {
	if agent != "" {
		r.agent = agent
	}
	if status == r.last || r.agent == "" {
		return
	}
	r.last = status
	state := status
	switch status {
	case "working", "idle", "blocked":
	default:
		state = "unknown"
	}
	if r.hc {
		// herdr-core Program Status Protocol
		fmt.Fprintf(os.Stdout, "\x1b]7501;state=%s:app=%s\x1b\\", state, r.agent)
	}
	if r.herdrPane != "" {
		args := []string{"pane", "report-agent", r.herdrPane,
			"--source", "agentproxy", "--agent", r.agent, "--state", state,
			"--seq", strconv.FormatInt(time.Now().UnixMilli(), 10)}
		if !r.sentFirst {
			// resume command lets herdr re-attach after a restore
			args = append(append(args, "--"), attachArgv(attachCmdName(r.self), r.session)...)
		}
		go func(args []string) {
			if out, err := exec.Command(r.herdrBin, args...).CombinedOutput(); err != nil {
				debugf("herdr report-agent: %v: %s", err, out)
			}
		}(args)
		r.sentFirst = true
	}
}

func (r *statusReporter) release() {
	if r.herdrPane == "" || r.agent == "" {
		return
	}
	_ = exec.Command(r.herdrBin, "pane", "release-agent", r.herdrPane, "--source", "agentproxy", "--agent", r.agent,
		"--seq", strconv.FormatInt(time.Now().UnixMilli(), 10)).Run()
}

func errDetail(err error) error {
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
