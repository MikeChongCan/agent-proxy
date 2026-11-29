package main

// sync: make each machine run THIS release (section 5 of
// docs/design/fleet-subcommands.md).

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
)

// rawBase is where the installers are fetched from, pinned to the release tag.
var rawBase = "https://raw.githubusercontent.com/MikeChongCan/fleet-central"

var versionRe = regexp.MustCompile(`^v[0-9][A-Za-z0-9.+-]*$`)

// isDevBuild reports a local build that is not a release.
func isDevBuild(v string) bool {
	return !versionRe.MatchString(v) || strings.HasSuffix(v, "-dev")
}

// installCmd is the remote command line that runs the release installer at an
// exact version. The version is checked first: it is put in a shell line.
func installCmd(osName, v string) (string, error) {
	if !versionRe.MatchString(v) {
		return "", fmt.Errorf("bad version %q", v)
	}
	switch osName {
	case "windows":
		return fmt.Sprintf(`powershell -NoProfile -Command "$env:AGENTPROXY_VERSION='%s'; irm %s/%s/install.ps1 | iex"`, v, rawBase, v), nil
	case "darwin", "linux":
		return fmt.Sprintf(`sh -c 'curl -fsSL %s/%s/install.sh | AGENTPROXY_VERSION=%s sh'`, rawBase, v, v), nil
	}
	return "", fmt.Errorf("unknown os %q: set it with: fleet-central machine add NAME --os darwin|linux|windows", osName)
}

// staleDaemon is the drift note for a running daemon that is not this
// release: the new binary is on disk but the old daemon still serves. sync
// never restarts it, because that would kill its sessions.
func staleDaemon(daemon string) string {
	if daemon == "" || daemon == version {
		return ""
	}
	return fmt.Sprintf("(daemon %s: restart needed)", daemon)
}

// SyncResult is the outcome for one machine.
type SyncResult struct {
	Machine string
	Lines   []string
	Bad     bool // drift (with --check), unreachable or failed
}

func (r *SyncResult) say(f string, a ...any) {
	r.Lines = append(r.Lines, r.Machine+": "+fmt.Sprintf(f, a...))
}

func isMissingErr(err error) bool {
	var m *missingBinErr
	return errors.As(err, &m)
}

func cmdSync(args []string) error {
	fl, pos := splitFlags(args, map[string]bool{"check": true, "profiles": true})
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	check := fs.Bool("check", false, "change nothing; report ok/drift/unreachable and exit 1 on drift")
	on := fs.String("on", "", "one machine (default: all)")
	profiles := fs.Bool("profiles", false, "also copy ~/.agentproxy/profiles.json (never the env_files)")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: fleet-central sync [--check] [--on NAME] [--profiles]")
	}
	if isDevBuild(version) {
		return fmt.Errorf("sync needs a release build (fleet-central version shows v…); this build is %s", version)
	}
	ms, err := loadMachines()
	if err != nil {
		return err
	}
	if *on != "" {
		m, err := findMachine(*on)
		if err != nil {
			return err
		}
		ms = []Machine{m}
	}
	if len(ms) == 0 {
		return errors.New("no machines (add one: fleet-central machine add NAME)")
	}
	results := make([]SyncResult, len(ms))
	var wg sync.WaitGroup
	for i, m := range ms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = syncOne(m, *check, *profiles)
		}()
	}
	wg.Wait()
	bad := false
	for _, r := range results {
		for _, l := range r.Lines {
			fmt.Fprintln(outW, l)
		}
		bad = bad || r.Bad
	}
	if bad {
		return errExit{Code: 1}
	}
	return nil
}

func syncOne(m Machine, check, profiles bool) SyncResult {
	r := SyncResult{Machine: m.Name}
	ctx := context.Background()
	v, err := detectRemote(ctx, m)
	missing := isMissingErr(err)
	switch {
	case missing:
		v = RemoteVersion{OS: m.OS}
	case err != nil:
		r.say("unreachable %v", err)
		r.Bad = true
		return r
	}
	have := "v" + strings.TrimPrefix(v.Version, "v")
	if missing {
		have = "none"
	}
	if !missing && v.Version == version {
		if note := staleDaemon(v.Daemon); note != "" {
			r.say("ok %s %s", version, note)
			r.Bad = true
		} else {
			r.say("ok %s", version)
		}
	} else if check {
		r.say("drift %s (this machine runs %s)", have, version)
		r.Bad = true
	} else {
		osName := m.OS
		if osName == "" {
			osName = v.OS
		}
		cmdline, err := installCmd(osName, version)
		if err != nil {
			r.say("failed %v", err)
			r.Bad = true
			return r
		}
		// runSSH, not sshRun: exit 127 here means curl or sh is missing, not our binary
		_, se, code, err := runSSH(ctx, m.SSH, false, nil, cmdline)
		if err == nil && code != 0 {
			err = fmt.Errorf("installer exit %d: %s", code, firstLine(se, "no output"))
		}
		if err != nil {
			r.say("failed %v", err)
			r.Bad = true
			return r
		}
		nv, err := detectRemote(ctx, m)
		if err != nil || nv.Version != version {
			got := "no fleet-central"
			if err == nil {
				got = nv.Version
			}
			r.say("failed: after the installer the machine has %s, not %s (is the install folder on PATH for ssh?)", got, version)
			r.Bad = true
			return r
		}
		if note := staleDaemon(nv.Daemon); note != "" {
			r.say("updated %s -> %s %s", have, version, note)
			r.Bad = true
		} else {
			r.say("updated %s -> %s", have, version)
		}
	}
	if profiles {
		if check {
			r.say("profiles not copied (--check changes nothing)")
		} else if err := syncProfiles(m, &r); err != nil {
			r.say("profiles failed: %v", err)
			r.Bad = true
		}
	}
	return r
}

// syncProfiles copies profiles.json to the machine through __write-profiles
// and lists key files (env_files) that are missing there. The key files are
// never copied.
func syncProfiles(m Machine, r *SyncResult) error {
	ctx := context.Background()
	b, err := os.ReadFile(profilesPath())
	if err != nil {
		return fmt.Errorf("read %s: %w", profilesPath(), err)
	}
	ps, err := parseProfiles(b)
	if err != nil {
		return err
	}
	_, se, code, err := sshExec(ctx, m, []string{"__write-profiles"}, b)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("__write-profiles exit %d: %s", code, firstLine(se, "no output"))
	}
	r.say("profiles copied (%d)", len(ps))
	for _, name := range sortedKeys(ps) {
		if len(ps[name].EnvFiles) == 0 {
			continue
		}
		so, se, code, err := sshExec(ctx, m, []string{"profile", "show", name, "--json"}, nil)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("profile show %s exit %d: %s", name, code, firstLine(se, "no output"))
		}
		var v ProfileView
		if err := json.Unmarshal(so, &v); err != nil {
			return fmt.Errorf("profile show %s: bad output", name)
		}
		for _, f := range v.EnvFiles {
			if !f.Exists {
				r.say("missing key file %s (profile %s, env %s): copy it yourself", f.Path, name, f.Name)
			}
		}
	}
	return nil
}
