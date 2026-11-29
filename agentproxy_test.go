package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MikeChongCan/agent-proxy/internal/ws"
)

func newTestServer(t *testing.T) (*Manager, *httptest.Server) {
	t.Helper()
	m := NewManager(Config{Scrollback: 1 << 20, IdleAfter: 500 * time.Millisecond, Mirror: "none"})
	api := &API{m: m, token: "secret"}
	srv := httptest.NewServer(api.Handler(true))
	t.Cleanup(func() {
		for _, s := range m.List() {
			_ = m.Remove(s.ID)
		}
		srv.Close()
	})
	return m, srv
}

func dialAttach(t *testing.T, srv *httptest.Server, name, q string) *ws.Conn {
	t.Helper()
	host := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ws.Dial(conn, host, "/v1/sessions/"+name+"/attach?token=secret"+q, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// readUntil collects binary frames until want appears.
func readUntil(t *testing.T, c *ws.Conn, want string, d time.Duration) string {
	t.Helper()
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if op == ws.OpBin {
				buf.Write(data)
				if strings.Contains(buf.String(), want) {
					return
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("timeout waiting for %q; got %q", want, buf.String())
	}
	return buf.String()
}

func TestTwoClientsShareOneSession(t *testing.T) {
	needUnixShell(t)
	m, srv := newTestServer(t)
	s, err := m.Spawn(SpawnOpts{Name: "sh", Cmd: []string{"bash", "--norc", "--noprofile", "-i"}, Env: map[string]string{"PS1": "$ "}})
	if err != nil {
		t.Fatal(err)
	}
	a := dialAttach(t, srv, "sh", "&cols=100&rows=30") // e.g. a herdr pane
	b := dialAttach(t, srv, "sh", "&passive=1")        // e.g. Rex

	// A types, B sees it.
	if err := a.WriteBinary([]byte("echo from-A-$((1+1))\r")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, b, "from-A-2", 5*time.Second)
	// B types, A sees it.
	_ = b.WriteBinary([]byte("echo from-B-$((2+2))\r"))
	readUntil(t, a, "from-B-4", 5*time.Second)

	if info := s.Info(); info.Cols != 100 || info.Rows != 30 {
		t.Fatalf("resize from active client not applied: %dx%d", info.Cols, info.Rows)
	}
	// passive client never resizes
	_ = b.WriteText([]byte(`{"type":"resize","cols":10,"rows":5}`))
	time.Sleep(100 * time.Millisecond)
	if info := s.Info(); info.Cols != 100 {
		t.Fatalf("passive client resized session")
	}
}

func TestHTTPInputTextWaitAndAuth(t *testing.T) {
	needUnixShell(t)
	m, srv := newTestServer(t)
	if _, err := m.Spawn(SpawnOpts{Name: "w", Cmd: []string{"bash", "--norc", "--noprofile", "-i"}}); err != nil {
		t.Fatal(err)
	}
	resp, _ := http.Get(srv.URL + "/v1/sessions")
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	post := func(path, body string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := post("/v1/sessions/w/input", `{"text":"echo marker-$((20+22)); sleep 1; echo after","submit":true}`); r.StatusCode != 200 {
		t.Fatalf("input: %d", r.StatusCode)
	}
	r := post("/v1/sessions/w/wait", `{"until":"idle","timeout_ms":8000}`)
	var info SessionInfo
	_ = json.NewDecoder(r.Body).Decode(&info)
	if info.Status != "idle" {
		t.Fatalf("wait: status=%s", info.Status)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1/sessions/w/text?lines=10", nil)
	req.Header.Set("Authorization", "Bearer secret")
	tr, _ := http.DefaultClient.Do(req)
	var b bytes.Buffer
	b.ReadFrom(tr.Body)
	if !strings.Contains(b.String(), "marker-42") || !strings.Contains(b.String(), "after") {
		t.Fatalf("text missing output: %q", b.String())
	}
	if strings.Contains(b.String(), "\x1b") {
		t.Fatalf("text contains escapes: %q", b.String())
	}
}

func TestOSCStatusAndExit(t *testing.T) {
	needUnixShell(t)
	m, srv := newTestServer(t)
	s, err := m.Spawn(SpawnOpts{Name: "osc", Cmd: []string{"sh", "-c", `printf '\033]7501;state=blocked:app=demo\033\\'; sleep 1; exit 3`}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if st := s.Info().Status; st != "blocked" {
		t.Fatalf("OSC 7501 status not picked up: %s", st)
	}
	c := dialAttach(t, srv, "osc", "&passive=1")
	deadline := time.After(5 * time.Second)
	for {
		ch := make(chan []byte, 1)
		go func() {
			op, data, err := c.ReadMessage()
			if err != nil || op != ws.OpText {
				ch <- nil
				return
			}
			ch <- data
		}()
		select {
		case data := <-ch:
			if data != nil && strings.Contains(string(data), `"exit"`) {
				if !strings.Contains(string(data), `"code":3`) {
					t.Fatalf("bad exit msg %s", data)
				}
				return
			}
		case <-deadline:
			t.Fatal("no exit message")
		}
	}
}

func TestRexUplink(t *testing.T) {
	needUnixShell(t)
	m := NewManager(Config{Scrollback: 1 << 20, IdleAfter: time.Second, Mirror: "none"})
	msgs := make(chan map[string]any, 1000)
	var rex *ws.Conn
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rextok" {
			http.Error(w, "nope", 401)
			return
		}
		c, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		rex = c
		close(ready)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var mm map[string]any
			_ = json.Unmarshal(data, &mm)
			msgs <- mm
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runUplink(ctx, m, "ws"+strings.TrimPrefix(srv.URL, "http")+"/agents", "rextok")
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("uplink never connected")
	}
	expect := func(pred func(map[string]any) bool, what string) map[string]any {
		to := time.After(6 * time.Second)
		for {
			select {
			case mm := <-msgs:
				if pred(mm) {
					return mm
				}
			case <-to:
				t.Fatalf("timeout waiting for %s", what)
			}
		}
	}
	expect(func(mm map[string]any) bool { return mm["type"] == "hello" }, "hello")
	_ = rex.WriteText([]byte(`{"type":"spawn","req":"r1","spawn":{"name":"rx","cmd":["bash","--norc","--noprofile","-i"]}}`))
	res := expect(func(mm map[string]any) bool { return mm["type"] == "result" && mm["req"] == "r1" }, "spawn result")
	if res["error"] != nil {
		t.Fatalf("spawn error: %v", res["error"])
	}
	if o := res["result"].(map[string]any)["origin"]; o != "rex" {
		t.Fatalf("origin = %v", o)
	}
	_ = rex.WriteText([]byte(`{"type":"input","req":"r2","id":"rx","text":"echo rex-says-$((3*3))","submit":true}`))
	var got strings.Builder
	expect(func(mm map[string]any) bool {
		if mm["type"] == "output" && mm["id"] != nil {
			b, _ := base64.StdEncoding.DecodeString(mm["data_b64"].(string))
			got.Write(b)
		}
		return strings.Contains(got.String(), "rex-says-9")
	}, "output via uplink")
	for _, s := range m.List() {
		_ = m.Remove(s.ID)
	}
}

func TestKeysAndStrip(t *testing.T) {
	for k, want := range map[string]string{"enter": "\r", "ctrl+c": "\x03", "esc": "\x1b", "shift+tab": "\x1b[Z", "up": "\x1b[A", "x": "x"} {
		b, err := keyBytes(k)
		if err != nil || string(b) != want {
			t.Errorf("key %s => %q %v", k, b, err)
		}
	}
	in := "\x1b[1;32mhi\x1b[0m\x1b]0;title\x07 there\r\nnext\x1b[2Cword"
	if got := stripANSI([]byte(in)); got != "hi there\nnext word" {
		t.Errorf("strip = %q", got)
	}
	if id := findPaneID([]byte(`{"result":{"tab":{"tab_id":"w1:t2"},"root_pane":{"pane_id":"w1:p7"}}}`)); id != "w1:p7" {
		t.Errorf("findPaneID = %q", id)
	}
	r := newRing(8)
	r.Write([]byte("abcdefghijkl"))
	if string(r.Tail(0)) != "efghijkl" || string(r.Tail(3)) != "jkl" {
		t.Errorf("ring tail %q", r.Tail(0))
	}
	_ = os.Getenv
}

func fakeRunCmd(t *testing.T, lsJSON string) *[][]string {
	t.Helper()
	var calls [][]string
	oldCmd, oldOut := runCmd, runOut
	fake := func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "ls" {
			return []byte(lsJSON), nil
		}
		return []byte("{}"), nil
	}
	runCmd, runOut = fake, fake
	t.Cleanup(func() { runCmd, runOut = oldCmd, oldOut })
	return &calls
}

func TestRexMirrorCreatesSessionWhenMissing(t *testing.T) {
	t.Setenv("AGENTPROXY_SOCK", "")
	t.Setenv("AGENTPROXY_HOME", "")
	calls := fakeRunCmd(t, `{"sessions":[{"session_id":"session:1","label":"other"}]}`)
	if err := rexOpen("rex", "agentproxy", "/bin/ap", "rev", "/w"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join((*calls)[1], " ")
	want := "rex new agentproxy --window rev --shell=none -c /w -- /bin/ap attach rev"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestRexMirrorAddsWindowToExistingSession(t *testing.T) {
	t.Setenv("AGENTPROXY_SOCK", "")
	t.Setenv("AGENTPROXY_HOME", "")
	calls := fakeRunCmd(t, `{"sessions":[{"session_id":"session:9","label":"agentproxy"}]}`)
	if err := rexOpen("", "", "/bin/ap", "rev", ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join((*calls)[1], " ")
	want := "rex window new -s session:9 rev --focus=false --shell=none -- /bin/ap attach rev"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestHCMirrorUsesAbsolutePathAndPassesSocket(t *testing.T) {
	t.Setenv("AGENTPROXY_HOME", "/tmp/aph")
	t.Setenv("AGENTPROXY_SOCK", "")
	calls := fakeRunCmd(t, "")
	if err := hcOpen("hc", "/bin/ap", "rev"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join((*calls)[0], " ")
	want := "hc run --bg --name rev env AGENTPROXY_SOCK=/tmp/aph/agentproxy.sock /bin/ap attach rev"
	if runtime.GOOS == "windows" {
		want = "hc run --bg --name rev /bin/ap attach --sock " + filepath.Join("/tmp/aph", "agentproxy.sock") + " rev"
	}
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestCheckSockPath(t *testing.T) {
	if err := checkSockPath("/tmp/a.sock"); err != nil {
		t.Errorf("short path rejected: %v", err)
	}
	if err := checkSockPath("/" + strings.Repeat("x", 120)); err == nil {
		t.Error("long path accepted")
	}
}

func TestChildEnvDropsParentSessionMarkers(t *testing.T) {
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("REX_BLOCK", "b1")
	t.Setenv("KEEP_ME", "yes")
	env := strings.Join(childEnv(SpawnOpts{Name: "x"}, "s1"), "\n")
	for _, k := range []string{"CLAUDE_CODE_CHILD_SESSION=", "CLAUDECODE=", "REX_BLOCK="} {
		if strings.Contains(env, "\n"+k) || strings.HasPrefix(env, k) {
			t.Errorf("%s not dropped", k)
		}
	}
	if !strings.Contains(env, "KEEP_ME=yes") {
		t.Error("KEEP_ME dropped")
	}
}

// needUnixShell skips tests that drive bash or sh on a unix PTY.
func needUnixShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a unix shell; see TestWindowsConPTY")
	}
}
