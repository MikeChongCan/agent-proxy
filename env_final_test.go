package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func setGOOS(t *testing.T, v string) {
	t.Helper()
	old := goos
	goos = v
	t.Cleanup(func() { goos = old })
}

// envCount counts the entries of a child env whose name is k (exact).
func envCount(env []string, k string, fold bool) (n int, last string) {
	for _, kv := range env {
		name, v, _ := strings.Cut(kv, "=")
		if name == k || (fold && strings.EqualFold(name, k)) {
			n++
			last = v
		}
	}
	return
}

// S10: removals and the account decision apply to the FINAL env, after the
// profile env, env_files and the explicit env.
func TestUnsetAndAccountApplyToFinalEnv(t *testing.T) {
	_, home := setHome(t)
	keyFile := filepath.Join(home, "k")
	writeFile(t, keyFile, "from-file\n")
	writeFile(t, profilesPath(), `{"profiles":{
		"penv":{"cmd":["x"],"env":{"CLAUDE_CONFIG_DIR":"/from/profile-env","KEEP":"1","DROPME":"v"},"unset":["DROPME"]},
		"pfile":{"cmd":["x"],"env_files":{"CLAUDE_CONFIG_DIR":"`+filepath.ToSlash(keyFile)+`"}},
		"pcfg":{"cmd":["x"],"config_dir":"/from/config_dir","unset":["CLAUDE_CONFIG_DIR"]}}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", "/inherited")
	m := newFakeManager(t)
	pl := fakeStart(t, nil)

	spawn := func(o SpawnOpts) procCall {
		t.Helper()
		o.Cwd = "/work"
		if _, err := m.Spawn(o); err != nil {
			t.Fatal(err)
		}
		return pl.last(t)
	}
	mainOpts := func(profile string) SpawnOpts {
		// what applyAccount makes for --account main
		return SpawnOpts{Profile: profile, Account: "main", Unset: []string{"CLAUDE_CONFIG_DIR"}}
	}
	for _, p := range []string{"penv", "pfile", "pcfg"} {
		c := spawn(mainOpts(p))
		if n, v := envCount(c.env, "CLAUDE_CONFIG_DIR", false); n != 0 {
			t.Errorf("--account main with profile %s: CLAUDE_CONFIG_DIR=%q is in the child env", p, v)
		}
	}
	// a profile's unset removes a var that the profile env itself sets
	c := spawn(SpawnOpts{Profile: "penv"})
	if n, _ := envCount(c.env, "DROPME", false); n != 0 {
		t.Error("profile unset did not remove DROPME from the final env")
	}
	if _, ok := c.envValue("KEEP"); !ok {
		t.Error("KEEP lost")
	}
	// a numbered account wins over the profile env and over the profile's own unset
	for _, p := range []string{"penv", "pfile", "pcfg"} {
		o := SpawnOpts{Profile: p, Account: "2", Env: map[string]string{"CLAUDE_CONFIG_DIR": "/home/u/.claude-account2"}}
		c := spawn(o)
		if n, v := envCount(c.env, "CLAUDE_CONFIG_DIR", false); n != 1 || v != "/home/u/.claude-account2" {
			t.Errorf("--account 2 with profile %s: CLAUDE_CONFIG_DIR x%d = %q", p, n, v)
		}
	}
}

// Windows env names are case-insensitive: one entry per name, and removals
// match in any case.
func TestEnvIsCaseInsensitiveOnWindows(t *testing.T) {
	_, _ = setHome(t)
	setGOOS(t, "windows")
	writeFile(t, profilesPath(), `{"profiles":{
		"p":{"cmd":["x"],"env":{"Claude_Config_Dir":"C:\\profile","Path":"C:\\profile-path","OTHER":"1"},"unset":["other"]}}}`)
	t.Setenv("PATH", "C:\\inherited")
	m := newFakeManager(t)
	pl := fakeStart(t, nil)
	if _, err := m.Spawn(SpawnOpts{Profile: "p", Cwd: "/work", Account: "main", Unset: []string{"CLAUDE_CONFIG_DIR"}, Env: map[string]string{"PATH": "C:\\explicit"}}); err != nil {
		t.Fatal(err)
	}
	c := pl.last(t)
	if n, v := envCount(c.env, "claude_config_dir", true); n != 0 {
		t.Errorf("Claude_Config_Dir=%q survived --account main", v)
	}
	if n, _ := envCount(c.env, "other", true); n != 0 {
		t.Error("unset other did not remove OTHER")
	}
	// the explicit PATH replaces both the profile Path and the inherited PATH
	if n, v := envCount(c.env, "path", true); n != 1 || v != "C:\\explicit" {
		t.Errorf("PATH: %d entries, last %q", n, v)
	}
}

// Round 2, S10: removals apply after the defaults childEnv adds (TERM, COLORTERM).
func TestUnsetAlsoRemovesDefaults(t *testing.T) {
	setHome(t)
	t.Setenv("TERM", "screen")
	m := newFakeManager(t)
	pl := fakeStart(t, nil)
	for _, tc := range []struct {
		inheritedTerm string
		unset         []string
	}{{"screen", []string{"TERM", "COLORTERM"}}, {"dumb", []string{"TERM"}}, {"", []string{"COLORTERM"}}} {
		t.Setenv("TERM", tc.inheritedTerm)
		if _, err := m.Spawn(SpawnOpts{Cmd: []string{"x"}, Cwd: "/work", Unset: tc.unset}); err != nil {
			t.Fatal(err)
		}
		c := pl.last(t)
		for _, k := range tc.unset {
			if n, v := envCount(c.env, k, false); n != 0 {
				t.Errorf("unset %v (TERM=%q): %s=%q is in the child env", tc.unset, tc.inheritedTerm, k, v)
			}
		}
		// without unset the defaults are still there
		if _, err := m.Spawn(SpawnOpts{Cmd: []string{"x"}, Cwd: "/work"}); err != nil {
			t.Fatal(err)
		}
		if n, _ := envCount(pl.last(t).env, "TERM", false); n != 1 { // also for an inherited TERM=dumb
			t.Errorf("default TERM count = %d", n)
		}
	}
}
