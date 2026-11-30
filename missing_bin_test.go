package main

import (
	"errors"
	"strings"
	"testing"
)

// S9: only a remote CLI that failed to launch is "missing". A failure inside
// __exec (a child that is not installed, any other error) passes through.
func TestMissingBinaryOnlyWhenTheCLIItselfIsMissing(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{
		{Name: "pika", SSH: "pika"},
		{Name: "win", SSH: "win", OS: "windows"},
		{Name: "opt", SSH: "opt", Bin: "/opt/fc/fleet-central"},
	})
	capture(t)
	missing := map[string]struct {
		host string
		r    sshReply
	}{
		"bash":      {"pika", sshReply{err: "bash: fleet-central: command not found\n", code: 127}},
		"zsh":       {"pika", sshReply{err: "zsh:1: command not found: fleet-central\n", code: 127}},
		"dash":      {"pika", sshReply{err: "sh: 1: fleet-central: not found\n", code: 127}},
		"cmd":       {"win", sshReply{err: "'fleet-central' is not recognized as an internal or external command,\r\noperable program or batch file.\r\n", code: 1}},
		"cmd 9009":  {"win", sshReply{err: "'fleet-central' is not recognized as an internal or external command,\r\noperable program or batch file.\r\n", code: 49}},
		"bin path":  {"opt", sshReply{err: "bash: /opt/fc/fleet-central: No such file or directory\n", code: 127}},
		"bin path2": {"opt", sshReply{err: "sh: 1: /opt/fc/fleet-central: not found\n", code: 127}},
	}
	for name, c := range missing {
		fakeSSH(t, func(sshCall) sshReply { return c.r })
		err := runOn(c.host, "ls", nil)
		var mb *missingBinErr
		if !errors.As(err, &mb) {
			t.Errorf("%s: err = %v, want a missing-binary error", name, err)
		}
	}
	// the CLI ran and the command inside failed: stdout, stderr and the exit
	// code pass through, with no "not found on" error
	passthrough := map[string]struct {
		host string
		r    sshReply
	}{
		"child missing":      {"pika", sshReply{out: "partial\n", err: "start [claude]: exec: \"claude\": executable file not found in $PATH\nclaude: command not found\n", code: 127}},
		"child missing, cmd": {"win", sshReply{err: "'claude' is not recognized as an internal or external command\r\n", code: 1}},
		"other error":        {"pika", sshReply{err: "fleet-central: daemon not reachable (command not found?)\n", code: 1}},
		"127 other":          {"pika", sshReply{err: "fleet-central: something else\n", code: 127}},
	}
	for name, c := range passthrough {
		fakeSSH(t, func(sshCall) sshReply { return c.r })
		out, errb := capture(t)
		err := runOn(c.host, "spawn", []string{"--", "claude"})
		var ee errExit
		if !errors.As(err, &ee) || ee.Code != c.r.code {
			t.Errorf("%s: err = %v, want exit %d", name, err, c.r.code)
		}
		if out.String() != c.r.out || errb.String() != c.r.err {
			t.Errorf("%s: output not passed through: out=%q err=%q", name, out.String(), errb.String())
		}
		if err != nil && strings.Contains(err.Error(), "not found on") {
			t.Errorf("%s: wrongly reported as a missing fleet-central: %v", name, err)
		}
	}
}
