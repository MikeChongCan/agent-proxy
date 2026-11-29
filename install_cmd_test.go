package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"
)

// installerCmdFor runs `sync --on NAME` against a fake machine that is one
// version behind, and returns the installer command line sent through ssh.
func installerCmdFor(t *testing.T, m Machine) string {
	t.Helper()
	setHome(t)
	setVersion(t, "v2.0.1")
	if err := saveMachines([]Machine{m}); err != nil {
		t.Fatal(err)
	}
	var cmdline string
	fakeSSH(t, func(c sshCall) sshReply {
		if c.target == m.SSH && len(c.args) == 1 {
			cmdline = c.args[0]
			return sshReply{}
		}
		if cmdline != "" {
			return versionReply("v2.0.1", m.OS)
		}
		return versionReply("v1.9.0", m.OS)
	})
	capture(t)
	if err := cmdSync([]string{"--on", m.Name}); err != nil {
		t.Fatal(err)
	}
	if cmdline == "" {
		t.Fatal("the installer was not run")
	}
	return cmdline
}

func decodeEncodedCommand(t *testing.T, cmdline string) string {
	t.Helper()
	i := strings.Index(cmdline, "-EncodedCommand ")
	if i < 0 {
		t.Fatalf("no -EncodedCommand in %q", cmdline)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cmdline[i+len("-EncodedCommand "):]))
	if err != nil || len(raw)%2 != 0 {
		t.Fatalf("bad base64 payload: %v", err)
	}
	u := make([]uint16, len(raw)/2)
	for k := range u {
		u[k] = uint16(raw[2*k]) | uint16(raw[2*k+1])<<8
	}
	return string(utf16.Decode(u))
}

// S4, G10: the Windows command must be literal in cmd.exe and in a PowerShell
// default shell, so it has no $, quote or pipe of its own.
func TestInstallerCmdWindowsIsEncodedCommand(t *testing.T) {
	cmdline := installerCmdFor(t, Machine{Name: "win", SSH: "win", OS: "windows"})
	if !strings.HasPrefix(cmdline, "powershell -NoProfile ") {
		t.Errorf("cmd = %q", cmdline)
	}
	if strings.ContainsAny(cmdline, "$\"'|;&<>`()") {
		t.Errorf("the outer command line has shell metacharacters: %q", cmdline)
	}
	script := decodeEncodedCommand(t, cmdline)
	for _, want := range []string{"$env:AGENTPROXY_VERSION='v2.0.1'", "irm " + rawBase + "/v2.0.1/install.ps1 | iex"} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
}

// S5, G14: the installer and the later probe must use the same folder.
func TestInstallerCmdUsesFolderOfBinOverride(t *testing.T) {
	unix := installerCmdFor(t, Machine{Name: "mac", SSH: "mac", OS: "darwin", Bin: "/opt/fc/bin/fleet-central"})
	if !strings.Contains(unix, "AGENTPROXY_INSTALL_DIR=/opt/fc/bin ") {
		t.Errorf("unix: %q", unix)
	}
	win := installerCmdFor(t, Machine{Name: "win", SSH: "win", OS: "windows", Bin: `C:\tools\fc\fleet-central.exe`})
	if s := decodeEncodedCommand(t, win); !strings.Contains(s, `$env:AGENTPROXY_INSTALL_DIR='C:\tools\fc'`) {
		t.Errorf("windows script:\n%s", s)
	}
	// no override: the installer picks its default folder
	plain := installerCmdFor(t, Machine{Name: "mac", SSH: "mac", OS: "darwin"})
	if strings.Contains(plain, "INSTALL_DIR") {
		t.Errorf("no bin override but %q", plain)
	}
}

// G1: `curl | sh` hid a failed download (exit 0). Run the real command line
// in a real sh against a local server.
func TestInstallerCmdFailedDownloadIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	for _, tool := range []string{"sh", "curl", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
	out := filepath.Join(t.TempDir(), "ran")
	var good atomic.Bool
	good.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !good.Load() {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("echo \"$AGENTPROXY_VERSION|$AGENTPROXY_INSTALL_DIR\" > " + out + "\n"))
	}))
	defer srv.Close()
	old := rawBase
	rawBase = srv.URL
	defer func() { rawBase = old }()

	cmdline := installerCmdFor(t, Machine{Name: "mac", SSH: "mac", OS: "darwin", Bin: "/opt/fc/bin/fleet-central"})
	if !strings.Contains(cmdline, srv.URL) {
		t.Fatalf("cmd does not use the test server: %q", cmdline)
	}
	run := func() (string, error) {
		b, err := exec.Command("sh", "-c", cmdline).CombinedOutput()
		return string(b), err
	}
	// success: the installer runs with the exact version and folder
	if o, err := run(); err != nil {
		t.Fatalf("good download: %v\n%s", err, o)
	}
	if b := readFileT(t, out); strings.TrimSpace(string(b)) != "v2.0.1|/opt/fc/bin" {
		t.Errorf("installer env = %q", b)
	}
	// a 404 must fail, say why, and run nothing
	os.Remove(out)
	good.Store(false)
	o, err := run()
	if err == nil {
		t.Errorf("a failed download exited 0:\n%s", o)
	}
	if !strings.Contains(o, "404") {
		t.Errorf("the error does not show the curl failure:\n%s", o)
	}
	if fileExists(out) {
		t.Error("the installer ran after a failed download")
	}
}
