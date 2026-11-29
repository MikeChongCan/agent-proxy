package main

import (
	"strings"
	"testing"
)

func TestExtractOnPerCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		in   []string
		host string
		rest []string
	}{
		{"spawn", []string{"--on", "pika", "--", "sh", "--on", "x"}, "pika", []string{"--", "sh", "--on", "x"}},
		{"spawn", []string{"sh", "--on", "pika"}, "", []string{"sh", "--on", "pika"}},
		{"spawn", []string{"--name", "n", "--on=pika", "sh", "-on", "x"}, "pika", []string{"--name", "n", "sh", "-on", "x"}},
		{"spawn", []string{"--env", "A=B", "--profile", "p", "--on", "m"}, "m", []string{"--env", "A=B", "--profile", "p"}},
		{"spawn", []string{"--name", "--on", "--on", "m"}, "m", []string{"--name", "--on"}}, // a flag value is never read as a flag
		{"run", []string{"--on", "pika", "claude", "--on", "x"}, "pika", []string{"claude", "--on", "x"}},
		{"send", []string{"NAME", "--on", "pika", "hi"}, "pika", []string{"NAME", "hi"}},
		{"send", []string{"--on", "pika", "NAME", "--submit", "hi"}, "pika", []string{"NAME", "--submit", "hi"}},
		{"send", []string{"NAME", "hi", "--on", "pika"}, "", []string{"NAME", "hi", "--on", "pika"}},
		{"send", []string{"NAME", "--keys", "--on", "--on", "pika"}, "pika", []string{"NAME", "--keys", "--on"}},
		{"ls", []string{"--json", "--on", "pika"}, "pika", []string{"--json"}},
		{"profile", []string{"--json", "ls", "--on=pika"}, "pika", []string{"--json", "ls"}},
		{"text", []string{"NAME", "--lines", "5", "--on", "pika"}, "pika", []string{"NAME", "--lines", "5"}},
		{"text", []string{"NAME", "--", "--on", "pika"}, "", []string{"NAME", "--", "--on", "pika"}},
	} {
		host, rest, err := extractOn(tc.cmd, tc.in)
		if err != nil || host != tc.host || strings.Join(rest, "\x00") != strings.Join(tc.rest, "\x00") {
			t.Errorf("extractOn(%s, %q) = %q %q %v; want %q %q", tc.cmd, tc.in, host, rest, err, tc.host, tc.rest)
		}
	}
	if _, _, err := extractOn("spawn", []string{"--on"}); err == nil {
		t.Error("--on without a name must fail")
	}
}
