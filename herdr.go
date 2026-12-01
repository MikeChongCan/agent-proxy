package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ---------- opening a session in a host (hc, Rex, herdr) ----------

// OpenResult is the outcome of opening a session in one host.
type OpenResult struct {
	Target string `json:"target"`
	Action string `json:"action,omitempty"` // created | exists | focused
	Error  string `json:"error,omitempty"`
}

// One mutex per target serializes lookup and create in the daemon, so a
// spawn-time mirror and an `open` cannot both create a view.
var (
	hcMu    sync.Mutex
	rexMu   sync.Mutex
	herdrMu sync.Mutex
)

// splitTargets parses "hc,rex" into its targets.
func splitTargets(list string) []string {
	var out []string
	for _, t := range strings.Split(list, ",") {
		if t = strings.TrimSpace(t); t != "" && t != "none" {
			out = append(out, t)
		}
	}
	return out
}

// skipTargets removes the targets in skip from a mirror list like "hc,rex".
// It returns "none" when no target is left.
func skipTargets(list string, skip []string) string {
	if len(skip) == 0 {
		return list
	}
	var keep []string
	for _, t := range splitTargets(list) {
		if !slices.Contains(skip, t) {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		return "none"
	}
	return strings.Join(keep, ",")
}

// Open opens a view of the session in each target host. The view runs
// `fleet-central attach --sock <socket> <id>`, so it binds to this daemon and
// this session, never to a name.
func (m *Manager) Open(s *Session, targets []string, focus bool) []OpenResult {
	return m.OpenWith(s, targets, focus, nil)
}

// OpenWith is Open with the caller's herdr socket (HERDR_SOCKET_PATH), so a
// herdr tab lands in the caller's herdr session. nil uses the daemon's own;
// "" means the caller has none (herdr's default socket).
func (m *Manager) OpenWith(s *Session, targets []string, focus bool, herdrSock *string) []OpenResult {
	info := s.Info()
	var res []OpenResult
	for _, t := range targets {
		r := OpenResult{Target: t}
		var err error
		if info.Exited {
			err = errExited
		} else {
			switch t {
			case "hc":
				r.Action, err = hcOpen(m.cfg.HCBin, m.cfg.Self, m.sock(), m.cfg.HerdrSpace, info)
			case "rex":
				r.Action, err = rexOpen(m.cfg.RexBin, m.cfg.RexSession, m.cfg.Self, m.sock(), info, focus)
			case "herdr":
				r.Action, err = herdrOpen(m.cfg.HerdrBin, m.cfg.Self, m.sock(), herdrSock, info, focus)
			default:
				err = fmt.Errorf("unknown target %q (use hc, rex or herdr)", t)
			}
		}
		if err != nil {
			r.Action, r.Error = "", err.Error()
		}
		res = append(res, r)
	}
	return res
}

// mirror opens a session in its spawn-time targets. Mirrors never take
// focus, except the herdr plugin's own "new" action.
func (m *Manager) mirror(s *Session, targets string) {
	for _, t := range splitTargets(targets) {
		focus := t == "herdr" && s.Origin == "herdr-plugin"
		for _, r := range m.Open(s, []string{t}, focus) {
			if r.Error != "" {
				log.Printf("mirror %s -> %s: %s", s.Name, t, r.Error)
			}
		}
	}
}

// sock is the daemon's effective socket, absolute (viewers run in the
// session's cwd).
func (m *Manager) sock() string {
	if m.cfg.Sock != "" {
		return m.cfg.Sock
	}
	return absSockPath()
}

func absSockPath() string {
	p := sockPath()
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// attachArgv is the resume command line. It always names the socket and the
// session ID, so a host's own AGENTPROXY_SOCK or AGENTPROXY_HOME cannot point
// it at another daemon or session.
func attachArgv(cmd, sock, id string) []string {
	return []string{cmd, "attach", "--sock", sock, id}
}

// viewerArgv is the command line of a mirror or open view (hc, Rex, herdr).
// --viewer marks it as a background view: it does not take the PTY size from
// the user's terminal until a person types in it.
func viewerArgv(cmd, sock, id string) []string {
	return []string{cmd, "attach", "--viewer", "--sock", sock, id}
}

// viewerCmd is the fleet-central binary a frontend server (hc, Rex) runs. Those
// servers have their own PATH, so prefer the absolute path of this binary.
func viewerCmd(self string) string {
	if self != "" {
		return self
	}
	return "fleet-central"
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

// runEnv runs a host CLI with extra environment (KEY=VALUE; "-KEY" removes
// KEY). out=true
// returns only stdout. With no extra environment it is runOut or runCmd.
// Tests replace it.
var runEnv = func(env []string, out bool, name string, args ...string) ([]byte, error) {
	if len(env) == 0 {
		if out {
			return runOut(name, args...)
		}
		return runCmd(name, args...)
	}
	cmd := exec.Command(name, args...)
	drop := map[string]bool{}
	for _, kv := range env {
		if strings.HasPrefix(kv, "-") {
			drop[kv[1:]] = true
		} else if k, _, ok := strings.Cut(kv, "="); ok {
			drop[k] = true // replaced below
		}
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !drop[k] {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	for _, kv := range env {
		if !strings.HasPrefix(kv, "-") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if out {
		return cmd.Output()
	}
	return cmd.CombinedOutput()
}

// ---------- hc (herdr-core) ----------

const hcLabel = "agentproxy.session"

// hcOpen starts a persistent herdr-core terminal that views the session, or
// finds the one that exists (by the agentproxy.session=<id> label). hc has
// no focus command, so an existing view gives "exists".
// herdrSpace, when set, adds the labels herdr.space=<herdrSpace> and
// herdr.tab=<session id>: the Herdr desktop app shows hc terminals with these
// labels, and an id it does not know becomes a new space or tab.
func hcOpen(bin, self, sock, herdrSpace string, info *SessionInfo) (string, error) {
	if bin == "" {
		bin = "hc"
	}
	hcMu.Lock()
	defer hcMu.Unlock()
	label := hcLabel + "=" + info.ID
	if out, err := runOut(bin, "ls", "--json", "--label", label); err == nil {
		var ls struct {
			Terminals []struct {
				State string `json:"state"`
			} `json:"terminals"`
		}
		if err := json.Unmarshal(out, &ls); err != nil {
			return "", fmt.Errorf("hc ls: bad JSON: %v", err)
		}
		for _, t := range ls.Terminals {
			if t.State == "live" {
				return "exists", nil
			}
		}
	} else {
		return "", fmt.Errorf("hc ls: %w", errDetail(err))
	}
	name := info.Name
	if hcLive(bin, name) {
		name = truncName(info.Name, 20) + "-" + info.ID
	}
	argv := viewerArgv(viewerCmd(self), sock, info.ID)
	run := func(name string) ([]byte, error) {
		args := []string{"run", "--bg", "--rm", "--no-parent", "--outlive-parent"}
		if info.Cwd != "" {
			args = append(args, "--cwd", info.Cwd)
		}
		args = append(args, "--name", name, "--label", label)
		if herdrSpace != "" {
			args = append(args, "--label", "herdr.space="+herdrSpace, "--label", "herdr.tab="+info.ID)
		}
		args = append(args, "--")
		return runCmd(bin, append(args, argv...)...)
	}
	out, err := run(name)
	if err != nil && hcNameTaken(out) {
		// another hc client won a race for the name
		out, err = run("ap-" + info.ID)
	}
	if err != nil {
		return "", fmt.Errorf("hc run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return "created", nil
}

// hcLive reports whether `hc get NAME` shows a live terminal.
func hcLive(bin, name string) bool {
	out, err := runOut(bin, "get", name, "--json")
	if err != nil {
		return false
	}
	var t struct {
		State string `json:"state"`
	}
	return json.Unmarshal(out, &t) == nil && t.State == "live"
}

func hcNameTaken(out []byte) bool {
	s := string(out)
	return strings.Contains(s, "name_taken") || strings.Contains(s, "already named")
}

func truncName(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// ---------- Rex ----------

const rexShellFlavor = "com.superlogical.terminal.shell"

func rexBlockLabel(id string) string { return "agentproxy:" + id }

// rexOpen opens a viewer for the session as a window in one Rex session
// (default label "agentproxy"), or finds the one that exists by its block
// label agentproxy:<id>.
//
//	rex ls --json                                       → session by label or full ID
//	rex window ls -s SID --json                         → block labeled agentproxy:<id>
//	rex api call -s SID com.superlogical.terminal.process {block_id, args:{}}
//	rex api call -s SID session.focus_block | block.close {block_id}
//	rex api call -s SID session.new_window {window_label, focus, layout}
//	rex api call session.create {label, initial_windows:[{window_label, layout}]}
func rexOpen(bin, session, self, sock string, info *SessionInfo, focus bool) (string, error) {
	if bin == "" {
		bin = "rex"
	}
	if session == "" {
		session = "agentproxy"
	}
	rexMu.Lock()
	defer rexMu.Unlock()
	out, err := runOut(bin, "ls", "--json")
	if err != nil {
		return "", fmt.Errorf("rex ls: %w", errDetail(err))
	}
	var ls struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return "", fmt.Errorf("rex ls: bad JSON: %v", err)
	}
	sid := ""
	for _, s := range ls.Sessions {
		if s.Label == session || s.ID == session { // label or full session ID
			sid = s.ID
			break
		}
	}
	layout := map[string]any{"block": map[string]any{
		"flavor": rexShellFlavor,
		"label":  rexBlockLabel(info.ID),
		"options": map[string]any{
			"command": viewerArgv(viewerCmd(self), sock, info.ID),
			"shell":   "none",
			"cwd":     info.Cwd,
		},
	}}
	if sid == "" {
		req, _ := json.Marshal(map[string]any{"label": session,
			"initial_windows": []any{map[string]any{"window_label": info.Name, "layout": layout}}})
		if out, err := runCmd(bin, "api", "call", "session.create", string(req)); err != nil {
			return "", fmt.Errorf("rex session.create: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return "created", nil
	}
	blocks, err := rexFindBlocks(bin, sid, rexBlockLabel(info.ID))
	if err != nil {
		return "", err
	}
	for _, b := range blocks {
		state, err := rexBlockState(bin, sid, b)
		if err != nil {
			return "", err
		}
		switch state {
		case "gone": // closed since the window list
		case "dead":
			req, _ := json.Marshal(map[string]any{"block_id": b})
			if out, err := runCmd(bin, "api", "call", "-s", sid, "block.close", string(req)); err != nil {
				log.Printf("rex block.close %s: %v: %s", b, err, out)
			}
		default: // live, or still starting
			if !focus {
				return "exists", nil
			}
			req, _ := json.Marshal(map[string]any{"block_id": b})
			if out, err := runCmd(bin, "api", "call", "-s", sid, "session.focus_block", string(req)); err != nil {
				return "", fmt.Errorf("rex session.focus_block: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return "focused", nil
		}
	}
	req, _ := json.Marshal(map[string]any{"window_label": info.Name, "focus": focus, "layout": layout})
	if out, err := runCmd(bin, "api", "call", "-s", sid, "session.new_window", string(req)); err != nil {
		return "", fmt.Errorf("rex session.new_window: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return "created", nil
}

// rexFindBlocks returns the IDs of the blocks with this label in a session.
func rexFindBlocks(bin, sid, label string) ([]string, error) {
	out, err := runOut(bin, "window", "ls", "-s", sid, "--json")
	if err != nil {
		return nil, fmt.Errorf("rex window ls: %w", errDetail(err))
	}
	var v struct {
		Windows []struct {
			Layers []struct {
				Blocks []struct {
					ID    string `json:"block_id"`
					Label string `json:"label"`
				} `json:"blocks"`
			} `json:"layers"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("rex window ls: bad JSON: %v", err)
	}
	var ids []string
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.Label == label {
					ids = append(ids, b.ID)
				}
			}
		}
	}
	return ids, nil
}

// rexBlockState classifies a terminal block from a good process reply:
// "live" (a running child), "dead" (no child but a last_exit) or "starting"
// (neither). A block Rex reports as not found is "gone". Any other probe
// failure is an error.
func rexBlockState(bin, sid, block string) (string, error) {
	req, _ := json.Marshal(map[string]any{"block_id": block, "args": map[string]any{}})
	out, err := runOut(bin, "api", "call", "-s", sid, "com.superlogical.terminal.process", string(req))
	if err != nil {
		err = errDetail(err)
		if msg := err.Error(); strings.Contains(msg, "block not found") || strings.Contains(msg, "code=not_found") {
			return "gone", nil
		}
		return "", fmt.Errorf("rex terminal.process %s: %w", block, err)
	}
	var p struct {
		Child    json.RawMessage `json:"child"`
		LastExit json.RawMessage `json:"last_exit"`
	}
	if t := bytes.TrimSpace(out); len(t) == 0 || t[0] != '{' {
		return "", fmt.Errorf("rex terminal.process %s: no reply object: %s", block, t)
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return "", fmt.Errorf("rex terminal.process %s: bad JSON: %v", block, err)
	}
	present := func(r json.RawMessage) bool { return len(r) > 0 && string(r) != "null" }
	switch {
	case present(p.Child):
		return "live", nil
	case present(p.LastExit):
		return "dead", nil
	}
	return "starting", nil
}

// ---------- herdr ----------

// herdrOpen creates a herdr tab whose root pane runs the viewer. herdr has
// no label lookup, so this is not idempotent.
//
//	herdr tab create --label NAME --cwd DIR [--focus|--no-focus]  → .result.root_pane.pane_id
//	herdr pane run <pane_id> "fleet-central attach --sock S ID"
//
// herdrSock, when set, is the caller's HERDR_SOCKET_PATH: both commands run
// with it, so the tab lands in the caller's herdr session.
func herdrOpen(bin, self, sock string, herdrSock *string, info *SessionInfo, focus bool) (string, error) {
	if bin == "" {
		bin = herdrBin()
	}
	herdrMu.Lock()
	defer herdrMu.Unlock()
	args := []string{"tab", "create", "--label", info.Name}
	if info.Cwd != "" {
		args = append(args, "--cwd", info.Cwd)
	}
	if focus {
		args = append(args, "--focus")
	} else {
		args = append(args, "--no-focus")
	}
	var env []string
	switch {
	case herdrSock == nil: // old client: the daemon's own environment
	case *herdrSock == "":
		env = []string{"-HERDR_SOCKET_PATH"} // caller has none: herdr's default
	default:
		env = []string{"HERDR_SOCKET_PATH=" + *herdrSock}
	}
	out, err := runEnv(env, true, bin, args...)
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", bin, strings.Join(args, " "), errDetail(err))
	}
	pane := findPaneID(out)
	if pane == "" {
		return "", fmt.Errorf("could not find pane_id in herdr output: %s", out)
	}
	if out, err := runEnv(env, false, bin, "pane", "run", pane, shellJoin(viewerArgv(attachCmdName(self), sock, info.ID))); err != nil {
		return "", fmt.Errorf("herdr pane run: %w: %s", err, out)
	}
	return "created", nil
}

func herdrBin() string {
	if b := os.Getenv("HERDR_BIN_PATH"); b != "" {
		return b
	}
	return "herdr"
}

// attachCmdName prefers the bare command name when fleet-central is on PATH, so
// herdr's resume command ("first word must be a plain command") works.
func attachCmdName(self string) string {
	if p, err := exec.LookPath("fleet-central"); err == nil && p != "" {
		return "fleet-central"
	}
	return viewerCmd(self)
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

func errDetail(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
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

func shellJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shellQuote(a)
	}
	return strings.Join(parts, " ")
}

// runTimeout runs a host CLI with a time limit. Tests replace it.
var runTimeout = func(d time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}
