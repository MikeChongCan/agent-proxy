package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeOnPath makes a folder with an executable of each name and puts only that
// folder on PATH.
func fakeOnPath(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if runtime.GOOS == "windows" {
			n += ".exe"
		}
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestAttachCmdNameUsesFleetCentral(t *testing.T) {
	fakeOnPath(t, "fleet-central")
	if got := attachCmdName("/abs/self"); got != "fleet-central" {
		t.Errorf("attachCmdName = %q, want fleet-central", got)
	}
	// only an old name on PATH: do not use it; use the absolute path of this binary
	fakeOnPath(t, "agent-proxy", "agentproxy")
	if got := attachCmdName("/abs/self"); got != "/abs/self" {
		t.Errorf("attachCmdName with only old names = %q", got)
	}
	// no self path, nothing on PATH: the bare new name
	fakeOnPath(t)
	if got := attachCmdName(""); got != "fleet-central" {
		t.Errorf("attachCmdName fallback = %q", got)
	}
	if got := viewerCmd(""); got != "fleet-central" {
		t.Errorf("viewerCmd = %q", got)
	}
	if got := attachArgv(attachCmdName("/x"), "/s.sock", "s0123456789"); got[0] != "/x" || got[1] != "attach" {
		t.Errorf("argv = %v", got)
	}
}

func readRepo(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func TestInstallersCreateBothOldNames(t *testing.T) {
	sh := readRepo(t, "install.sh")
	for _, w := range []string{
		"for cmd in fleet-central agent-proxy agentproxy; do",
		`install -m 0755 "$tmp/$name/$bin" "$DIR/fleet-central"`,
		"for old in agent-proxy agentproxy; do",
		`ln -sf fleet-central "$DIR/$old"`,
	} {
		if !strings.Contains(sh, w) {
			t.Errorf("install.sh lacks %q", w)
		}
	}
	ps := readRepo(t, "install.ps1")
	for _, w := range []string{
		`foreach ($cmd in 'fleet-central', 'agent-proxy', 'agentproxy')`,
		`$name = "${cmd}_windows_$arch"`,
		`'fleet-central.exe'`,
		`foreach ($oldName in 'agent-proxy.exe', 'agentproxy.exe')`,
		`Install-Exe $exe (Join-Path $dir $oldName)`,
	} {
		if !strings.Contains(ps, w) {
			t.Errorf("install.ps1 lacks %q", w)
		}
	}
}

func TestReleaseWorkflowNames(t *testing.T) {
	y := readRepo(t, ".github/workflows/release.yml")
	for _, w := range []string{
		"name=fleet-central_${os}_${arch}", `-o "dist/$name/fleet-central" .`,
		"name=fleet-central_windows_${arch}", `-o "dist/$name/fleet-central.exe" .`,
	} {
		if !strings.Contains(y, w) {
			t.Errorf("release.yml lacks %q", w)
		}
	}
	if strings.Contains(y, "agent-proxy_") {
		t.Error("release.yml still builds agent-proxy archives")
	}
}

func TestRenamedFilesAndDefaults(t *testing.T) {
	if _, err := os.Stat(filepath.Join("skills", "agent-proxy")); err == nil {
		t.Error("skills/agent-proxy must be moved to skills/fleet-central")
	}
	if !strings.Contains(readRepo(t, "skills/fleet-central/SKILL.md"), "\nname: fleet-central\n") {
		t.Error("SKILL.md name must be fleet-central")
	}
	for _, f := range []string{"new.sh", "pick.sh", "start.sh"} {
		s := readRepo(t, "herdr-plugin/scripts/"+f)
		if !strings.Contains(s, `${AGENTPROXY_BIN:-fleet-central}`) || strings.Contains(s, "agent-proxy") {
			t.Errorf("%s: default binary must be fleet-central", f)
		}
	}
	if lua := readRepo(t, "rex/agent-proxy.lua"); !strings.Contains(lua, `or "fleet-central"`) {
		t.Error("rex lua default binary must be fleet-central")
	}
	// identifiers that keep their old spelling
	toml := readRepo(t, "herdr-plugin/herdr-plugin.toml")
	if !strings.Contains(toml, `id = "agentproxy"`) {
		t.Error("herdr plugin id must stay agentproxy")
	}
	if hcLabel != "agentproxy.session" || rexBlockLabel("s1") != "agentproxy:s1" {
		t.Error("hc and Rex labels must keep their spelling")
	}
	if !strings.HasSuffix(filepath.ToSlash(sockPath()), "agentproxy.sock") {
		t.Errorf("socket name changed: %s", sockPath())
	}
	if !strings.Contains(readRepo(t, "README.md"), "fleet-central") {
		t.Error("README must use the new name")
	}
}
