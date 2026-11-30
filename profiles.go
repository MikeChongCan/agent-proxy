package main

// Launch profiles (docs/design/fleet-subcommands.md, section 1).
//
// A profile is a named command with its environment. The daemon resolves the
// profile from its own profiles file when it spawns, so an API caller can only
// pick a configured profile and can never name a file to read. The values of
// env_files go only into the child's environment: never into argv, logs,
// SessionInfo, `profile show` or any API output.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
)

// Profile is one launch profile.
type Profile struct {
	Cmd       []string          `json:"cmd"`
	Env       map[string]string `json:"env,omitempty"`
	EnvFiles  map[string]string `json:"env_files,omitempty"` // env var -> file path (the daemon reads the file)
	Unset     []string          `json:"unset,omitempty"`
	ConfigDir string            `json:"config_dir,omitempty"` // sets CLAUDE_CONFIG_DIR
	Mirror    string            `json:"mirror,omitempty"`     // default --mirror for this profile
}

type profilesFile struct {
	Profiles map[string]Profile `json:"profiles"`
}

var profileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func profilesPath() string { return filepath.Join(homeDir(), "profiles.json") }

// builtinProfiles are the profiles that exist without a file.
func builtinProfiles() map[string]Profile {
	return map[string]Profile{
		"claude": {Cmd: []string{"claude"}},
		"codex":  {Cmd: []string{"codex"}},
		"agy":    {Cmd: []string{"agy"}},
		"shell":  {Cmd: userShellArgv()},
	}
}

// userShellArgv is the user's $SHELL, or cmd.exe on Windows.
func userShellArgv() []string {
	if goos == "windows" {
		return []string{"cmd.exe"}
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return []string{sh}
	}
	return []string{"/bin/sh"}
}

// parseProfiles decodes and checks a profiles file.
func parseProfiles(b []byte) (map[string]Profile, error) {
	var f profilesFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("invalid profiles file: %w", err)
	}
	// dec.More() misses a stray } or ]: decode again and require the end
	if err := dec.Decode(&json.RawMessage{}); err != io.EOF {
		return nil, errors.New("invalid profiles file: trailing data")
	}
	for name, p := range f.Profiles {
		if !profileNameRe.MatchString(name) {
			return nil, fmt.Errorf("invalid profiles file: bad profile name %q", name)
		}
		if len(p.Cmd) == 0 || p.Cmd[0] == "" {
			return nil, fmt.Errorf("invalid profiles file: profile %q needs a cmd", name)
		}
		for k := range p.Env {
			if k == "" || strings.ContainsAny(k, "=\x00") {
				return nil, fmt.Errorf("invalid profiles file: profile %q has a bad env name %q", name, k)
			}
		}
		for k, path := range p.EnvFiles {
			if k == "" || strings.ContainsAny(k, "=\x00") {
				return nil, fmt.Errorf("invalid profiles file: profile %q has a bad env_files name %q", name, k)
			}
			if path == "" {
				return nil, fmt.Errorf("invalid profiles file: profile %q env_files %s has no path", name, k)
			}
			if !absOrHomePath(path) {
				// the CLI and the daemon have different working directories
				return nil, fmt.Errorf("invalid profiles file: profile %q env_files %s: the path must be absolute or start with ~ (got %q)", name, k, path)
			}
		}
	}
	return f.Profiles, nil
}

// hostIsAbs says if an expanded path is absolute on the host that reads it.
// The profiles file may name a path of another OS (it is copied between
// machines): such a path, and on Windows a rooted path without a drive
// (\keys\token, which depends on the current drive), must fail here, not
// resolve to something else.
func hostIsAbs(p string) bool {
	if goos == runtime.GOOS {
		return filepath.IsAbs(p)
	}
	if goos == "windows" { // checked from another OS (tests)
		if len(p) >= 3 && (p[1] == ':') && (p[2] == '\\' || p[2] == '/') && (p[0]|0x20) >= 'a' && (p[0]|0x20) <= 'z' {
			return true
		}
		return len(p) > 2 && (strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//"))
	}
	return strings.HasPrefix(p, "/")
}

var winDrivePathRe = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// absOrHomePath says if an env_files path is absolute or starts with ~. Both
// the Unix and the Windows style pass on every OS, because profiles.json is
// copied between machines (a path of the wrong OS fails when it is read, with
// the path in the error).
func absOrHomePath(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) ||
		strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || winDrivePathRe.MatchString(p)
}

// loadProfiles returns built-ins merged with the file. A profile in the file
// replaces the built-in of the same name. source maps each name to
// "built-in" or "file".
func loadProfiles() (profiles map[string]Profile, source map[string]string, err error) {
	profiles, source = builtinProfiles(), map[string]string{}
	for n := range profiles {
		source[n] = "built-in"
	}
	b, rerr := os.ReadFile(profilesPath())
	if errors.Is(rerr, os.ErrNotExist) {
		return profiles, source, nil
	}
	if rerr != nil {
		return nil, nil, fmt.Errorf("read %s: %w", profilesPath(), rerr)
	}
	fp, err := parseProfiles(b)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", profilesPath(), err)
	}
	for n, p := range fp {
		profiles[n], source[n] = p, "file"
	}
	return profiles, source, nil
}

func resolveProfile(name string) (Profile, error) {
	ps, _, err := loadProfiles()
	if err != nil {
		return Profile{}, err
	}
	p, ok := ps[name]
	if !ok {
		return Profile{}, fmt.Errorf("no profile %q (see: fleet-central profile ls)", name)
	}
	return p, nil
}

// readEnvFile reads one env_files entry: whitespace-trimmed, never empty.
// The errors name the file, never the value.
func readEnvFile(profile, envName, path string) (string, error) {
	p := expandHome(path)
	if !hostIsAbs(p) {
		return "", fmt.Errorf("profile %q: env_files %s: %s is not an absolute path on this host", profile, envName, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return "", fmt.Errorf("profile %q: env_files %s: cannot read %s: %v", profile, envName, p, err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("profile %q: env_files %s: file %s is empty", profile, envName, p)
	}
	return v, nil
}

// withProfile returns the spawn options with the profile applied: argv =
// profile cmd + o.Cmd; env = profile env, then env_files values, then the
// caller's own Env (which wins); unset lists are joined. The result may hold
// secrets in Env: it goes to the child process only.
func (o SpawnOpts) withProfile() (SpawnOpts, error) {
	if o.Profile == "" {
		return o, nil
	}
	p, err := resolveProfile(o.Profile)
	if err != nil {
		return o, err
	}
	env := map[string]string{}
	for _, k := range sortedKeys(p.Env) {
		putEnv(env, k, p.Env[k])
	}
	// an explicit account decides CLAUDE_CONFIG_DIR, not the profile
	if p.ConfigDir != "" && o.Account == "" {
		putEnv(env, "CLAUDE_CONFIG_DIR", expandHome(p.ConfigDir))
	}
	for _, k := range sortedKeys(p.EnvFiles) {
		v, err := readEnvFile(o.Profile, k, p.EnvFiles[k])
		if err != nil {
			return o, err
		}
		putEnv(env, k, v)
	}
	for _, k := range sortedKeys(o.Env) {
		putEnv(env, k, o.Env[k])
	}
	o.Env = env
	o.Cmd = append(append([]string{}, p.Cmd...), o.Cmd...)
	o.Unset = append(append([]string{}, p.Unset...), o.Unset...)
	if o.Mirror == "" {
		o.Mirror = p.Mirror
	}
	return o, nil
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ---------- CLI ----------

// ProfileView is what `profile ls --json` and `profile show --json` print:
// the profile and its source. env_files entries show the path and whether the
// file exists, never the value.
type ProfileView struct {
	Name      string            `json:"name"`
	Source    string            `json:"source"`
	Cmd       []string          `json:"cmd"`
	Env       map[string]string `json:"env,omitempty"`
	EnvFiles  []EnvFileView     `json:"env_files,omitempty"`
	Unset     []string          `json:"unset,omitempty"`
	ConfigDir string            `json:"config_dir,omitempty"`
	Mirror    string            `json:"mirror,omitempty"`
}

type EnvFileView struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Error  string `json:"error,omitempty"` // the path cannot be used on this host
}

func profileView(name, source string, p Profile) ProfileView {
	v := ProfileView{Name: name, Source: source, Cmd: p.Cmd, Env: p.Env, Unset: p.Unset, ConfigDir: p.ConfigDir, Mirror: p.Mirror}
	for _, k := range sortedKeys(p.EnvFiles) {
		ev := EnvFileView{Name: k, Path: p.EnvFiles[k]}
		if ep := expandHome(p.EnvFiles[k]); !hostIsAbs(ep) {
			ev.Error = "not an absolute path on this host"
		} else {
			_, err := os.Stat(ep)
			ev.Exists = err == nil
		}
		v.EnvFiles = append(v.EnvFiles, ev)
	}
	return v
}

func cmdProfile(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: fleet-central profile ls [--json] | profile show NAME [--json]")
	}
	// flags may come before the subcommand too: profile --json ls
	fl, all := splitFlags(args, map[string]bool{"json": true})
	if len(all) == 0 {
		return errors.New("usage: fleet-central profile ls [--json] | profile show NAME [--json]")
	}
	sub, pos := all[0], all[1:]
	fs := flag.NewFlagSet("profile "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	ps, src, err := loadProfiles()
	if err != nil {
		return err
	}
	switch sub {
	case "ls":
		if len(pos) != 0 {
			return errors.New("usage: fleet-central profile ls [--json]")
		}
		names := sortedKeys(ps)
		if *asJSON {
			views := make([]ProfileView, 0, len(names))
			for _, n := range names {
				views = append(views, profileView(n, src[n], ps[n]))
			}
			return printJSON(views)
		}
		tw := tabwriter.NewWriter(outW, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSOURCE\tCMD")
		for _, n := range names {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", n, src[n], strings.Join(ps[n].Cmd, " "))
		}
		return tw.Flush()
	case "show":
		if len(pos) != 1 {
			return errors.New("usage: fleet-central profile show NAME [--json]")
		}
		p, ok := ps[pos[0]]
		if !ok {
			return fmt.Errorf("no profile %q (see: fleet-central profile ls)", pos[0])
		}
		v := profileView(pos[0], src[pos[0]], p)
		if *asJSON {
			return printJSON(v)
		}
		fmt.Fprintf(outW, "name:    %s\nsource:  %s\ncmd:     %s\n", v.Name, v.Source, strings.Join(v.Cmd, " "))
		if v.ConfigDir != "" {
			fmt.Fprintf(outW, "config_dir: %s\n", v.ConfigDir)
		}
		if v.Mirror != "" {
			fmt.Fprintf(outW, "mirror:  %s\n", v.Mirror)
		}
		for _, k := range sortedKeys(v.Env) {
			fmt.Fprintf(outW, "env:     %s=%s\n", k, v.Env[k])
		}
		for _, f := range v.EnvFiles {
			state := "missing"
			if f.Exists {
				state = "exists"
			}
			fmt.Fprintf(outW, "env_file: %s <- %s (%s)\n", f.Name, f.Path, state)
		}
		if len(v.Unset) > 0 {
			fmt.Fprintf(outW, "unset:   %s\n", strings.Join(v.Unset, " "))
		}
		return nil
	}
	return fmt.Errorf("unknown profile command %q (use ls or show)", sub)
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(outW, string(b))
	return nil
}
