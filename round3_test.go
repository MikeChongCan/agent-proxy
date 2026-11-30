package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Round 3, S2: a v0.4.0 binary has `version` and no __exec (exit 2). A machine
// with env must still be updated: the binary version is read directly first.
func TestSyncUpdatesOldBinaryWithoutExecOnMachineWithEnv(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	env := map[string]string{"AGENTPROXY_HOME": "/srv/fc2", "AGENTPROXY_SOCK": "/srv/fc2/s.sock"}
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux", Env: env}})
	installed := false
	fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 { // the installer
			installed = true
			return sshReply{}
		}
		isExec := len(c.args) == 2 && c.args[1] == "__exec"
		if !installed { // v0.4.0: bare version text, __exec is an unknown command
			if isExec {
				return sshReply{err: "fleet-central 0.4.0 — usage...\n", code: 2}
			}
			return sshReply{out: "v0.4.0\n"}
		}
		if isExec {
			return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":"v1.2.3"}`}
		}
		return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":""}`}
	})
	out, _ := capture(t)

	// --check: drift, not unreachable
	err := cmdSync([]string{"--check"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 1 || !strings.Contains(out.String(), "pika: drift v0.4.0") || strings.Contains(out.String(), "unreachable") {
		t.Fatalf("--check: %v\n%s", err, out.String())
	}
	if installed {
		t.Fatal("--check installed something")
	}
	// sync: the installer runs and the machine is updated
	out.b.Reset()
	if err := cmdSync(nil); err != nil {
		t.Fatalf("sync: %v\n%s", err, out.String())
	}
	if !installed || !strings.Contains(out.String(), "pika: updated v0.4.0 -> v1.2.3") {
		t.Errorf("installed=%v\n%s", installed, out.String())
	}
}

// With a current binary, the daemon is probed through __exec with the env, and
// an unsupported __exec is a failed probe (drift), never "no daemon".
func TestDetectRemoteProbesDaemonThroughExecOnlyAfterDirectVersion(t *testing.T) {
	setHome(t)
	m := Machine{Name: "pika", SSH: "pika", OS: "linux", Env: map[string]string{"AGENTPROXY_SOCK": "/s"}}
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 2 && c.args[1] == "__exec" {
			return sshReply{err: "usage\n", code: 2}
		}
		return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":""}`}
	})
	v, err := detectRemote(context.Background(), m)
	if err != nil || v.Version != "v1.2.3" || v.DaemonError == "" {
		t.Errorf("v=%+v err=%v", v, err)
	}
	if calls := ssh.all(); len(calls) != 2 || len(calls[0].args) != 3 || calls[1].args[1] != "__exec" {
		t.Errorf("calls: %+v", calls)
	}
}

// Round 3, S2: a health body that is cut off or stalls is a failed probe, even
// when the part that arrived is a complete JSON object.
func TestProbeDaemonReportsBodyReadError(t *testing.T) {
	setHome(t)
	old := daemonProbeTimeout
	daemonProbeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { daemonProbeTimeout = old })
	done := make(chan struct{})
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"version":"v9.9.9"}`)) // chunked: a complete object, no end
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(func() { close(done) })
	ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	defer cancel()
	v, err := probeDaemon(ctx)
	if err == nil || v != "" {
		t.Errorf("a stalled body must be a failed probe: v=%q err=%v", v, err)
	}
}

// Round 3, S5: the folder of C:\fleet-central.exe is the drive root C:\, not
// C: (which PowerShell reads as the current folder of drive C).
func TestBinDirKeepsRoots(t *testing.T) {
	for in, want := range map[string]string{
		`C:\fleet-central.exe`:               `C:\`,
		`c:/fleet-central.exe`:               `c:/`,
		`C:\tools\fleet-central.exe`:         `C:\tools`,
		`\\server\share\fleet-central.exe`:   `\\server\share\`,
		`\\server\share\a\fleet-central.exe`: `\\server\share\a`,
		`/fleet-central`:                     `/`,
		`/opt/fc/fleet-central`:              `/opt/fc`,
		`fleet-central`:                      ``,
	} {
		if got := binDir(in); got != want {
			t.Errorf("binDir(%q) = %q, want %q", in, got, want)
		}
	}
	cmdline := installerCmdFor(t, Machine{Name: "win", SSH: "win", OS: "windows", Bin: `C:\fleet-central.exe`})
	if s := decodeEncodedCommand(t, cmdline); !strings.Contains(s, `$env:AGENTPROXY_INSTALL_DIR='C:\';`) {
		t.Errorf("script:\n%s", s)
	}
}
