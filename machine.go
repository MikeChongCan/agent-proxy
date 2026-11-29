package main

// Machines and --on HOST (docs/design/fleet-subcommands.md, section 3).
//
// A remote call is: ssh -o BatchMode=yes -o ConnectTimeout=10 TARGET
// <fleet-central> __exec, with the real argv as JSON on stdin. No shell
// quoting is needed, which matters most for Windows cmd.exe.
//
// Testing and special installs: the remote binary is, in this order, the
// machine's "bin" field, $AGENTPROXY_REMOTE_BIN, or "fleet-central". The
// machine's "env" field is set in the remote process before the command
// runs (for example AGENTPROXY_HOME and AGENTPROXY_LISTEN for a separate
// remote daemon). The path of the binary must have no spaces.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
)

// Machine is one entry of machines.json.
type Machine struct {
	Name string            `json:"name"`
	SSH  string            `json:"ssh"`
	OS   string            `json:"os,omitempty"`
	Bin  string            `json:"bin,omitempty"` // remote binary (default: fleet-central)
	Env  map[string]string `json:"env,omitempty"` // env set for remote commands
}

type machinesFile struct {
	Machines []Machine `json:"machines"`
}

var (
	machineNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	// a word that is safe in a remote command line and as an ssh target
	sshTargetRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:%+\[\]-]*$`)
)

func machinesPath() string { return filepath.Join(homeDir(), "machines.json") }

func loadMachines() ([]Machine, error) {
	b, err := os.ReadFile(machinesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f machinesFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", machinesPath(), err)
	}
	return f.Machines, nil
}

func saveMachines(ms []Machine) error {
	if err := os.MkdirAll(homeDir(), 0o700); err != nil {
		return err
	}
	if ms == nil {
		ms = []Machine{}
	}
	b, _ := json.MarshalIndent(machinesFile{Machines: ms}, "", "  ")
	return writeFileAtomic(machinesPath(), append(b, '\n'), 0o600)
}

// writeFileAtomic writes next to the target and renames, so a reader never
// sees half a file. The mode applies to the new file.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(name, mode)); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func findMachine(name string) (Machine, error) {
	ms, err := loadMachines()
	if err != nil {
		return Machine{}, err
	}
	for _, m := range ms {
		if m.Name == name {
			return m, nil
		}
	}
	return Machine{}, fmt.Errorf("no machine %q (see: fleet-central machine ls)", name)
}

// binOverride is the remote binary path set by the machine or by
// AGENTPROXY_REMOTE_BIN ("" = the default command on PATH).
func (m Machine) binOverride() string {
	if m.Bin != "" {
		return m.Bin
	}
	return os.Getenv("AGENTPROXY_REMOTE_BIN")
}

func remoteBin(m Machine) string {
	if b := m.binOverride(); b != "" {
		return b
	}
	return "fleet-central"
}

// checkedBin is remoteBin after a check: the path goes into a remote command
// line, so it must be a safe word for that machine's shell. It is checked
// before every ssh use.
func checkedBin(m Machine) (string, error) {
	b := remoteBin(m)
	if err := checkSafePath(m.OS, b); err != nil {
		src := "bin of machine " + m.Name
		if m.Bin == "" {
			src = "bin (from AGENTPROXY_REMOTE_BIN)"
		}
		return "", fmt.Errorf("unsafe %s %q: %v", src, b, err)
	}
	return b, nil
}

// A path that is safe in a remote command line: no whitespace, quotes or
// metacharacters, no leading dash. A backslash is allowed only for Windows: a
// POSIX shell eats it (/opt/acme\tools becomes /opt/acmetools).
var (
	safePosixPathRe   = regexp.MustCompile(`^[A-Za-z0-9_./:+@~][A-Za-z0-9_./:+@~-]*$`)
	safeWindowsPathRe = regexp.MustCompile(`^[A-Za-z0-9_./\\:+@~][A-Za-z0-9_./\\:+@~-]*$`)
)

// checkSafePath checks a path that goes into a command line on a machine with
// the given OS ("" = unknown, treated as POSIX).
func checkSafePath(osName, p string) error {
	if osName == "windows" {
		if safeWindowsPathRe.MatchString(p) {
			return nil
		}
		return errors.New("use letters, digits and _ . / \\ : + @ ~ - only (no spaces, quotes or shell characters, no leading -)")
	}
	if safePosixPathRe.MatchString(p) {
		return nil
	}
	if strings.Contains(p, `\`) {
		return errors.New(`a backslash is only allowed for a machine with os windows (a POSIX shell removes it); for a Windows machine without --os, pass --os windows`)
	}
	return errors.New("use letters, digits and _ . / : + @ ~ - only (no spaces, quotes or shell characters, no leading -)")
}

// errExit is an error that carries a process exit code. An empty message
// means the output was already written.
type errExit struct {
	Code int
	Msg  string
}

func (e errExit) Error() string { return e.Msg }

// ---------- ssh ----------

// runSSH runs `ssh TARGET args...` with BatchMode. With tty it uses -t and the
// caller's terminal (stdin/stdout/stderr are inherited and nothing is
// returned). Otherwise stdin is the given bytes and stdout/stderr are
// returned. code is the exit code of ssh (255 = ssh itself failed); err is set
// only when ssh could not be started. Tests replace it.
var runSSH = func(ctx context.Context, target string, tty bool, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	a := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	if tty {
		a = append(a, "-t")
	}
	a = append(a, target)
	a = append(a, args...)
	cmd := exec.CommandContext(ctx, "ssh", a...)
	var so, se bytes.Buffer
	if tty {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	} else {
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		cmd.Stdout, cmd.Stderr = &so, &se
	}
	err := cmd.Run()
	if err == nil {
		return so.Bytes(), se.Bytes(), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return so.Bytes(), se.Bytes(), ee.ExitCode(), nil
	}
	return nil, nil, -1, err
}

// execRequest is the JSON on stdin of __exec.
type execRequest struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env,omitempty"`
	// Stdin is base64 data that becomes the command's stdin (for __write-profiles).
	Stdin string `json:"stdin_b64,omitempty"`
}

// missingBinary reports that the remote CLI itself failed to launch: the
// remote shell said that bin (the command we ran) is not found. A failure
// inside __exec (a child program that is not installed, any other error) is
// not "missing": its output and exit code must pass through.
//
// Unix shells exit 127: "bash: BIN: command not found", "sh: 1: BIN: not
// found", "zsh:1: command not found: BIN", "bash: BIN: No such file or
// directory", fish "Unknown command: BIN".
//
// Windows, the shell prints the message with the name and nothing is on
// stdout: cmd.exe "'BIN' is not recognized as an internal or external
// command" (exit 9009, which ssh shows as 49; OpenSSH for Windows with a cmd
// default shell was seen to give 1), PowerShell "The term 'BIN' is not
// recognized as the name of a cmdlet" (exit 1).
func missingBinary(code int, stdout, stderr []byte, bin string) bool {
	if code == 0 || bin == "" {
		return false
	}
	q := regexp.QuoteMeta(bin)
	s := string(stderr)
	if code == 127 {
		unix := regexp.MustCompile(`(?m)(?:^|: )` + q + `: (?:command not found|not found|No such file or directory)\s*$|^[^\n]*command not found: ` + q + `\s*$|^(?:fish: )?Unknown command: ` + q + `\s*$`)
		if unix.MatchString(s) {
			return true
		}
	}
	if len(bytes.TrimSpace(stdout)) != 0 {
		return false
	}
	switch code {
	case 9009, 49, 1:
		if regexp.MustCompile(`'` + q + `' is not recognized as an internal or external command`).MatchString(s) {
			return true
		}
	}
	if code == 1 {
		return regexp.MustCompile(`The term '` + q + `' is not recognized as the name of a cmdlet`).MatchString(s)
	}
	return false
}

// missingBinErr: fleet-central is not installed (or not on PATH) on a machine.
type missingBinErr struct{ Machine string }

func (e *missingBinErr) Error() string {
	return fmt.Sprintf("fleet-central not found on %s: run fleet-central sync --on %s", e.Machine, e.Machine)
}

// sshExec runs argv on machine m through __exec. The returned error is for a
// transport failure (ssh failed, binary missing); a command that ran and
// failed gives its exit code.
func sshExec(ctx context.Context, m Machine, argv []string, stdin []byte) (stdout, stderr []byte, code int, err error) {
	if !sshTargetRe.MatchString(m.SSH) {
		return nil, nil, 0, fmt.Errorf("machine %s: bad ssh target %q", m.Name, m.SSH)
	}
	req := execRequest{Argv: argv, Env: m.Env}
	if stdin != nil {
		req.Stdin = base64.StdEncoding.EncodeToString(stdin)
	}
	bin, err := checkedBin(m)
	if err != nil {
		return nil, nil, 0, err
	}
	b, _ := json.Marshal(req)
	return sshRun(ctx, m, b, bin, "__exec")
}

// sshRun runs a remote command and maps transport failures to errors.
func sshRun(ctx context.Context, m Machine, stdin []byte, args ...string) (stdout, stderr []byte, code int, err error) {
	stdout, stderr, code, err = runSSH(ctx, m.SSH, false, stdin, args...)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("ssh %s: %w", m.Name, err)
	}
	if code == 255 {
		return stdout, stderr, code, fmt.Errorf("ssh %s: %s", m.Name, firstLine(stderr, "connection failed"))
	}
	if len(args) > 0 && missingBinary(code, stdout, stderr, args[0]) {
		return stdout, stderr, code, &missingBinErr{Machine: m.Name}
	}
	return stdout, stderr, code, nil
}

// tailText is the trimmed text on one line, cut to its last n bytes.
func tailText(b []byte, def string, n int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(string(b))), " ")
	if s == "" {
		return def
	}
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}

func firstLine(b []byte, def string) string {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return def
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return s
}

// ---------- --on ----------

// onValueFlags are the flags that take a value, for the commands where the
// place of --on matters (a value is never read as a flag).
var onValueFlags = map[string][]string{
	"run":   {"name", "cwd", "mirror", "origin", "profile", "account", "env"},
	"spawn": {"name", "cwd", "mirror", "origin", "profile", "account", "env"},
	"send":  {"keys"},
}

// extractOn removes --on NAME (also -on NAME and --on=NAME) from args.
//
// It reads --on only where it is a flag of fleet-central: for run and spawn
// only before the child command (the executable and everything after it, or
// after "--", belongs to the child); for send only before the text (after
// NAME). It never reads past "--". Other commands have no free text, so --on
// may be anywhere before "--".
func extractOn(cmd string, args []string) (host string, rest []string, err error) {
	takesValue := map[string]bool{}
	for _, f := range onValueFlags[cmd] {
		takesValue[f] = true
	}
	freePositionals := -1 // positionals that may precede the child command or text
	switch cmd {
	case "run", "spawn":
		freePositionals = 0
	case "send":
		freePositionals = 1
	}
	npos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name := strings.TrimLeft(a, "-")
		if strings.HasPrefix(a, "-") && (name == "on" || strings.HasPrefix(name, "on=")) && len(a)-len(name) <= 2 {
			if v, ok := strings.CutPrefix(name, "on="); ok {
				host = v
			} else if i+1 < len(args) {
				i++
				host = args[i]
			} else {
				return "", nil, errors.New("--on needs a machine name")
			}
			if host == "" {
				return "", nil, errors.New("--on needs a machine name")
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			rest = append(rest, a)
			if !strings.Contains(name, "=") && takesValue[name] && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if freePositionals >= 0 && npos >= freePositionals {
			// the child command or the text starts here: not ours
			rest = append(rest, args[i:]...)
			break
		}
		npos++
		rest = append(rest, a)
	}
	return host, rest, nil
}

func firstPositional(args []string) string {
	for _, a := range args {
		if a == "--" {
			return ""
		}
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// onAllowed says if `fleet-central <cmd> <args>` may run with --on.
func onAllowed(cmd string, args []string) bool {
	switch cmd {
	case "spawn", "ls", "list", "send", "text", "wait", "kill", "rm", "open", "version", "--version":
		return true
	case "profile":
		return firstPositional(args) == "ls"
	case "account":
		p := firstPositional(args)
		return p == "ls" || p == "pick"
	}
	return false
}

var attachTargetRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// runOn runs a command on a machine and passes stdout, stderr and the exit
// code through.
func runOn(host, cmd string, args []string) error {
	m, err := findMachine(host)
	if err != nil {
		return err
	}
	if cmd == "attach" {
		return attachOn(m, args)
	}
	if !onAllowed(cmd, args) {
		return fmt.Errorf("--on does not work with %q (it works with: spawn ls send text wait kill rm open profile ls account ls|pick version attach)", strings.TrimSpace(cmd+" "+firstPositional(args)))
	}
	so, se, code, err := sshExec(context.Background(), m, append([]string{cmd}, args...), nil)
	if err != nil {
		return err
	}
	outW.Write(so)
	errW.Write(se)
	if code != 0 {
		return errExit{Code: code}
	}
	return nil
}

// attachArgvOn is the ssh remote command for `attach --on`. Names are
// [a-z0-9_-] and IDs are hex, so they are safe to pass as words.
func attachArgvOn(m Machine, args []string) ([]string, error) {
	passive := false
	var target string
	for _, a := range args {
		switch {
		case a == "--passive" || a == "-passive":
			passive = true
		case strings.HasPrefix(a, "-"):
			return nil, fmt.Errorf("attach --on: unsupported flag %s", a)
		case target != "":
			return nil, errors.New("usage: fleet-central attach --on MACHINE NAME|ID")
		default:
			target = a
		}
	}
	if !attachTargetRe.MatchString(target) {
		return nil, errors.New("usage: fleet-central attach --on MACHINE NAME|ID")
	}
	bin, err := checkedBin(m)
	if err != nil {
		return nil, err
	}
	argv := []string{bin, "attach"}
	if passive {
		argv = append(argv, "--passive")
	}
	return append(argv, target), nil
}

func attachOn(m Machine, args []string) error {
	if !sshTargetRe.MatchString(m.SSH) {
		return fmt.Errorf("machine %s: bad ssh target %q", m.Name, m.SSH)
	}
	argv, err := attachArgvOn(m, args)
	if err != nil {
		return err
	}
	_, _, code, err := runSSH(context.Background(), m.SSH, true, nil, argv...)
	if err != nil {
		return fmt.Errorf("ssh %s: %w", m.Name, err)
	}
	if code != 0 {
		return errExit{Code: code}
	}
	return nil
}

// ---------- __exec and __write-profiles (hidden) ----------

// stdinR is the stdin of the running command. __exec replaces it with the
// request's stdin_b64.
var stdinR io.Reader = os.Stdin

func parseExecRequest(b []byte) (execRequest, error) {
	var req execRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return req, fmt.Errorf("__exec: bad request: %w", err)
	}
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return req, errors.New("__exec: empty argv")
	}
	if strings.HasPrefix(req.Argv[0], "__exec") {
		return req, errors.New("__exec: cannot run __exec")
	}
	return req, nil
}

// execDispatch runs the argv of __exec. A variable (set in init, because
// dispatch reaches cmdExec) so tests can record the argv.
var execDispatch func(cmd string, args []string) error

func init() { execDispatch = dispatch }

// cmdExec runs the argv of a request read from r in this process.
func cmdExec(r io.Reader) error {
	b, err := io.ReadAll(io.LimitReader(r, 8<<20))
	if err != nil {
		return err
	}
	req, err := parseExecRequest(b)
	if err != nil {
		return err
	}
	for k, v := range req.Env {
		if k == "" || strings.Contains(k, "=") {
			return fmt.Errorf("__exec: bad env name %q", k)
		}
		os.Setenv(k, v)
	}
	if req.Stdin != "" {
		data, err := base64.StdEncoding.DecodeString(req.Stdin)
		if err != nil {
			return fmt.Errorf("__exec: stdin_b64: %w", err)
		}
		stdinR = bytes.NewReader(data)
	} else {
		stdinR = bytes.NewReader(nil)
	}
	return execDispatch(req.Argv[0], req.Argv[1:])
}

// cmdWriteProfiles stores profiles.json from stdin (mode 0600). It checks the
// file first, so a bad copy never replaces a good file.
func cmdWriteProfiles() error {
	b, err := io.ReadAll(io.LimitReader(stdinR, 1<<20))
	if err != nil {
		return err
	}
	if _, err := parseProfiles(b); err != nil {
		return err
	}
	if err := os.MkdirAll(homeDir(), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(profilesPath(), b, 0o600)
}

// ---------- machine command ----------

func cmdMachine(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: fleet-central machine add NAME [--ssh TARGET] [--os darwin|linux|windows] | machine ls [--json] | machine rm NAME")
	}
	sub := args[0]
	switch sub {
	case "add":
		return machineAdd(args[1:])
	case "ls", "list":
		return machineLs(args[1:])
	case "rm":
		if len(args) != 2 {
			return errors.New("usage: fleet-central machine rm NAME")
		}
		ms, err := loadMachines()
		if err != nil {
			return err
		}
		var keep []Machine
		found := false
		for _, m := range ms {
			if m.Name == args[1] {
				found = true
				continue
			}
			keep = append(keep, m)
		}
		if !found {
			return fmt.Errorf("no machine %q", args[1])
		}
		return saveMachines(keep)
	}
	return fmt.Errorf("unknown machine command %q (use add, ls or rm)", sub)
}

func validOS(s string) bool { return s == "darwin" || s == "linux" || s == "windows" }

func machineAdd(args []string) error {
	fl, pos := splitFlags(args, nil)
	fs := flag.NewFlagSet("machine add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	target := fs.String("ssh", "", "ssh target (default: NAME)")
	osName := fs.String("os", "", "darwin|linux|windows (default: detect)")
	bin := fs.String("bin", "", "path of fleet-central on the machine (default: fleet-central on PATH)")
	var env multiFlag
	fs.Var(&env, "env", "KEY=VALUE set in remote commands (repeatable)")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: fleet-central machine add NAME [--ssh TARGET] [--os darwin|linux|windows]")
	}
	m := Machine{Name: pos[0], SSH: *target, OS: *osName, Bin: *bin, Env: env.m()}
	if !machineNameRe.MatchString(m.Name) {
		return fmt.Errorf("invalid machine name %q: use letters, digits, - _ .", m.Name)
	}
	if m.SSH == "" {
		m.SSH = m.Name
	}
	if !sshTargetRe.MatchString(m.SSH) {
		return fmt.Errorf("invalid ssh target %q", m.SSH)
	}
	if m.Bin != "" {
		if err := checkSafePath(m.OS, m.Bin); err != nil {
			return fmt.Errorf("invalid --bin %q: %v", m.Bin, err)
		}
	}
	if m.OS != "" && !validOS(m.OS) {
		return fmt.Errorf("invalid --os %q: use darwin, linux or windows", m.OS)
	}
	if m.OS == "" {
		v, err := detectRemote(context.Background(), m)
		if err != nil {
			return fmt.Errorf("cannot detect the OS of %s (%v): pass --os darwin|linux|windows", m.Name, err)
		}
		m.OS = v.OS
	}
	ms, err := loadMachines()
	if err != nil {
		return err
	}
	replaced := false
	for i := range ms {
		if ms[i].Name == m.Name {
			ms[i], replaced = m, true
		}
	}
	if !replaced {
		ms = append(ms, m)
	}
	if err := saveMachines(ms); err != nil {
		return err
	}
	fmt.Fprintf(outW, "machine %s: ssh %s, os %s\n", m.Name, m.SSH, m.OS)
	return nil
}

func machineLs(args []string) error {
	fl, _ := splitFlags(args, map[string]bool{"json": true})
	fs := flag.NewFlagSet("machine ls", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	ms, err := loadMachines()
	if err != nil {
		return err
	}
	if *asJSON {
		if ms == nil {
			ms = []Machine{}
		}
		return printJSON(ms)
	}
	tw := tabwriter.NewWriter(outW, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSSH\tOS\tBIN")
	for _, m := range ms {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m.Name, m.SSH, m.OS, remoteBin(m))
	}
	return tw.Flush()
}

// RemoteVersion is the output of `version --json`.
type RemoteVersion struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	// Daemon is the version of the running daemon on that machine ("" if none).
	// The binary on disk can be new while the daemon still runs the old one.
	Daemon string `json:"daemon"`
	// DaemonError is set when the daemon probe failed (timeout, bad answer):
	// that is not the same as "no daemon running".
	DaemonError string `json:"daemon_error,omitempty"`
}

// detectRemote reads the version of the binary on a machine and, for a machine
// with an env, the state of the daemon behind that env.
//
// The binary is always called directly (plain `version --json`, or plain
// `version` for a build that fails on the flag): an old binary has no __exec
// and must still be seen, so that sync can update it. Only then, for a machine
// with an env, the daemon is probed through __exec, which sets that env first:
// the daemon that spawns use is the one that must be probed. A binary without
// __exec leaves the daemon state unknown (DaemonError says so).
func detectRemote(ctx context.Context, m Machine) (RemoteVersion, error) {
	if !sshTargetRe.MatchString(m.SSH) {
		return RemoteVersion{}, fmt.Errorf("bad ssh target %q", m.SSH)
	}
	bin, err := checkedBin(m)
	if err != nil {
		return RemoteVersion{}, err
	}
	so, se, code, err := sshRun(ctx, m, nil, bin, "version", "--json")
	if err == nil && code != 0 {
		// a very old build may refuse the flag: ask for the plain text
		so, se, code, err = sshRun(ctx, m, nil, bin, "version")
	}
	if err != nil {
		return RemoteVersion{}, err
	}
	if code != 0 {
		return RemoteVersion{}, fmt.Errorf("exit %d: %s", code, firstLine(se, "no output"))
	}
	var v RemoteVersion
	if json.Unmarshal(bytes.TrimSpace(so), &v) != nil || v.Version == "" {
		// an older build prints the bare version and no OS
		v = RemoteVersion{Version: strings.TrimSpace(string(so))}
		if v.Version == "" {
			return v, errors.New("empty version output")
		}
		if m.OS == "" {
			return v, errors.New("the remote build has no `version --json`")
		}
		v.OS = m.OS
	}
	if len(m.Env) > 0 {
		probeDaemonThroughExec(ctx, m, &v)
	}
	return v, nil
}

// probeDaemonThroughExec sets the daemon fields of v from `version --json` run
// through __exec with the machine's env.
func probeDaemonThroughExec(ctx context.Context, m Machine, v *RemoteVersion) {
	v.Daemon, v.DaemonError = "", ""
	so, se, code, err := sshExec(ctx, m, []string{"version", "--json"}, nil)
	switch {
	case err != nil:
		v.DaemonError = err.Error()
	case code == 2:
		v.DaemonError = "unknown: this binary has no __exec (old version)"
	case code != 0:
		v.DaemonError = fmt.Sprintf("exit %d: %s", code, firstLine(se, "no output"))
	default:
		var r RemoteVersion
		if json.Unmarshal(bytes.TrimSpace(so), &r) != nil || r.Version == "" {
			v.DaemonError = "bad version output through __exec"
		} else {
			v.Daemon, v.DaemonError = r.Daemon, r.DaemonError
		}
	}
}
