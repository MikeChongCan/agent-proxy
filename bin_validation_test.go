package main

import (
	"context"
	"strings"
	"testing"
)

var badBins = []string{
	"/opt/my bin/fc", "fc;id", "$(id)", "`id`", "-x", `a"b`, "a'b", "a|b", "a&b", "a>b", "a<b",
	"a*", "a?", "a!", "a^", "a%PATH%", "a{b}", "a\nb", "a\tb", "a(b)", "", " fc",
}

// S8, G5: the bin path is put in a remote shell command line.
func TestMachineAddRejectsUnsafeBin(t *testing.T) {
	setHome(t)
	fakeSSH(t, func(sshCall) sshReply { t.Error("ssh was called"); return sshReply{} })
	capture(t)
	for _, bad := range badBins[:len(badBins)-2] { // "" means no --bin; " fc" is below
		err := cmdMachine([]string{"add", "m", "--os", "linux", "--bin", bad})
		if err == nil || !strings.Contains(err.Error(), "bin") {
			t.Errorf("--bin %q: err = %v", bad, err)
		}
	}
	if err := cmdMachine([]string{"add", "m", "--os", "linux", "--bin", " fc"}); err == nil {
		t.Error("--bin ' fc' must be refused")
	}
	for _, ok := range []string{"/usr/local/bin/fleet-central", `C:\tools\fleet-central.exe`, "~/bin/fc", "fleet-central", "/opt/fc-1.2/bin/fc_x"} {
		if err := cmdMachine([]string{"add", "m", "--os", "linux", "--bin", ok}); err != nil {
			t.Errorf("--bin %q: %v", ok, err)
		}
	}
}

// A hand-edited machines.json or AGENTPROXY_REMOTE_BIN must be checked again
// before every ssh use.
func TestUnsafeBinIsRefusedBeforeEverySSHUse(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	ssh := fakeSSH(t, func(sshCall) sshReply { return versionReply("v1.2.3", "linux") })
	capture(t)
	for _, bad := range []string{"fc;id", "/opt/a b/fc", "$(id)", "-oProxyCommand=x"} {
		t.Setenv("AGENTPROXY_REMOTE_BIN", "")
		saveMachines([]Machine{{Name: "m", SSH: "m", OS: "linux", Bin: bad}})
		try := func(what string, err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "bin") {
				t.Errorf("bin %q, %s: err = %v", bad, what, err)
			}
		}
		try("--on ls", runOn("m", "ls", nil))
		try("attach --on", runOn("m", "attach", []string{"abc"}))
		try("sync --check", func() error {
			r := syncOne(Machine{Name: "m", SSH: "m", OS: "linux", Bin: bad}, true, false)
			return errFromResult(r)
		}())
		_, err := detectRemote(context.Background(), Machine{Name: "m", SSH: "m", Bin: bad})
		try("detect", err)

		// the environment variable is checked too
		saveMachines([]Machine{{Name: "m", SSH: "m", OS: "linux"}})
		t.Setenv("AGENTPROXY_REMOTE_BIN", bad)
		try("env, --on ls", runOn("m", "ls", nil))
	}
	if n := len(ssh.all()); n != 0 {
		t.Errorf("ssh was called %d times with an unsafe bin", n)
	}
}

func errFromResult(r SyncResult) error {
	if !r.Bad {
		return nil
	}
	return errString(strings.Join(r.Lines, "\n"))
}

type errString string

func (e errString) Error() string { return string(e) }
