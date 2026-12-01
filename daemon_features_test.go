package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// oldDaemon is a daemon from before the profile, account and unset fields:
// its health has no "features" and it ignores those fields on spawn.
func oldDaemon(t *testing.T, healthJSON string) *atomic.Int32 {
	t.Helper()
	var posts atomic.Int32
	useHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/health":
			w.Write([]byte(healthJSON))
		case r.Method == "POST" && r.URL.Path == "/v1/sessions":
			posts.Add(1)
			w.Write([]byte(`{"id":"s1","name":"x"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	return &posts
}

func TestSpawnRefusesOldDaemonForProfileAccountUnset(t *testing.T) {
	_, home := setHome(t)
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	posts := oldDaemon(t, `{"ok":true,"version":"v0.4.0"}`)
	capture(t)
	for _, args := range [][]string{
		{"--profile", "shell"},
		{"--account", "main", "--", "sh"},
	} {
		err := cmdRun(args, false)
		if err == nil || !strings.Contains(err.Error(), "the running daemon (v0.4.0) is too old for") ||
			!strings.Contains(err.Error(), "restart it when its sessions are done (pkill -f 'fleet-central serve'; fleet-central serve --daemon ...)") {
			t.Errorf("%v: err = %v", args, err)
		}
	}
	if n := posts.Load(); n != 0 {
		t.Errorf("a spawn reached the old daemon %d times", n)
	}
	// a plain spawn still works against the old daemon
	if err := cmdRun([]string{"--", "sh"}, false); err != nil {
		t.Errorf("plain spawn: %v", err)
	}
	if n := posts.Load(); n != 1 {
		t.Errorf("plain spawn posts = %d", n)
	}
}

func TestSpawnAllowsDaemonWithFeatures(t *testing.T) {
	_, home := setHome(t)
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	posts := oldDaemon(t, `{"ok":true,"version":"v0.5.0","features":["profiles","account","unset"]}`)
	capture(t)
	if err := cmdRun([]string{"--profile", "shell"}, false); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 1 {
		t.Error("the spawn did not reach the daemon")
	}
	// a daemon with only some features is refused for the missing one
	oldDaemon(t, `{"ok":true,"version":"v0.5.0","features":["profiles"]}`)
	err := cmdRun([]string{"--profile", "shell", "--env", "A=B", "--account", "main"}, false)
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("err = %v", err)
	}
}

func TestHealthReportsFeatures(t *testing.T) {
	m := NewManager(Config{})
	srv := useDaemon(t, m)
	resp, err := http.Get(srv.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var h struct {
		Version  string   `json:"version"`
		Features []string `json:"features"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatal(err)
	}
	if h.Version != version || strings.Join(h.Features, ",") != "profiles,account,unset,mirror_skip,viewer" {
		t.Errorf("health = %+v", h)
	}
}
