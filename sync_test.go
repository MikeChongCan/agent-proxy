package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func versionReply(v, os string) sshReply {
	return sshReply{out: `{"version":"` + v + `","os":"` + os + `","arch":"amd64"}`}
}

func TestSyncRefusesDevBuild(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "darwin"}})
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{} })
	for _, v := range []string{"0.1.0-dev", "v1.2.3-dev", "dev"} {
		setVersion(t, v)
		for _, args := range [][]string{nil, {"--check"}} {
			err := cmdSync(args)
			if err == nil || !strings.Contains(err.Error(), "sync needs a release build (fleet-central version shows v…") {
				t.Errorf("version %s %v: err = %v", v, args, err)
			}
		}
	}
	if len(ssh.all()) != 0 {
		t.Error("a dev build must not touch any machine")
	}
}

func TestSyncCheckDriftExitsOne(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	saveMachines([]Machine{{Name: "ok", SSH: "ok", OS: "linux"}, {Name: "old", SSH: "old", OS: "linux"}, {Name: "down", SSH: "down", OS: "linux"}, {Name: "none", SSH: "none", OS: "windows"}})
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		switch c.target {
		case "ok":
			return versionReply("v1.2.3", "linux")
		case "old":
			return versionReply("v1.0.0", "linux")
		case "none":
			return sshReply{err: "'fleet-central' is not recognized as an internal or external command", code: 1}
		}
		return sshReply{err: "Connection refused", code: 255}
	})
	out, _ := capture(t)
	err := cmdSync([]string{"--check"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("drift must exit 1: %v", err)
	}
	for _, w := range []string{"ok: ok v1.2.3", "old: drift v1.0.0", "down: unreachable", "none: drift none"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	// --check changes nothing: only `version --json` calls
	for _, c := range ssh.all() {
		if len(c.args) != 3 || c.args[1] != "version" || c.args[2] != "--json" {
			t.Errorf("--check made a call that is not a version read: %+v", c)
		}
	}
	// all ok: exit 0
	saveMachines([]Machine{{Name: "ok", SSH: "ok", OS: "linux"}})
	if err := cmdSync([]string{"--check"}); err != nil {
		t.Errorf("all ok: %v", err)
	}
	// --on picks one machine
	out.b.Reset()
	saveMachines([]Machine{{Name: "ok", SSH: "ok", OS: "linux"}, {Name: "old", SSH: "old", OS: "linux"}})
	if err := cmdSync([]string{"--check", "--on", "ok"}); err != nil || strings.Contains(out.String(), "old") {
		t.Errorf("--on ok: %v\n%s", err, out.String())
	}
}

func TestInstallCmdPerOSCarriesExactVersion(t *testing.T) {
	u, err := installCmd("linux", "v1.2.3", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"set -e;", "curl -fsSL " + rawBase + "/v1.2.3/install.sh -o", "AGENTPROXY_VERSION=v1.2.3 sh"} {
		if !strings.Contains(u, want) {
			t.Errorf("unix command lacks %q: %s", want, u)
		}
	}
	if strings.Contains(u, "| sh") || strings.Contains(u, "INSTALL_DIR") {
		t.Errorf("unix: %s", u)
	}
	if d, _ := installCmd("darwin", "v1.2.3", ""); d != u {
		t.Errorf("darwin differs: %s", d)
	}
	w, err := installCmd("windows", "v1.2.3", "")
	if err != nil {
		t.Fatal(err)
	}
	wantScript := "$ProgressPreference='SilentlyContinue'; $ErrorActionPreference='Stop'; try { $env:AGENTPROXY_VERSION='v1.2.3'; irm " + rawBase + "/v1.2.3/install.ps1 | iex } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }"
	if s := decodeEncodedCommand(t, w); s != wantScript {
		t.Errorf("windows script:\n got %s\nwant %s", s, wantScript)
	}
	for _, bad := range []string{"", "latest", "v1;rm -rf /", "v1 2", "$(id)", "v1'x"} {
		if _, err := installCmd("linux", bad, ""); err == nil {
			t.Errorf("version %q must be refused", bad)
		}
	}
	for _, bad := range []string{"/opt/a b", "/opt/$(id)", "/opt/a;b", "-x", "/opt/'x'"} {
		if _, err := installCmd("linux", "v1.0.0", bad); err == nil {
			t.Errorf("folder %q must be refused", bad)
		}
	}
	if _, err := installCmd("plan9", "v1.0.0", ""); err == nil {
		t.Error("unknown os must fail")
	}
}

func TestSyncInstallsExactVersionPerOS(t *testing.T) {
	setHome(t)
	setVersion(t, "v2.0.1")
	saveMachines([]Machine{{Name: "mac", SSH: "mac", OS: "darwin"}, {Name: "win", SSH: "win", OS: "windows"}})
	var installed sync.Map
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 { // the installer command line
			installed.Store(c.target, true)
			return sshReply{}
		}
		if _, ok := installed.Load(c.target); ok {
			return versionReply("v2.0.1", "x")
		}
		return versionReply("v1.9.0", "x")
	})
	out, _ := capture(t)
	if err := cmdSync(nil); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "mac: updated v1.9.0 -> v2.0.1") || !strings.Contains(out.String(), "win: updated v1.9.0 -> v2.0.1") {
		t.Errorf("output:\n%s", out.String())
	}
	got := map[string]string{}
	for _, c := range ssh.all() {
		if len(c.args) == 1 {
			got[c.target] = c.args[0]
		}
	}
	wantMac, _ := installCmd("darwin", "v2.0.1", "")
	wantWin, _ := installCmd("windows", "v2.0.1", "")
	if got["mac"] != wantMac || got["win"] != wantWin {
		t.Errorf("installer commands: %v", got)
	}
	if !strings.Contains(got["mac"], "AGENTPROXY_VERSION=v2.0.1") || !strings.Contains(decodeEncodedCommand(t, got["win"]), "AGENTPROXY_VERSION='v2.0.1'") {
		t.Errorf("exact version missing: %v", got)
	}
	// an installer that fails is reported and exits 1
	saveMachines([]Machine{{Name: "mac", SSH: "mac", OS: "darwin"}})
	fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 {
			return sshReply{err: "curl: (22) 404", code: 22}
		}
		return versionReply("v1.9.0", "darwin")
	})
	out.b.Reset()
	var ee errExit
	if err := cmdSync(nil); !errors.As(err, &ee) || !strings.Contains(out.String(), "mac: failed installer exit 22: curl") {
		t.Errorf("installer failure: %v\n%s", err, out.String())
	}
	// an up-to-date machine is left alone
	fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 {
			t.Error("installer ran on an up-to-date machine")
		}
		return versionReply("v2.0.1", "darwin")
	})
	if err := cmdSync(nil); err != nil {
		t.Error(err)
	}
}

func TestSyncProfilesCopiesFileNeverKeys(t *testing.T) {
	agentHome, home := setHome(t)
	setVersion(t, "v1.0.0")
	keyFile := filepath.Join(home, "token-gate-key")
	writeFile(t, keyFile, sentinel+"\n")
	profiles := `{"profiles":{"ds":{"cmd":["claude"],"env_files":{"ANTHROPIC_AUTH_TOKEN":"` + filepath.ToSlash(keyFile) + `"}},"plain":{"cmd":["codex"]}}}`
	writeFile(t, filepath.Join(agentHome, "profiles.json"), profiles)
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux"}})
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 3 { // version --json
			return versionReply("v1.0.0", "linux")
		}
		r := execOf(t, c)
		switch r.Argv[0] {
		case "__write-profiles":
			return sshReply{}
		case "profile":
			// one call for all profiles, not one `profile show` per profile
			if strings.Join(r.Argv, " ") != "profile ls --json" {
				t.Errorf("unexpected remote command: %v", r.Argv)
			}
			return sshReply{out: `[{"name":"claude","source":"built-in","cmd":["claude"]},{"name":"ds","source":"file","cmd":["claude"],"env_files":[{"name":"ANTHROPIC_AUTH_TOKEN","path":"` + filepath.ToSlash(keyFile) + `","exists":false}]}]`}
		}
		t.Errorf("unexpected call %v", c.args)
		return sshReply{}
	})
	out, _ := capture(t)
	if err := cmdSync([]string{"--profiles"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var wrote [][]byte
	for _, c := range ssh.all() {
		if c.stdin == nil {
			continue
		}
		if bytes.Contains(c.stdin, []byte(sentinel)) {
			t.Error("the key value is in an ssh payload")
		}
		r := execOf(t, c)
		if r.Stdin != "" {
			b, err := base64.StdEncoding.DecodeString(r.Stdin)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(b, []byte(sentinel)) {
				t.Error("the key value is in the copied stdin")
			}
			if r.Argv[0] == "__write-profiles" {
				wrote = append(wrote, b)
			}
		}
	}
	if len(wrote) != 1 || string(wrote[0]) != profiles {
		t.Errorf("profiles.json copy: %q", wrote)
	}
	for _, w := range []string{"pika: ok v1.0.0", "pika: profiles copied (2)", "pika: missing key file " + filepath.ToSlash(keyFile), "profile ds, env ANTHROPIC_AUTH_TOKEN"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	// --check never copies
	n := len(ssh.all())
	out.b.Reset()
	if err := cmdSync([]string{"--check", "--profiles"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range ssh.all()[n:] {
		if c.stdin != nil {
			t.Error("--check copied something")
		}
	}
	// a missing local file is an error for --profiles
	t.Setenv("AGENTPROXY_HOME", filepath.Join(home, "elsewhere"))
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux"}})
	out.b.Reset()
	if err := cmdSync([]string{"--profiles"}); err == nil || !strings.Contains(out.String(), "profiles failed") {
		t.Errorf("missing profiles.json: %v\n%s", err, out.String())
	}
}

func TestVersionJSON(t *testing.T) {
	setHome(t)
	out, _ := capture(t)
	// no daemon: "daemon" is the empty string
	if err := dispatch("version", []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(out.String()), &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 4 || m["version"] != version || m["os"] != runtimeOS || m["arch"] != runtimeArch {
		t.Errorf("version --json = %v", m)
	}
	if d, ok := m["daemon"]; !ok || d != "" {
		t.Errorf("no daemon: daemon = %q (present %v)", d, ok)
	}
	// a running daemon: its version, which may differ from this binary's
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"version":"v0.0.9"}`))
	}))
	out.b.Reset()
	if err := dispatch("version", []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal([]byte(out.String()), &m); err != nil || m["daemon"] != "v0.0.9" {
		t.Errorf("running daemon: %v %v", m, err)
	}
	out.b.Reset()
	dispatch("version", nil)
	if strings.TrimSpace(out.String()) != version {
		t.Errorf("version = %q", out.String())
	}
}

func TestSyncReportsStaleDaemonAsDrift(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "darwin"}})
	installed := false
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 { // the installer
			installed = true
			return sshReply{}
		}
		return sshReply{out: `{"version":"v1.2.3","os":"darwin","arch":"arm64","daemon":"v1.0.0"}`}
	})
	out, _ := capture(t)
	for _, args := range [][]string{{"--check"}, nil} {
		out.b.Reset()
		err := cmdSync(args)
		var ee errExit
		if !errors.As(err, &ee) || ee.Code != 1 {
			t.Errorf("%v: stale daemon must exit 1: %v", args, err)
		}
		if !strings.Contains(out.String(), "pika: ok v1.2.3 (daemon v1.0.0: restart needed)") {
			t.Errorf("%v: output:\n%s", args, out.String())
		}
	}
	if installed {
		t.Error("the installer ran although the binary is current")
	}
	// never kills anything: only version reads
	for _, c := range ssh.all() {
		if len(c.args) != 3 || c.args[1] != "version" {
			t.Errorf("unexpected call %+v", c)
		}
	}
	// a daemon that matches is plain ok, as is an unknown daemon (no daemon running)
	for _, d := range []string{"v1.2.3", ""} {
		fakeSSH(t, func(sshCall) sshReply {
			return sshReply{out: `{"version":"v1.2.3","os":"darwin","arch":"arm64","daemon":"` + d + `"}`}
		})
		out.b.Reset()
		if err := cmdSync([]string{"--check"}); err != nil || strings.TrimSpace(out.String()) != "pika: ok v1.2.3" {
			t.Errorf("daemon %q: %v %q", d, err, out.String())
		}
	}
	// after an update the new binary is on disk but the old daemon runs on
	state := "old"
	fakeSSH(t, func(c sshCall) sshReply {
		if len(c.args) == 1 {
			state = "new"
			return sshReply{}
		}
		if state == "new" {
			return sshReply{out: `{"version":"v1.2.3","os":"darwin","arch":"arm64","daemon":"v1.0.0"}`}
		}
		return sshReply{out: `{"version":"v1.0.0","os":"darwin","arch":"arm64","daemon":"v1.0.0"}`}
	})
	out.b.Reset()
	err := cmdSync(nil)
	var ee errExit
	if !errors.As(err, &ee) || !strings.Contains(out.String(), "pika: updated v1.0.0 -> v1.2.3 (daemon v1.0.0: restart needed)") {
		t.Errorf("update: %v\n%s", err, out.String())
	}
}
