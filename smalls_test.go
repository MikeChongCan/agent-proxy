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
