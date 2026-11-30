package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// S7, G9: the words of the child command are never parsed. Run the real
// dispatch with a fake daemon and a fake ssh.
func TestOnIsNotParsedInChildCommand(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux"}})
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{out: "{}"} })
	var mu sync.Mutex
	var spawned []SpawnOpts
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/health":
			w.Write([]byte(`{"ok":true,"version":"v9","features":["profiles","account","unset"]}`))
		case r.Method == "POST" && r.URL.Path == "/v1/sessions":
			b, _ := io.ReadAll(r.Body)
			var o SpawnOpts
			json.Unmarshal(b, &o)
			mu.Lock()
			spawned = append(spawned, o)
			mu.Unlock()
			w.Write([]byte(`{"id":"s1","name":"x"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	capture(t)
	// the executable and its arguments, with --on in them: runs here, with the
	// argv untouched
	for _, args := range [][]string{
		{"claude", "--on", "pika"},
		{"--name", "n", "echo", "--on=pika", "x"},
		{"--", "echo", "--on", "pika"},
	} {
		spawned = nil
		if err := dispatch("spawn", args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		want := args
		if want[0] == "--name" {
			want = args[2:]
		} else if want[0] == "--" {
			want = args[1:]
		}
		if len(spawned) != 1 || strings.Join(spawned[0].Cmd, " ") != strings.Join(want, " ") {
			t.Errorf("%v: spawned %+v", args, spawned)
		}
	}
	if n := len(ssh.all()); n != 0 {
		t.Errorf("--on in the child command started %d ssh calls", n)
	}
	// --on among the flags before the command runs remotely, and the child
	// argv goes on as it is
	if err := dispatch("spawn", []string{"--on", "pika", "--profile", "shell", "--", "--on", "x"}); err != nil {
		t.Fatal(err)
	}
	calls := ssh.all()
	if len(calls) != 1 {
		t.Fatalf("ssh calls: %d", len(calls))
	}
	if got := strings.Join(execOf(t, calls[0]).Argv, " "); got != "spawn --profile shell -- --on x" {
		t.Errorf("remote argv = %q", got)
	}
}

// profile and account take their flags before the subcommand too, here and
// with --on.
func TestProfileAndAccountFlagBeforeSubcommand(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux"}})
	out, _ := capture(t)
	if err := dispatch("profile", []string{"--json", "ls"}); err != nil {
		t.Fatalf("profile --json ls: %v", err)
	}
	var views []ProfileView
	if err := json.Unmarshal([]byte(out.String()), &views); err != nil || len(views) == 0 {
		t.Errorf("profile --json ls output: %v %q", err, out.String())
	}
	out.b.Reset()
	if err := dispatch("account", []string{"--json", "ls"}); err != nil {
		t.Fatalf("account --json ls: %v", err)
	}
	var sts []AccountStatus
	if err := json.Unmarshal([]byte(out.String()), &sts); err != nil || len(sts) == 0 {
		t.Errorf("account --json ls output: %v %q", err, out.String())
	}
	ssh := fakeSSH(t, func(sshCall) sshReply { return sshReply{out: "[]"} })
	for _, args := range [][]string{{"--json", "ls", "--on", "pika"}, {"--on", "pika", "--json", "ls"}} {
		for _, cmd := range []string{"profile", "account"} {
			if err := dispatch(cmd, args); err != nil {
				t.Errorf("%s %v: %v", cmd, args, err)
			}
		}
	}
	for _, c := range ssh.all() {
		if a := strings.Join(execOf(t, c).Argv, " "); a != "profile --json ls" && a != "account --json ls" {
			t.Errorf("remote argv = %q", a)
		}
	}
	if len(ssh.all()) != 4 {
		t.Errorf("ssh calls = %d", len(ssh.all()))
	}
}
