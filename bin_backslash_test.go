package main

import (
	"strings"
	"testing"
)

// Round 2, S8: a POSIX shell eats a backslash (/opt/acme\tools -> /opt/acmetools),
// so it is allowed only for machines with os=windows.
func TestBackslashInBinOnlyForWindowsMachines(t *testing.T) {
	setHome(t)
	fakeSSH(t, func(sshCall) sshReply { t.Error("ssh was called"); return sshReply{} })
	capture(t)
	for _, os := range []string{"linux", "darwin"} {
		for _, bin := range []string{`/opt/acme\tools/fc`, `C:\tools\fc.exe`} {
			if err := cmdMachine([]string{"add", "m", "--os", os, "--bin", bin}); err == nil || !strings.Contains(err.Error(), "backslash") {
				t.Errorf("--os %s --bin %q: err = %v", os, bin, err)
			}
		}
	}
	// the OS is unknown (to be detected): a backslash path cannot be trusted
	if err := cmdMachine([]string{"add", "m", "--bin", `C:\tools\fc.exe`}); err == nil || !strings.Contains(err.Error(), "--os windows") {
		t.Errorf("no --os: err = %v", err)
	}
	if err := cmdMachine([]string{"add", "w", "--os", "windows", "--bin", `C:\tools\fc.exe`}); err != nil {
		t.Errorf("windows: %v", err)
	}

	// before every ssh use, from a hand-edited file or the environment variable
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{} })
	saveMachines([]Machine{
		{Name: "lin", SSH: "lin", OS: "linux", Bin: `/opt/acme\tools/fc`},
		{Name: "lin2", SSH: "lin2", OS: "linux"},
		{Name: "win", SSH: "win", OS: "windows"},
	})
	if err := runOn("lin", "ls", nil); err == nil || !strings.Contains(err.Error(), "backslash") {
		t.Errorf("linux machine with a backslash bin: %v", err)
	}
	t.Setenv("AGENTPROXY_REMOTE_BIN", `C:\tools\fc.exe`)
	if err := runOn("lin2", "ls", nil); err == nil || !strings.Contains(err.Error(), "backslash") {
		t.Errorf("env bin on a linux machine: %v", err)
	}
	if n := len(ssh.all()); n != 0 {
		t.Errorf("ssh called %d times", n)
	}
	// the env bin is fine for the Windows machine (the target machine's os decides)
	capture(t)
	if err := runOn("win", "ls", nil); err != nil {
		t.Errorf("env bin on a windows machine: %v", err)
	}
	if len(ssh.all()) != 1 {
		t.Error("the windows call did not go out")
	}
	// the installer folder follows the same rule
	if _, err := installCmd("linux", "v1.0.0", `/opt/a\b`); err == nil {
		t.Error("linux install folder with a backslash must be refused")
	}
	if _, err := installCmd("windows", "v1.0.0", `C:\tools`); err != nil {
		t.Errorf("windows install folder: %v", err)
	}
}
