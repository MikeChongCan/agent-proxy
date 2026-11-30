package main

import (
	"strings"
	"testing"
)

// Round 2, S5: the installer writes fleet-central (fleet-central.exe on
// Windows) into the folder; a bin with another file name can never match.
func TestSyncRejectsBinWithOtherFileNameBeforeInstaller(t *testing.T) {
	setHome(t)
	setVersion(t, "v2.0.1")
	for _, tc := range []struct {
		m  Machine
		ok bool
	}{
		{Machine{Name: "a", SSH: "a", OS: "linux", Bin: "/opt/fc/bin/my-fc"}, false},
		{Machine{Name: "a", SSH: "a", OS: "linux", Bin: "/opt/fc/bin/fleet-central.exe"}, false},
		{Machine{Name: "a", SSH: "a", OS: "darwin", Bin: "/opt/fc/bin/fleet-central"}, true},
		{Machine{Name: "a", SSH: "a", OS: "windows", Bin: `C:\tools\fc.exe`}, false},
		{Machine{Name: "a", SSH: "a", OS: "windows", Bin: `C:\tools\fleet-central.exe`}, true},
		{Machine{Name: "a", SSH: "a", OS: "windows", Bin: `C:\tools\Fleet-Central.EXE`}, true},
		{Machine{Name: "a", SSH: "a", OS: "linux"}, true},
	} {
		saveMachines([]Machine{tc.m})
		installerRan := false
		fakeSSH(t, func(c sshCall) sshReply {
			if len(c.args) == 1 {
				installerRan = true
				return sshReply{}
			}
			if installerRan {
				return versionReply("v2.0.1", tc.m.OS)
			}
			return versionReply("v1.9.0", tc.m.OS)
		})
		out, _ := capture(t)
		err := cmdSync(nil)
		if tc.ok {
			if err != nil || !installerRan {
				t.Errorf("%+v: err=%v ran=%v\n%s", tc.m, err, installerRan, out.String())
			}
			continue
		}
		if err == nil || installerRan || !strings.Contains(out.String(), "not named fleet-central") {
			t.Errorf("%+v: err=%v ran=%v\n%s", tc.m, err, installerRan, out.String())
		}
	}
	// --check never installs, so it does not care
	saveMachines([]Machine{{Name: "a", SSH: "a", OS: "linux", Bin: "/opt/fc/bin/my-fc"}})
	fakeSSH(t, func(sshCall) sshReply { return versionReply("v2.0.1", "linux") })
	if err := cmdSync([]string{"--check"}); err != nil {
		t.Errorf("--check: %v", err)
	}
}
