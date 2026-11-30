package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func sessionsJSON(t *testing.T, list []SessionInfo) string {
	t.Helper()
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func listHandler(body string, code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(code)
		w.Write([]byte(body))
	})
}

func TestStatusOrderUnreachableAndJSONShape(t *testing.T) {
	setHome(t)
	now := time.Now()
	local := []SessionInfo{
		{ID: "s1", Name: "idle-a", Status: "idle", Source: "heuristic", Created: now.Add(-time.Hour), Cmd: []string{"codex"}},
		{ID: "s2", Name: "done", Status: "idle", Exited: true, Created: now.Add(-2 * time.Hour), Cmd: []string{"sh"}},
		{ID: "s3", Name: "busy", Status: "working", Account: "2", Clients: 1, Created: now.Add(-time.Minute), Cmd: []string{"claude", "--x"}},
	}
	useHandler(t, listHandler(sessionsJSON(t, local), 200))
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}, {Name: "down", SSH: "down"}, {Name: "win", SSH: "win", OS: "windows"}})
	fakeSSH(t, func(c sshCall) sshReply {
		switch c.target {
		case "pika":
			if r := execOf(t, c); strings.Join(r.Argv, " ") != "ls --json" {
				t.Errorf("remote argv: %v", r.Argv)
			}
			return sshReply{out: sessionsJSON(t, []SessionInfo{
				{ID: "s4", Name: "stuck", Status: "blocked", Source: "osc", Created: now.Add(-time.Hour), Cmd: []string{"claude"}},
				{ID: "s5", Name: "w2", Status: "working", Created: now.Add(-time.Hour), Cmd: []string{"claude"}},
			})}
		case "down":
			return sshReply{err: "ssh: connect to host down port 22: Operation timed out", code: 255}
		}
		return sshReply{out: `[]`}
	})
	out, _ := capture(t)

	if err := cmdStatus([]string{"--all", "--json"}); err != nil {
		t.Fatalf("one machine down must not fail the command: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out.String()), &rows); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r["machine"].(string)+"/"+r["status"].(string))
	}
	// blocked, working (local first, then pika), idle, exited, then unreachable
	want := "pika/blocked local/working pika/working local/idle local/exited down/unreachable"
	if strings.Join(order, " ") != want {
		t.Errorf("order:\n got %s\nwant %s", strings.Join(order, " "), want)
	}
	// the keys of the JSON shape (row 0 is the blocked pika session; account is omitted when empty)
	for _, key := range []string{"machine", "name", "id", "status", "source", "account", "clients", "age_seconds", "cmd"} {
		if _, ok := rows[0][key]; !ok && key != "account" {
			t.Errorf("row 0 lacks key %q: %v", key, rows[0])
		}
	}
	busy := rows[1]
	for key, want := range map[string]any{"machine": "local", "name": "busy", "id": "s3", "status": "working", "account": "2", "clients": float64(1)} {
		if busy[key] != want {
			t.Errorf("busy[%s] = %v, want %v", key, busy[key], want)
		}
	}
	if age, _ := busy["age_seconds"].(float64); age < 59 || age > 70 {
		t.Errorf("age_seconds = %v", busy["age_seconds"])
	}
	if cmd, _ := busy["cmd"].([]any); len(cmd) != 2 {
		t.Errorf("cmd = %v", busy["cmd"])
	}
	down := rows[5]
	if down["machine"] != "down" || down["status"] != "unreachable" || !strings.Contains(down["error"].(string), "Operation timed out") {
		t.Errorf("unreachable row: %v", down)
	}
	if _, ok := rows[0]["error"]; ok {
		t.Error("only unreachable rows have an error")
	}

	out.b.Reset()
	if err := cmdStatus([]string{"--all"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if strings.Join(strings.Fields(lines[0]), " ") != "MACHINE NAME STATUS SOURCE ACCOUNT CLIENTS AGE CMD" {
		t.Errorf("header: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "pika") || !strings.Contains(lines[1], "stuck") || !strings.Contains(lines[len(lines)-1], "unreachable") {
		t.Errorf("table:\n%s", out.String())
	}

	// without --all: only this machine, and ssh is never called
	out.b.Reset()
	if err := cmdStatus(nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "pika") || strings.Contains(out.String(), "down") || !strings.Contains(out.String(), "busy") {
		t.Errorf("local only:\n%s", out.String())
	}
}

func TestStatusExitCode(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}})
	useHandler(t, listHandler(`{"error":"daemon down"}`, 500))
	fakeSSH(t, func(sshCall) sshReply { return sshReply{err: "nope", code: 255} })
	out, _ := capture(t)
	err := cmdStatus([]string{"--all"})
	var ee errExit
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("every machine fails: want exit 1, got %v", err)
	}
	if strings.Count(out.String(), "unreachable") != 2 {
		t.Errorf("both rows must show:\n%s", out.String())
	}
	// this machine alone failing: exit 1; one remote answering: exit 0
	fakeSSH(t, func(sshCall) sshReply { return sshReply{out: `[]`} })
	if err := cmdStatus([]string{"--all"}); err != nil {
		t.Errorf("one machine answered: %v", err)
	}
}

func TestStatusRemoteTimeout(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "slow", SSH: "slow"}})
	useHandler(t, listHandler(`[]`, 200))
	release := make(chan struct{})
	var inflight sync.WaitGroup
	inflight.Add(1)
	fakeSSH(t, func(sshCall) sshReply { defer inflight.Done(); <-release; return sshReply{} })
	old := statusTimeout
	statusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { statusTimeout = old })
	out, _ := capture(t)
	if err := cmdStatus([]string{"--all", "--json"}); err != nil {
		t.Fatal(err)
	}
	close(release)
	inflight.Wait() // the slow ssh call ends before the fake is removed
	if !strings.Contains(out.String(), "no answer in") || !strings.Contains(out.String(), "unreachable") {
		t.Errorf("timeout row missing:\n%s", out.String())
	}
}

func TestStatusTimeoutCancelsSSHAndLocalProbe(t *testing.T) {
	setHome(t)
	old := statusTimeout
	statusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { statusTimeout = old })

	// the fake ssh blocks until its context is cancelled (a real ssh would be killed)
	canceled := make(chan struct{}, 1)
	oldSSH := runSSH
	runSSH = func(ctx context.Context, target string, tty bool, stdin []byte, args ...string) ([]byte, []byte, int, error) {
		select {
		case <-ctx.Done():
			canceled <- struct{}{}
			return nil, nil, -1, ctx.Err()
		case <-time.After(3 * time.Second):
			return []byte(`[]`), nil, 0, nil
		}
	}
	t.Cleanup(func() { runSSH = oldSSH })
	start := time.Now()
	_, err := remoteStatus(Machine{Name: "slow", SSH: "slow"})
	if err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("the ssh process was not cancelled after the timeout")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("remoteStatus did not return at the timeout")
	}

	// the local probe has a deadline too, and the request is cancelled
	gone := make(chan struct{}, 1)
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			gone <- struct{}{}
		case <-time.After(3 * time.Second):
		}
	}))
	start = time.Now()
	rows, total, failed, err := collectStatus(false, time.Now())
	if err != nil || total != 1 || failed != 1 || len(rows) != 1 || rows[0].Status != "unreachable" {
		t.Fatalf("rows=%v failed=%d err=%v", rows, failed, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("the local probe has no deadline")
	}
	select {
	case <-gone:
	case <-time.After(time.Second):
		t.Error("the local request was not cancelled")
	}
}
