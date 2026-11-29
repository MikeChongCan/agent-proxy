package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Round 2, S2: the version probe must use the machine's env (the same path as
// __exec), or a machine with its own AGENTPROXY_HOME/SOCK is probed against the
// default socket and a stale daemon goes unseen.
func TestSyncProbeUsesMachineEnvAndSeesStaleDaemon(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	env := map[string]string{"AGENTPROXY_HOME": "/srv/fc2", "AGENTPROXY_SOCK": "/srv/fc2/s.sock"}
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux", Env: env}})
	ssh := fakeSSH(t, func(c sshCall) sshReply {
		// the default socket has no daemon; the configured one has a stale daemon
		if len(c.args) == 3 && c.args[1] == "version" {
			return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":""}`}
		}
		r := execOf(t, c)
		if strings.Join(r.Argv, " ") != "version --json" || r.Env["AGENTPROXY_SOCK"] != "/srv/fc2/s.sock" {
			t.Errorf("unexpected exec: %+v", r)
		}
		return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":"v1.0.0"}`}
	})
	out, _ := capture(t)
	err := cmdSync([]string{"--check"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 1 || !strings.Contains(out.String(), "pika: ok v1.2.3 (daemon v1.0.0: restart needed)") {
		t.Errorf("stale daemon behind a configured socket must be drift: %v\n%s", err, out.String())
	}
	if len(ssh.all()) == 0 {
		t.Error("no ssh call")
	}
}

// A failed probe is not "no daemon".
func TestVersionJSONDistinguishesNoDaemonFromFailedProbe(t *testing.T) {
	setHome(t)
	out, _ := capture(t)
	get := func() map[string]string {
		t.Helper()
		out.b.Reset()
		if err := dispatch("version", []string{"--json"}); err != nil {
			t.Fatal(err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(out.String()), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// nothing listens (socket absent / refused): no daemon, no error
	if m := get(); m["daemon"] != "" || m["daemon_error"] != "" {
		t.Errorf("no daemon: %v", m)
	}
	// a daemon that answers garbage: a failed probe
	srv := useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not json")) }))
	if m := get(); m["daemon"] != "" || m["daemon_error"] == "" {
		t.Errorf("bad health JSON: %v", m)
	}
	srv.Close()
	// a daemon that does not answer in time: a failed probe
	old := daemonProbeTimeout
	daemonProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { daemonProbeTimeout = old })
	done := make(chan struct{})
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(func() { close(done) })
	if m := get(); m["daemon"] != "" || m["daemon_error"] == "" {
		t.Errorf("timeout: %v", m)
	}
}

func TestSyncTreatsFailedDaemonProbeAsDrift(t *testing.T) {
	setHome(t)
	setVersion(t, "v1.2.3")
	saveMachines([]Machine{{Name: "pika", SSH: "pika", OS: "linux"}})
	fakeSSH(t, func(c sshCall) sshReply {
		return sshReply{out: `{"version":"v1.2.3","os":"linux","arch":"amd64","daemon":"","daemon_error":"no answer in 1s"}`}
	})
	out, _ := capture(t)
	err := cmdSync([]string{"--check"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 1 || !strings.Contains(out.String(), "pika: ok v1.2.3 (daemon probe failed: no answer in 1s)") {
		t.Errorf("failed probe: %v\n%s", err, out.String())
	}
}
