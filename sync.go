package main

// sync: make each machine run THIS release (section 5 of
// docs/design/fleet-subcommands.md).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode/utf16"
)

// rawBase is where the installers are fetched from, pinned to the release tag.
var rawBase = "https://raw.githubusercontent.com/MikeChongCan/fleet-central"

var versionRe = regexp.MustCompile(`^v[0-9][A-Za-z0-9.+-]*$`)

// isDevBuild reports a local build that is not a release.
func isDevBuild(v string) bool {
	return !versionRe.MatchString(v) || strings.HasSuffix(v, "-dev")
}

// installCmd is the remote command line that runs the release installer at an
// exact version. dir ("" = the installer's default) is the install folder: it
// is the folder of the machine's bin override, so the installer and the later
// probe use the same binary. The version and the folder are checked first:
// they are put in a command line.
//
// Unix: the installer is downloaded to a temp file under `set -e`, so a failed
// download is an error (`curl | sh` would hide it). The line is one word in
// single quotes, so any login shell passes it on as it is.
//
// Windows: powershell -EncodedCommand (UTF-16LE base64), so nothing in the
// script is touched by cmd.exe or by a PowerShell default shell ($env, quotes).
func installCmd(osName, v, dir string) (string, error) {
	if !versionRe.MatchString(v) {
		return "", fmt.Errorf("bad version %q", v)
	}
	if dir != "" {
		if err := checkSafePath(osName, dir); err != nil {
			return "", fmt.Errorf("bad install folder %q: %v", dir, err)
		}
	}
	switch osName {
	case "windows":
		// A failure is written as plain text to stderr and exits 1: PowerShell
		// would wrap an uncaught error in CLIXML, and the report shows stderr.
		script := "$ProgressPreference='SilentlyContinue'; $ErrorActionPreference='Stop'; try { $env:AGENTPROXY_VERSION='" + v + "'; "
		if dir != "" {
			script += "$env:AGENTPROXY_INSTALL_DIR='" + dir + "'; "
		}
		script += "irm " + rawBase + "/" + v + "/install.ps1 | iex } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }"
		u16 := utf16.Encode([]rune(script))
		b := make([]byte, 0, len(u16)*2)
		for _, c := range u16 {
			b = append(b, byte(c), byte(c>>8))
		}
		return "powershell -NoProfile -NonInteractive -OutputFormat Text -EncodedCommand " + base64.StdEncoding.EncodeToString(b), nil
	case "darwin", "linux":
		env := "AGENTPROXY_VERSION=" + v
		if dir != "" {
			env += " AGENTPROXY_INSTALL_DIR=" + dir
		}
		return fmt.Sprintf(`sh -c 'set -e; t=$(mktemp); trap "rm -f \"$t\"" EXIT; curl -fsSL %s/%s/install.sh -o "$t"; %s sh "$t"'`, rawBase, v, env), nil
	}
	return "", fmt.Errorf("unknown os %q: set it with: fleet-central machine add NAME --os darwin|linux|windows", osName)
}

// checkInstallableBin refuses a bin override that the installer cannot
// produce: it writes fleet-central (fleet-central.exe on Windows) into the
// folder, so any other file name would never be the binary that sync probes.
func checkInstallableBin(osName, bin string) error {
	if bin == "" {
		return nil
	}
	base := bin
	if i := strings.LastIndexAny(bin, `/\`); i >= 0 {
		base = bin[i+1:]
	}
	if osName == "windows" {
		if l := strings.ToLower(base); l == "fleet-central.exe" || l == "fleet-central" {
			return nil
		}
		return fmt.Errorf("bin %q is not named fleet-central.exe: sync installs fleet-central.exe into the folder of bin, so it cannot update this binary (rename it or install it yourself)", bin)
	}
	if base == "fleet-central" {
		return nil
	}
	return fmt.Errorf("bin %q is not named fleet-central: sync installs fleet-central into the folder of bin, so it cannot update this binary (rename it or install it yourself)", bin)
}

// binDir is the folder of a remote binary path (either slash), or "" when the
// path is a bare command name.
func binDir(bin string) string {
	i := strings.LastIndexAny(bin, `/\`)
	if i < 0 {
		return ""
	}
	if i == 0 {
		return bin[:1]
	}
	dir := bin[:i]
	// keep the root: C: alone is "the current folder of drive C" in PowerShell,
	// and \\server\share needs its closing separator
	if len(dir) == 2 && dir[1] == ':' || uncRootRe.MatchString(dir) {
		return dir + bin[i:i+1]
	}
	return dir
}

var uncRootRe = regexp.MustCompile(`^(?:\\\\|//)[^\\/]+[\\/][^\\/]+$`)

// staleDaemon is the drift note for a running daemon that is not this
// release: the new binary is on disk but the old daemon still serves. sync
// never restarts it, because that would kill its sessions.
func staleDaemon(daemon, probeErr string) string {
	if probeErr != "" {
		return fmt.Sprintf("(daemon probe failed: %s)", probeErr)
	}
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
		if note := staleDaemon(v.Daemon, v.DaemonError); note != "" {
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
		if err := checkInstallableBin(osName, m.binOverride()); err != nil {
			r.say("failed %v", err)
			r.Bad = true
			return r
		}
		cmdline, err := installCmd(osName, version, binDir(m.binOverride()))
		if err != nil {
			r.say("failed %v", err)
			r.Bad = true
			return r
		}
		// runSSH, not sshRun: exit 127 here means curl or sh is missing, not our binary
		_, se, code, err := runSSH(ctx, m.SSH, false, nil, cmdline)
		if err == nil && code != 0 {
			err = fmt.Errorf("installer exit %d: %s", code, tailText(se, "no output", 300))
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
		if note := staleDaemon(nv.Daemon, nv.DaemonError); note != "" {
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
	// one `profile ls --json` for all profiles, only if one has env_files
	need := false
	for _, p := range ps {
		need = need || len(p.EnvFiles) > 0
	}
	if !need {
		return nil
	}
	so, se, code, err := sshExec(ctx, m, []string{"profile", "ls", "--json"}, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("profile ls exit %d: %s", code, firstLine(se, "no output"))
	}
	var views []ProfileView
	if err := json.Unmarshal(so, &views); err != nil {
		return errors.New("profile ls: bad output")
	}
	remote := map[string]ProfileView{}
	for _, v := range views {
		remote[v.Name] = v
	}
	for _, name := range sortedKeys(ps) {
		if len(ps[name].EnvFiles) == 0 {
			continue
		}
		for _, f := range remote[name].EnvFiles {
			if !f.Exists {
				r.say("missing key file %s (profile %s, env %s): copy it yourself", f.Path, name, f.Name)
			}
		}
	}
	return nil
}
