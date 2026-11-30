package main

// Helpers for the fleet subcommand tests (docs/design/fleet-subcommands.md,
// section 8). The programs the code calls (ssh, security, the usage URL, the
// child process) are all faked through seams, so these run on every OS.

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// syncBuf is a bytes.Buffer that daemon goroutines can write to under -race.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// setHome points AGENTPROXY_HOME and the user's home at fresh folders.
func setHome(t *testing.T) (agentHome, home string) {
	t.Helper()
	home = t.TempDir()
	agentHome = filepath.Join(home, ".agentproxy")
	if err := os.MkdirAll(agentHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTPROXY_HOME", agentHome)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	oldHome := userHome
	userHome = func() string { return home }
	t.Cleanup(func() { userHome = oldHome })
	return agentHome, home
}

// capture replaces outW and errW.
func capture(t *testing.T) (out, errb *syncBuf) {
	t.Helper()
	out, errb = &syncBuf{}, &syncBuf{}
	oo, oe := outW, errW
	outW, errW = out, errb
	t.Cleanup(func() { outW, errW = oo, oe })
	return out, errb
}

// captureLog collects everything the log package writes.
func captureLog(t *testing.T) *syncBuf {
	t.Helper()
	b := &syncBuf{}
	old := log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(old) })
	return b
}

type procCall struct {
	argv []string
	dir  string
	env  []string
	fp   *fakeProc
}

type procLog struct {
	mu    sync.Mutex
	calls []procCall
}

func (p *procLog) all() []procCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]procCall(nil), p.calls...)
}

func (p *procLog) last(t *testing.T) procCall {
	t.Helper()
	c := p.all()
	if len(c) == 0 {
		t.Fatal("no process was started")
	}
	return c[len(c)-1]
}

func (c procCall) envValue(k string) (string, bool) {
	for _, kv := range c.env {
		if v, ok := strings.CutPrefix(kv, k+"="); ok {
			return v, true
		}
	}
	return "", false
}

// fakeStart replaces startProcess for the whole test and records each start.
// mk (optional) makes the process; the default is a plain fakeProc.
func fakeStart(t *testing.T, mk func(argv []string) procIO) *procLog {
	t.Helper()
	pl := &procLog{}
	old := startProcess
	startProcess = func(argv []string, dir string, env []string, _, _ uint16) (procIO, error) {
		var p procIO
		fp := newFakeProc()
		p = fp
		if mk != nil {
			p = mk(argv)
			if f, ok := p.(interface{ fake() *fakeProc }); ok {
				fp = f.fake()
			}
		}
		pl.mu.Lock()
		pl.calls = append(pl.calls, procCall{argv: argv, dir: dir, env: env, fp: fp})
		pl.mu.Unlock()
		return p, nil
	}
	t.Cleanup(func() { startProcess = old })
	return pl
}

// useDaemon serves the API of m on a test server and points the CLI client
// at it (through the unix-socket-free newClient seam).
func useDaemon(t *testing.T, m *Manager) *httptest.Server {
	t.Helper()
	api := &API{m: m, token: "t"}
	return useHandler(t, logRequests(api.Handler(false)))
}

func useHandler(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	old := newClient
	newClient = func() *client {
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
		}}
		return &client{hc: &http.Client{Transport: tr}}
	}
	t.Cleanup(func() { newClient = old; srv.Close() })
	return srv
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func setVersion(t *testing.T, v string) {
	t.Helper()
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

func readFileT(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func getenvT(k string) string { return os.Getenv(k) }

// assertPrivate checks mode 0600 (Windows has no unix modes).
func assertPrivate(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %v, want 0600", path, st.Mode().Perm())
	}
}

const (
	runtimeOS   = runtime.GOOS
	runtimeArch = runtime.GOARCH
)

func (f *fakeProc) fake() *fakeProc { return f }
