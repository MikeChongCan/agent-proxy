package main

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const sentinel = "SENTINEL-s3cr3t-value-9f2c"

func TestProfileBuiltinsAndFileOverride(t *testing.T) {
	setHome(t)
	t.Setenv("SHELL", "/bin/zsh")
	ps, src, err := loadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for name, cmd := range map[string]string{"claude": "claude", "codex": "codex", "agy": "agy"} {
		if len(ps[name].Cmd) != 1 || ps[name].Cmd[0] != cmd || src[name] != "built-in" {
			t.Errorf("built-in %s = %v (%s)", name, ps[name].Cmd, src[name])
		}
	}
	want := "/bin/zsh"
	if runtime.GOOS == "windows" {
		want = "cmd.exe"
	}
	if got := ps["shell"].Cmd; len(got) != 1 || got[0] != want {
		t.Errorf("shell = %v, want [%s]", got, want)
	}

	writeFile(t, profilesPath(), `{"profiles":{"claude":{"cmd":["claude","--model","x"]},"extra":{"cmd":["foo"]}}}`)
	ps, src, err = loadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ps["claude"].Cmd, " ") != "claude --model x" || src["claude"] != "file" {
		t.Errorf("file did not override claude: %v (%s)", ps["claude"].Cmd, src["claude"])
	}
	if src["extra"] != "file" || src["codex"] != "built-in" {
		t.Errorf("sources: %v", src)
	}

	out, _ := capture(t)
	if err := cmdProfile([]string{"ls"}); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"NAME", "SOURCE", "claude --model x", "built-in", "file"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("profile ls lacks %q:\n%s", w, out.String())
		}
	}
}

func TestProfileInvalidFile(t *testing.T) {
	setHome(t)
	m := newFakeManager(t)
	fakeStart(t, nil)
	for name, body := range map[string]string{
		"bad json":      `{"profiles":`,
		"no cmd":        `{"profiles":{"x":{"env":{"A":"b"}}}}`,
		"unknown field": `{"profiles":{"x":{"cmd":["a"],"env_file":{}}}}`,
		"bad name":      `{"profiles":{"a b":{"cmd":["a"]}}}`,
		"empty path":    `{"profiles":{"x":{"cmd":["a"],"env_files":{"K":""}}}}`,
	} {
		writeFile(t, profilesPath(), body)
		if _, _, err := loadProfiles(); err == nil {
			t.Errorf("%s: loadProfiles gave no error", name)
		}
		if err := cmdProfile([]string{"ls"}); err == nil {
			t.Errorf("%s: profile ls gave no error", name)
		}
		if _, err := m.Spawn(SpawnOpts{Profile: "claude", Cwd: "/work"}); err == nil {
			t.Errorf("%s: spawn --profile gave no error", name)
		}
	}
	// other commands ignore the file
	if _, err := m.Spawn(SpawnOpts{Cmd: []string{"fake"}, Cwd: "/work"}); err != nil {
		t.Errorf("plain spawn must ignore a bad profiles file: %v", err)
	}
}

func TestProfileUnknownName(t *testing.T) {
	setHome(t)
	m := newFakeManager(t)
	fakeStart(t, nil)
	// an API caller can only name a configured profile: a path is just an unknown name
	for _, n := range []string{"nope", "../../etc/passwd", "/etc/passwd"} {
		if _, err := m.Spawn(SpawnOpts{Profile: n, Cwd: "/work"}); err == nil || !strings.Contains(err.Error(), "no profile") {
			t.Errorf("profile %q: err = %v", n, err)
		}
	}
}

// The env_files value reaches the child env and nowhere else.
func TestProfileEnvFilesNeverLeak(t *testing.T) {
	_, home := setHome(t)
	keyFile := filepath.Join(home, "key")
	writeFile(t, keyFile, "  "+sentinel+" \n\n")
	cfg := filepath.Join(home, "claude-azure")
	writeFile(t, profilesPath(), `{"profiles":{"deepseek":{
		"cmd":["claude","--disallowedTools","WebSearch"],
		"env":{"ANTHROPIC_BASE_URL":"https://tg.example/v1"},
		"env_files":{"ANTHROPIC_AUTH_TOKEN":"`+filepath.ToSlash(keyFile)+`"},
		"unset":["ANTHROPIC_API_KEY"],
		"config_dir":"`+filepath.ToSlash(cfg)+`",
		"mirror":"none"}}}`)
	t.Setenv("ANTHROPIC_API_KEY", "inherited-api-key")
	t.Setenv("CLAUDE_CONFIG_DIR", "inherited-dir")

	logs := captureLog(t)
	pl := fakeStart(t, nil)
	m := newFakeManager(t)
	srv := useDaemon(t, m)
	all := &strings.Builder{}

	post := func(body string) string {
		resp, err := http.Post(srv.URL+"/v1/sessions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("spawn: %d %s", resp.StatusCode, b)
		}
		return string(b)
	}
	// extra args are appended; the caller's env wins over the profile's
	all.WriteString(post(`{"name":"ds","profile":"deepseek","cmd":["--extra","a b"],"cwd":"/work","env":{"ANTHROPIC_BASE_URL":"https://override"}}`))

	c := pl.last(t)
	if got := strings.Join(c.argv, "|"); got != "claude|--disallowedTools|WebSearch|--extra|a b" {
		t.Errorf("argv = %s", got)
	}
	if v, _ := c.envValue("ANTHROPIC_AUTH_TOKEN"); v != sentinel {
		t.Errorf("the child env lacks the key value (got %q)", v)
	}
	if v, _ := c.envValue("ANTHROPIC_BASE_URL"); v != "https://override" {
		t.Errorf("caller env must win: %q", v)
	}
	if v, ok := c.envValue("ANTHROPIC_API_KEY"); ok {
		t.Errorf("unset var still in the child env: %q", v)
	}
	if v, _ := c.envValue("CLAUDE_CONFIG_DIR"); v != filepath.ToSlash(cfg) && v != cfg {
		t.Errorf("config_dir not applied: %q", v)
	}
	for _, kv := range c.argv {
		if strings.Contains(kv, sentinel) {
			t.Errorf("secret in argv: %v", c.argv)
		}
	}

	// every place a value could show up
	if info := m.List()[0]; info.Profile != "deepseek" || strings.Join(info.Cmd, " ") != "claude --disallowedTools WebSearch --extra a b" {
		t.Errorf("session info: %+v", info)
	}
	resp, _ := http.Get(srv.URL + "/v1/sessions")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	all.Write(b)
	resp, _ = http.Post(srv.URL+"/v1/rpc", "application/json", strings.NewReader(`{"type":"list"}`))
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	all.Write(b)
	infoJSON, _ := json.Marshal(m.List())
	all.Write(infoJSON)

	out, _ := capture(t)
	for _, args := range [][]string{{"ls"}, {"ls", "--json"}, {"show", "deepseek"}, {"show", "deepseek", "--json"}} {
		if err := cmdProfile(args); err != nil {
			t.Fatal(err)
		}
	}
	if err := cmdLs(nil); err != nil {
		t.Fatal(err)
	}
	if err := cmdLs([]string{"--json"}); err != nil {
		t.Fatal(err)
	}
	all.WriteString(out.String())
	if !strings.Contains(out.String(), "(exists)") {
		t.Errorf("profile show must tell if the key file exists:\n%s", out.String())
	}

	if strings.Contains(all.String(), sentinel) {
		t.Errorf("the secret leaked into API / ls / profile output")
	}
	if strings.Contains(logs.String(), sentinel) {
		t.Errorf("the secret leaked into the log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "profile=deepseek") {
		t.Errorf("spawn log should name the profile:\n%s", logs.String())
	}
}

func TestProfileMissingOrEmptyKeyFile(t *testing.T) {
	_, home := setHome(t)
	missing := filepath.Join(home, "no-such-key")
	empty := filepath.Join(home, "empty-key")
	writeFile(t, empty, " \n\t\n")
	writeFile(t, profilesPath(), `{"profiles":{
		"a":{"cmd":["x"],"env_files":{"TOKEN":"`+filepath.ToSlash(missing)+`"}},
		"b":{"cmd":["x"],"env_files":{"TOKEN":"`+filepath.ToSlash(empty)+`"}}}}`)
	m := newFakeManager(t)
	pl := fakeStart(t, nil)
	_, err := m.Spawn(SpawnOpts{Profile: "a", Cwd: "/work"})
	if err == nil || !strings.Contains(err.Error(), filepath.ToSlash(missing)) && !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing key file: error must name the path: %v", err)
	}
	_, err = m.Spawn(SpawnOpts{Profile: "b", Cwd: "/work"})
	if err == nil || !strings.Contains(err.Error(), "empty") || !strings.Contains(err.Error(), "empty-key") {
		t.Fatalf("empty key file: error must name the file: %v", err)
	}
	if len(pl.all()) != 0 {
		t.Error("a failed spawn must not start a process")
	}
}

func TestProfileConfigDirTildeAndAccountWins(t *testing.T) {
	_, home := setHome(t)
	writeFile(t, profilesPath(), `{"profiles":{"p":{"cmd":["x"],"config_dir":"~/.claude-azure"}}}`)
	m := newFakeManager(t)
	pl := fakeStart(t, nil)
	if _, err := m.Spawn(SpawnOpts{Profile: "p", Cwd: "/work", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := pl.last(t).envValue("CLAUDE_CONFIG_DIR"); v != filepath.Join(home, ".claude-azure") {
		t.Errorf("~ not expanded: %q", v)
	}
	// --account wins over the profile's config_dir
	if _, err := m.Spawn(SpawnOpts{Profile: "p", Cwd: "/work", Name: "two", Account: "3", Env: map[string]string{"CLAUDE_CONFIG_DIR": "/acct3"}}); err != nil {
		t.Fatal(err)
	}
	if v, _ := pl.last(t).envValue("CLAUDE_CONFIG_DIR"); v != "/acct3" {
		t.Errorf("account must win: %q", v)
	}
	// account main: no CLAUDE_CONFIG_DIR at all, not even the profile's or the daemon's
	t.Setenv("CLAUDE_CONFIG_DIR", "/from-daemon")
	if _, err := m.Spawn(SpawnOpts{Profile: "p", Cwd: "/work", Name: "three", Account: "main", Unset: []string{"CLAUDE_CONFIG_DIR"}}); err != nil {
		t.Fatal(err)
	}
	if v, ok := pl.last(t).envValue("CLAUDE_CONFIG_DIR"); ok {
		t.Errorf("account main must remove CLAUDE_CONFIG_DIR: %q", v)
	}
	if info := m.List()[2]; info.Account != "main" || info.Profile != "p" {
		t.Errorf("info: %+v", info)
	}
}

func TestProfileMirrorDefault(t *testing.T) {
	setHome(t)
	writeFile(t, profilesPath(), `{"profiles":{"p":{"cmd":["x"],"mirror":"hc,rex"}}}`)
	o, err := SpawnOpts{Profile: "p"}.withProfile()
	if err != nil || o.Mirror != "hc,rex" {
		t.Fatalf("mirror = %q, %v", o.Mirror, err)
	}
	o, _ = SpawnOpts{Profile: "p", Mirror: "none"}.withProfile()
	if o.Mirror != "none" {
		t.Errorf("--mirror must win: %q", o.Mirror)
	}
}

func TestProfileShowEnvFileExists(t *testing.T) {
	_, home := setHome(t)
	have := filepath.Join(home, "have")
	writeFile(t, have, sentinel)
	writeFile(t, profilesPath(), `{"profiles":{"p":{"cmd":["x"],"env_files":{"A":"`+filepath.ToSlash(have)+`","B":"`+filepath.ToSlash(filepath.Join(home, "gone"))+`"}}}}`)
	out, _ := capture(t)
	if err := cmdProfile([]string{"show", "p", "--json"}); err != nil {
		t.Fatal(err)
	}
	var v ProfileView
	if err := json.Unmarshal([]byte(out.String()), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.EnvFiles) != 2 || !v.EnvFiles[0].Exists || v.EnvFiles[1].Exists {
		t.Errorf("env_files: %+v", v.EnvFiles)
	}
	if strings.Contains(out.String(), sentinel) {
		t.Error("value printed")
	}
}
