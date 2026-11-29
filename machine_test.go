package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type sshCall struct {
	target string
	tty    bool
	stdin  []byte
	args   []string
}

type sshReply struct {
	out, err string
	code     int
}

type fakeSSHHost struct {
	mu    sync.Mutex
	calls []sshCall
}

func (f *fakeSSHHost) all() []sshCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sshCall(nil), f.calls...)
}

// fakeSSH replaces runSSH: no test ever starts a real ssh.
func fakeSSH(t *testing.T, h func(c sshCall) sshReply) *fakeSSHHost {
	t.Helper()
	f := &fakeSSHHost{}
	old := runSSH
	runSSH = func(ctx context.Context, target string, tty bool, stdin []byte, args ...string) ([]byte, []byte, int, error) {
		c := sshCall{target: target, tty: tty, stdin: stdin, args: args}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		f.mu.Unlock()
		r := h(c)
		return []byte(r.out), []byte(r.err), r.code, nil
	}
	t.Cleanup(func() { runSSH = old })
	return f
}

// execOf decodes the __exec request in the stdin of a call.
func execOf(t *testing.T, c sshCall) execRequest {
	t.Helper()
	var req execRequest
	if err := json.Unmarshal(c.stdin, &req); err != nil {
		t.Fatalf("stdin is not an __exec request: %v: %s", err, c.stdin)
	}
	return req
}

func TestMachineAddLsRm(t *testing.T) {
	setHome(t)
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		return sshReply{out: `{"version":"v1.0.0","os":"linux","arch":"amd64"}`}
	})
	out, _ := capture(t)
	// explicit --os: no ssh call
	if err := cmdMachine([]string{"add", "win", "--ssh", "mike-win-laptop", "--os", "windows"}); err != nil {
		t.Fatal(err)
	}
	if len(ssh.all()) != 0 {
		t.Errorf("ssh called with --os given: %v", ssh.all())
	}
	// no --os: detected once with `ssh TARGET fleet-central version --json`; --ssh defaults to NAME
	if err := cmdMachine([]string{"add", "pika"}); err != nil {
		t.Fatal(err)
	}
	calls := ssh.all()
	if len(calls) != 1 || calls[0].target != "pika" || !reflect.DeepEqual(calls[0].args, []string{"fleet-central", "version", "--json"}) || calls[0].tty {
		t.Errorf("detect call: %+v", calls)
	}
	ms, err := loadMachines()
	if err != nil || len(ms) != 2 {
		t.Fatalf("machines: %v %v", ms, err)
	}
	if !reflect.DeepEqual(ms[0], Machine{Name: "win", SSH: "mike-win-laptop", OS: "windows"}) || !reflect.DeepEqual(ms[1], Machine{Name: "pika", SSH: "pika", OS: "linux"}) {
		t.Errorf("machines: %+v", ms)
	}
	// the file has the documented shape and is private
	b := readFileT(t, machinesPath())
	var raw struct {
		Machines []map[string]any `json:"machines"`
	}
	if err := json.Unmarshal(b, &raw); err != nil || raw.Machines[0]["name"] != "win" || raw.Machines[0]["ssh"] != "mike-win-laptop" || raw.Machines[0]["os"] != "windows" {
		t.Errorf("file: %s", b)
	}
	assertPrivate(t, machinesPath())

	out.b.Reset()
	if err := cmdMachine([]string{"ls"}); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"NAME", "win", "mike-win-laptop", "windows", "pika", "linux"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("machine ls lacks %q:\n%s", w, out.String())
		}
	}
	out.b.Reset()
	if err := cmdMachine([]string{"ls", "--json"}); err != nil {
		t.Fatal(err)
	}
	var js []Machine
	if json.Unmarshal([]byte(out.String()), &js) != nil || len(js) != 2 {
		t.Errorf("machine ls --json: %s", out.String())
	}

	if err := cmdMachine([]string{"rm", "win"}); err != nil {
		t.Fatal(err)
	}
	if ms, _ := loadMachines(); len(ms) != 1 || ms[0].Name != "pika" {
		t.Errorf("after rm: %+v", ms)
	}
	if err := cmdMachine([]string{"rm", "win"}); err == nil {
		t.Error("rm of an unknown machine must fail")
	}
	// bad input
	for _, args := range [][]string{
		{"add", "x", "--os", "beos"},
		{"add", "x", "--ssh", "-oProxyCommand=evil", "--os", "linux"},
		{"add", "bad name", "--os", "linux"},
		{"add"},
	} {
		if err := cmdMachine(args); err == nil {
			t.Errorf("%v: expected an error", args)
		}
	}
}

func TestMachineAddDetectFailureNamesOSFlag(t *testing.T) {
	setHome(t)
	fakeSSH(t, func(sshCall) sshReply {
		return sshReply{err: "sh: fleet-central: command not found", code: 127}
	})
	err := cmdMachine([]string{"add", "pika"})
	if err == nil || !strings.Contains(err.Error(), "--os") {
		t.Fatalf("err = %v", err)
	}
	if ms, _ := loadMachines(); len(ms) != 0 {
		t.Error("a failed add must not write the machine")
	}
}

// A remote __exec: argv goes as JSON on stdin; nothing is quoted.
func TestExecRoundTripArgvSurvives(t *testing.T) {
	setHome(t)
	if err := saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "darwin", Env: map[string]string{"AGENTPROXY_HOME": "/tmp/remote-home"}}}); err != nil {
		t.Fatal(err)
	}
	var gotArgv []string
	var gotHome string
	old := execDispatch
	execDispatch = func(cmd string, args []string) error {
		gotArgv = append([]string{cmd}, args...)
		gotHome = getenvT("AGENTPROXY_HOME")
		outW.Write([]byte("remote says hi\n"))
		errW.Write([]byte("remote warning\n"))
		return nil
	}
	t.Cleanup(func() { execDispatch = old })

	// the remote side: what `fleet-central __exec` does with its stdin
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		var so, se syncBuf
		oo, oe := outW, errW
		outW, errW = &so, &se
		defer func() { outW, errW = oo, oe }()
		err := cmdExec(bytes.NewReader(c.stdin))
		code := 0
		if err != nil {
			code = 1
		}
		return sshReply{out: so.String(), err: se.String(), code: code}
	})
	out, errb := capture(t)

	argv := []string{"send", `my "quoted" session`, "--submit", `it's $HOME && echo "hi" \ ; | ` + "`id`", "ünï\ncode"}
	if err := runOn("pika", argv[0], argv[1:]); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotArgv, argv) {
		t.Errorf("argv changed on the way:\n got %q\nwant %q", gotArgv, argv)
	}
	if gotHome != "/tmp/remote-home" {
		t.Errorf("the machine env is not set for the remote command: %q", gotHome)
	}
	if out.String() != "remote says hi\n" || errb.String() != "remote warning\n" {
		t.Errorf("stdout/stderr must pass through: %q %q", out.String(), errb.String())
	}
	calls := ssh.all()
	if len(calls) != 1 || calls[0].target != "pika" || calls[0].tty || !reflect.DeepEqual(calls[0].args, []string{"fleet-central", "__exec"}) {
		t.Fatalf("ssh call: %+v", calls)
	}
	// the argv is only in stdin, never in the ssh command line
	for _, a := range calls[0].args {
		if strings.Contains(a, "quoted") {
			t.Errorf("argv leaked into the ssh command line: %v", calls[0].args)
		}
	}
	if r := execOf(t, calls[0]); !reflect.DeepEqual(r.Argv, argv) {
		t.Errorf("request argv: %q", r.Argv)
	}
}

func TestExecExitCodePassesThrough(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}})
	fakeSSH(t, func(sshCall) sshReply { return sshReply{out: "partial\n", err: "boom\n", code: 7} })
	out, errb := capture(t)
	err := runOn("pika", "wait", []string{"x"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 7 || ee.Msg != "" {
		t.Fatalf("err = %#v", err)
	}
	if out.String() != "partial\n" || errb.String() != "boom\n" {
		t.Errorf("output: %q %q", out.String(), errb.String())
	}
	// and __exec itself returns the exit code of the command it ran
	old := execDispatch
	execDispatch = func(string, []string) error { return errExit{Code: 9} }
	defer func() { execDispatch = old }()
	err = cmdExec(strings.NewReader(`{"argv":["ls"]}`))
	if !errors.As(err, &ee) || ee.Code != 9 {
		t.Errorf("__exec err = %#v", err)
	}
}

func TestExecRejectsBadRequests(t *testing.T) {
	for _, in := range []string{``, `{}`, `{"argv":[]}`, `{"argv":[""]}`, `not json`, `{"argv":["__exec"]}`} {
		if err := cmdExec(strings.NewReader(in)); err == nil {
			t.Errorf("%q: expected an error", in)
		}
	}
	if err := cmdExec(strings.NewReader(`{"argv":["ls"],"env":{"A=B":"x"}}`)); err == nil {
		t.Error("a bad env name must fail")
	}
}

func TestMissingBinaryMessage(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}, {Name: "win", SSH: "mike-win-laptop", OS: "windows"}})
	for name, r := range map[string]sshReply{
		"unix sh":     {err: "sh: fleet-central: command not found", code: 127},
		"windows cmd": {err: "'fleet-central' is not recognized as an internal or external command,\r\noperable program or batch file.\r\n", code: 1},
	} {
		fakeSSH(t, func(sshCall) sshReply { return r })
		host := "pika"
		if name == "windows cmd" {
			host = "win"
		}
		err := runOn(host, "ls", nil)
		want := "fleet-central not found on " + host + ": run fleet-central sync --on " + host
		if err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	// a command that ran and failed is not "missing"
	fakeSSH(t, func(sshCall) sshReply { return sshReply{err: "fleet-central: no session \"x\" not found", code: 1} })
	capture(t)
	var ee errExit
	if err := runOn("pika", "text", []string{"x"}); !errors.As(err, &ee) || ee.Code != 1 {
		t.Errorf("err = %v", err)
	}
	// ssh itself failing (255) names the machine and ssh's message
	fakeSSH(t, func(sshCall) sshReply {
		return sshReply{err: "ssh: connect to host pika port 22: Operation timed out\n", code: 255}
	})
	if err := runOn("pika", "ls", nil); err == nil || !strings.Contains(err.Error(), "ssh pika: ssh: connect to host") {
		t.Errorf("err = %v", err)
	}
}

func TestRemoteBinOverride(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "a", SSH: "a"}, {Name: "b", SSH: "b", OS: "windows", Bin: `C:\tmp\fc\fleet-central.exe`}})
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{} })
	capture(t)
	t.Setenv("AGENTPROXY_REMOTE_BIN", "/opt/fc/fleet-central")
	runOn("a", "ls", nil)
	runOn("b", "ls", nil)
	c := ssh.all()
	if c[0].args[0] != "/opt/fc/fleet-central" || c[1].args[0] != `C:\tmp\fc\fleet-central.exe` {
		t.Errorf("bin: %v / %v", c[0].args, c[1].args)
	}
}

func TestExtractOnAndAllowed(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		host string
		rest []string
	}{
		{[]string{"x", "--on", "pika", "--lines", "5"}, "pika", []string{"x", "--lines", "5"}},
		{[]string{"--on=win", "x"}, "win", []string{"x"}},
		{[]string{"-on", "w", "x"}, "w", []string{"x"}},
		{[]string{"--profile", "p", "--", "cmd", "--on", "no"}, "", []string{"--profile", "p", "--", "cmd", "--on", "no"}},
		{[]string{"--on", "m", "--", "--on", "no"}, "m", []string{"--", "--on", "no"}},
		{[]string{"a", "b"}, "", []string{"a", "b"}},
	} {
		host, rest, err := extractOn("text", tc.in)
		if err != nil || host != tc.host || !reflect.DeepEqual(rest, tc.rest) {
			t.Errorf("extractOn(%q) = %q %q %v", tc.in, host, rest, err)
		}
	}
	if _, _, err := extractOn("ls", []string{"ls", "--on"}); err == nil {
		t.Error("--on without a name must fail")
	}
	for _, ok := range [][]string{{"spawn"}, {"ls"}, {"send"}, {"text"}, {"wait"}, {"kill"}, {"rm"}, {"open"}, {"version"},
		{"profile", "ls"}, {"profile", "--json", "ls"}, {"account", "ls"}, {"account", "pick"}} {
		if !onAllowed(ok[0], ok[1:]) {
			t.Errorf("%v must be allowed with --on", ok)
		}
	}
	for _, no := range [][]string{{"run"}, {"serve"}, {"carry"}, {"profile", "show"}, {"profile"}, {"account"}, {"machine", "ls"}, {"status"}, {"__exec"}, {"token"}} {
		if onAllowed(no[0], no[1:]) {
			t.Errorf("%v must not be allowed with --on", no)
		}
	}
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}})
	if err := dispatch("run", []string{"--on", "pika", "--", "sh"}); err == nil || !strings.Contains(err.Error(), "--on does not work") {
		t.Errorf("run --on: %v", err)
	}
	if err := dispatch("ls", []string{"--on", "nope"}); err == nil || !strings.Contains(err.Error(), "no machine") {
		t.Errorf("unknown machine: %v", err)
	}
}

func TestAttachOnUsesSSHWithTTY(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}})
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{} })
	if err := runOn("pika", "attach", []string{"rev"}); err != nil {
		t.Fatal(err)
	}
	if err := runOn("pika", "attach", []string{"--passive", "s0123456789"}); err != nil {
		t.Fatal(err)
	}
	c := ssh.all()
	if !c[0].tty || c[0].target != "pika" || !reflect.DeepEqual(c[0].args, []string{"fleet-central", "attach", "rev"}) || c[0].stdin != nil {
		t.Errorf("attach call: %+v", c[0])
	}
	if !reflect.DeepEqual(c[1].args, []string{"fleet-central", "attach", "--passive", "s0123456789"}) {
		t.Errorf("passive: %+v", c[1])
	}
	// only safe words go to the remote command line
	for _, bad := range []string{"a b", "x;rm", "$(id)", "", "-x"} {
		if err := runOn("pika", "attach", []string{bad}); err == nil {
			t.Errorf("attach %q must fail", bad)
		}
	}
	if len(ssh.all()) != 2 {
		t.Error("a bad name must not reach ssh")
	}
}

func TestWriteProfilesCommand(t *testing.T) {
	agentHome, _ := setHome(t)
	_ = agentHome
	body := `{"profiles":{"p":{"cmd":["x"]}}}`
	old := stdinR
	t.Cleanup(func() { stdinR = old })
	stdinR = strings.NewReader(`{"profiles":`)
	if err := cmdWriteProfiles(); err == nil {
		t.Error("an invalid file must be refused")
	}
	if fileExists(profilesPath()) {
		t.Error("an invalid file must not be written")
	}
	// through __exec: the payload travels as stdin_b64
	req, _ := json.Marshal(execRequest{Argv: []string{"__write-profiles"}, Stdin: base64.StdEncoding.EncodeToString([]byte(body))})
	if err := cmdExec(bytes.NewReader(req)); err != nil {
		t.Fatal(err)
	}
	if string(readFileT(t, profilesPath())) != body {
		t.Error("profiles.json differs")
	}
	assertPrivate(t, profilesPath())
}
