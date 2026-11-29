package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// S11: a relative env_files path would resolve differently in the CLI and in
// the daemon, so the profile file must not have one.
func TestEnvFilesPathMustBeAbsoluteOrHome(t *testing.T) {
	for _, bad := range []string{"key", "./key", "../key", "sub/key", `sub\key`} {
		_, err := parseProfiles([]byte(`{"profiles":{"p":{"cmd":["x"],"env_files":{"K":` + jsonString(bad) + `}}}}`))
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("env_files path %q: err = %v", bad, err)
		}
	}
	// both styles are accepted on every OS: profiles.json is copied between machines
	for _, ok := range []string{"/etc/key", "~/key", "~", `~\key`, `C:\keys\k`, `C:/keys/k`, `\\server\share\k`} {
		if _, err := parseProfiles([]byte(`{"profiles":{"p":{"cmd":["x"],"env_files":{"K":` + jsonString(ok) + `}}}}`)); err != nil {
			t.Errorf("env_files path %q: %v", ok, err)
		}
	}
}

func jsonString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// G11: ~\ is the home folder on Windows.
func TestExpandHomeBackslashOnWindows(t *testing.T) {
	_, home := setHome(t)
	setGOOS(t, "windows")
	if got, want := expandHome(`~\keys\k`), filepath.Join(home, "keys", "k"); got != want {
		t.Errorf("expandHome(~\\keys\\k) = %q, want %q", got, want)
	}
	setGOOS(t, "linux")
	if got := expandHome(`~\keys`); got != `~\keys` {
		t.Errorf("on Linux ~\\ is a plain name: %q", got)
	}
}

// G13: data after the JSON object is an error.
func TestParseProfilesRejectsTrailingData(t *testing.T) {
	for _, tail := range []string{` {"profiles":{}}`, ` x`, ` 1`, `,`, `}`, `]`, ` }`} {
		if _, err := parseProfiles([]byte(`{"profiles":{"p":{"cmd":["x"]}}}` + tail)); err == nil || !strings.Contains(err.Error(), "trailing") {
			t.Errorf("tail %q: err = %v", tail, err)
		}
	}
	if _, err := parseProfiles([]byte("{\"profiles\":{\"p\":{\"cmd\":[\"x\"]}}}\n  \n")); err != nil {
		t.Errorf("trailing whitespace: %v", err)
	}
}

// Round 2, S11: the expanded path is checked on the host that reads it, before
// both the stat (profile show) and the read (spawn). The file format stays portable.
func TestEnvFilesExpandedPathMustBeAbsoluteOnThisHost(t *testing.T) {
	_, home := setHome(t)
	key := filepath.Join(home, "key")
	writeFile(t, key, "v\n")
	writeFile(t, profilesPath(), `{"profiles":{
		"win":{"cmd":["x"],"env_files":{"K":"C:\\keys\\token"}},
		"rooted":{"cmd":["x"],"env_files":{"K":"\\keys\\token"}},
		"unix":{"cmd":["x"],"env_files":{"K":"/keys/token"}},
		"tilde":{"cmd":["x"],"env_files":{"K":"~/key"}}}}`)
	ps, _, err := loadProfiles() // both styles pass at parse time
	if err != nil {
		t.Fatal(err)
	}
	view := func(name string) EnvFileView { return profileView(name, "file", ps[name]).EnvFiles[0] }

	// a Unix host: C:\... is not absolute
	setGOOS(t, "linux")
	if runtimeOS == "windows" {
		t.Skip("the Unix half needs a Unix host")
	}
	if _, err := readEnvFile("win", "K", ps["win"].EnvFiles["K"]); err == nil || !strings.Contains(err.Error(), "not an absolute path on this host") || !strings.Contains(err.Error(), `C:\keys\token`) {
		t.Errorf("unix host, C:\\ path: %v", err)
	}
	if v := view("win"); v.Exists || !strings.Contains(v.Error, "not an absolute path") {
		t.Errorf("unix host, profile show: %+v", v)
	}
	if v := view("tilde"); !v.Exists || v.Error != "" {
		t.Errorf("~/key must be fine: %+v", v)
	}
	if v, err := readEnvFile("tilde", "K", "~/key"); err != nil || v != "v" {
		t.Errorf("~/key: %q %v", v, err)
	}

	// a Windows host: \keys\token has no drive, so it depends on the current drive
	setGOOS(t, "windows")
	for _, p := range []string{`\keys\token`, "/keys/token", `keys\token`} {
		if _, err := readEnvFile("rooted", "K", p); err == nil || !strings.Contains(err.Error(), "not an absolute path on this host") {
			t.Errorf("windows host, %q: %v", p, err)
		}
	}
	if v := view("rooted"); v.Exists || v.Error == "" {
		t.Errorf("windows host, profile show: %+v", v)
	}
	for _, p := range []string{`C:\keys\token`, `C:/keys/token`, `\\server\share\token`} {
		if _, err := readEnvFile("win", "K", p); err != nil && strings.Contains(err.Error(), "not an absolute path") {
			t.Errorf("windows host, %q must be absolute: %v", p, err)
		}
	}
}
