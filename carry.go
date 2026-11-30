package main

// carry: hand a session over to a new one (section 6 of
// docs/design/fleet-subcommands.md). It reuses the text, spawn, wait and
// send paths of the daemon API.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// carryIdleTimeout is how long carry waits for the new session to be idle.
var carryIdleTimeout = 60 * time.Second

func carryDir() string { return filepath.Join(homeDir(), "carry") }

// carryLine is the one line sent to the new session.
func carryLine(file, from string) string {
	return fmt.Sprintf("Read %s. It is the end of my previous session %q. Continue that work from there.", file, from)
}

// carryName picks a free session name for the new session.
func carryName(old string, taken map[string]bool) string {
	for i := 1; ; i++ {
		suffix := fmt.Sprintf("-c%d", i)
		base := old
		if max := 32 - len(suffix); len(base) > max {
			base = base[:max]
		}
		n := base + suffix
		if !taken[n] && checkName(n) == nil {
			return n
		}
	}
}

// writeCarryFile creates ~/.agentproxy/carry/<name>.md with the transcript. The
// file is new (O_EXCL: never an existing file or a symlink) and private from
// the first byte. When the name is taken it uses <name>-2.md, <name>-3.md ...
// It returns the absolute path that was really created.
func writeCarryFile(name, tail string) (string, error) {
	dir, err := filepath.Abs(carryDir())
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	data := []byte(strings.TrimRight(tail, "\n") + "\n")
	for i := 1; i <= 100; i++ {
		base := name + ".md"
		if i > 1 {
			base = fmt.Sprintf("%s-%d.md", name, i)
		}
		p := filepath.Join(dir, base)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			os.Remove(p)
			return "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(p)
			return "", err
		}
		return p, nil
	}
	return "", fmt.Errorf("no free file name for %s in %s", name, dir)
}

func fetchText(c *client, name string, lines int) (string, error) {
	var s string
	err := c.do("GET", fmt.Sprintf("/v1/sessions/%s/text?lines=%d", url.PathEscape(name), lines), nil, &s)
	return s, err
}

func cmdCarry(args []string) error {
	fl, pos := splitFlags(args, map[string]bool{"kill-old": true})
	fs := flag.NewFlagSet("carry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lines := fs.Int("lines", 400, "lines of the old session to carry")
	profile := fs.String("profile", "", "launch profile for the new session (default: the old session's)")
	account := fs.String("account", "", "Claude account for the new session: auto|main|N (default: the old session's)")
	newName := fs.String("name", "", "name of the new session")
	killOld := fs.Bool("kill-old", false, "kill the old session after the line is sent")
	if err := fs.Parse(fl); err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: fleet-central carry NAME [--lines 400] [--profile P] [--account A] [--name NEW] [--kill-old]")
	}
	old := pos[0]
	c := newClient()

	var info SessionInfo
	if err := c.do("GET", "/v1/sessions/"+url.PathEscape(old), nil, &info); err != nil {
		return err
	}
	// 1. the plain-text tail, as `text --lines`
	tail, err := fetchText(c, old, *lines)
	if err != nil {
		return err
	}
	// Validate everything first: nothing is written until the name, the
	// profile and the account are known to be good.
	var list []SessionInfo
	if err := c.do("GET", "/v1/sessions", nil, &list); err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, s := range list {
		taken[s.Name] = true
	}
	name := *newName
	if name == "" {
		name = carryName(info.Name, taken)
	} else if err := checkName(name); err != nil {
		return err
	} else if taken[name] {
		return fmt.Errorf("session name %q already in use", name)
	}

	// the new session: the same profile or cmd, unless a flag changes it
	o := SpawnOpts{Name: name, Cwd: info.Cwd, Origin: "carry"}
	switch {
	case *profile != "":
		o.Profile = *profile
	case info.Profile != "":
		o.Profile = info.Profile
	default:
		o.Cmd = info.Cmd
	}
	// The profile is not checked here: the daemon resolves it from its own
	// profiles file (AGENTPROXY_SOCK may point to a daemon with another
	// AGENTPROXY_HOME) and rejects an unknown one; then the transcript is removed.
	// The old account goes with the old profile only: a new profile may use
	// another login (and another config dir).
	acct := *account
	if acct == "" && (*profile == "" || *profile == info.Profile) {
		acct = info.Account
	}
	if acct != "" {
		if err := applyAccount(&o, acct); err != nil {
			return err
		}
	}
	if err := requireDaemonFeatures(c, o); err != nil {
		return err
	}

	// 2. the file: absolute, created exclusively, mode 0600
	file, err := writeCarryFile(name, tail)
	if err != nil {
		return err
	}

	// 3. spawn
	var ni SessionInfo
	if err := c.do("POST", "/v1/sessions", o, &ni); err != nil {
		os.Remove(file) // a transcript for a session that never started
		return err
	}

	// 4. wait until it is idle
	if err := c.do("POST", "/v1/sessions/"+url.PathEscape(ni.ID)+"/wait",
		Cmd{Until: "idle", TimeoutMs: int(carryIdleTimeout.Milliseconds())}, &SessionInfo{}); err != nil {
		return fmt.Errorf("new session %s (%s) is not idle: %w (the context file is %s)", ni.Name, ni.ID, err, file)
	}

	// 5. one line, submitted
	if err := c.do("POST", "/v1/sessions/"+url.PathEscape(ni.ID)+"/input",
		Cmd{Text: carryLine(file, info.Name), Submit: true}, nil); err != nil {
		return fmt.Errorf("new session %s (%s): send failed: %w (the context file is %s)", ni.Name, ni.ID, err, file)
	}
	if *killOld {
		if err := c.do("POST", "/v1/sessions/"+url.PathEscape(info.ID)+"/kill", Cmd{}, nil); err != nil {
			return fmt.Errorf("kill %s: %w", info.Name, err)
		}
	}
	fmt.Fprintf(outW, "carried %s -> %s (%s), file %s\n", info.Name, ni.Name, ni.ID, file)
	return nil
}
