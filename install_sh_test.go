package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeRelease writes <dir>/<name>.tar.gz holding <name>/<bin> (a shell script
// that prints say) and returns the checksums.txt line for it.
func fakeRelease(t *testing.T, dir, name, bin, say string) string {
	t.Helper()
	var buf strings.Builder
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "#!/bin/sh\necho " + say + " \"$@\"\n"
	tw.WriteHeader(&tar.Header{Name: name + "/" + bin, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
	tw.Write([]byte(body))
	tw.Close()
	gz.Close()
	if err := os.WriteFile(filepath.Join(dir, name+".tar.gz"), []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(buf.String()))
	return hex.EncodeToString(sum[:]) + "  " + name + ".tar.gz"
}

func runInstallSh(t *testing.T, baseURL string) (dir, out string, err error) {
	t.Helper()
	home := t.TempDir()
	dir = filepath.Join(home, "bin")
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = append(os.Environ(), "HOME="+home, "AGENTPROXY_BASE_URL="+baseURL, "AGENTPROXY_INSTALL_DIR="+dir, "AGENTPROXY_VERSION=v0.4.0")
	b, err := cmd.CombinedOutput()
	return dir, string(b), err
}

func needInstallTools(t *testing.T) (osName, arch string) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("install.sh is for macOS and Linux")
	}
	for _, tool := range []string{"sh", "curl", "tar", "install", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("install.sh knows amd64 and arm64")
	}
	return runtime.GOOS, runtime.GOARCH
}

// S6: v0.1.0 to v0.4.0 publish agent-proxy_* archives (binary agent-proxy).
// The installer tries fleet-central_* first and falls back on a 404.
func TestInstallShFallsBackToPreRenameArchive(t *testing.T) {
	osName, arch := needInstallTools(t)
	serve := t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(serve)))
	defer srv.Close()

	oldName := "agent-proxy_" + osName + "_" + arch
	newName := "fleet-central_" + osName + "_" + arch

	// v0.1.0 to v0.3.0: only agentproxy_<os>_<arch> (no dash), binary agentproxy
	undashed := "agentproxy_" + osName + "_" + arch
	usums := fakeRelease(t, serve, undashed, "agentproxy", "undashed-binary")
	os.WriteFile(filepath.Join(serve, "checksums.txt"), []byte(usums+"\n"), 0o644)
	dir, out, err := runInstallSh(t, srv.URL)
	if err != nil {
		t.Fatalf("v0.1-v0.3 release: %v\n%s", err, out)
	}
	if b, err := exec.Command(filepath.Join(dir, "fleet-central"), "version").CombinedOutput(); err != nil || strings.TrimSpace(string(b)) != "undashed-binary version" {
		t.Errorf("undashed fallback: %q %v", b, err)
	}
	// with both old names, the dashed one (the newer) wins
	dsums := fakeRelease(t, serve, oldName, "agent-proxy", "old-binary")
	os.WriteFile(filepath.Join(serve, "checksums.txt"), []byte(dsums+"\n"+usums+"\n"), 0o644)
	dir, out, err = runInstallSh(t, srv.URL)
	if err != nil {
		t.Fatalf("both old names: %v\n%s", err, out)
	}
	if b, _ := exec.Command(filepath.Join(dir, "fleet-central"), "version").CombinedOutput(); strings.TrimSpace(string(b)) != "old-binary version" {
		t.Errorf("both old names: %q", b)
	}
	os.Remove(filepath.Join(serve, undashed+".tar.gz"))

	// only the old archive exists
	sums := fakeRelease(t, serve, oldName, "agent-proxy", "old-binary")
	os.WriteFile(filepath.Join(serve, "checksums.txt"), []byte(sums+"\n"), 0o644)
	dir, out, err = runInstallSh(t, srv.URL)
	if err != nil {
		t.Fatalf("pre-rename release: %v\n%s", err, out)
	}
	b, err := exec.Command(filepath.Join(dir, "fleet-central"), "version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(b)) != "old-binary version" {
		t.Errorf("installed binary: %q %v", b, err)
	}
	for _, l := range []string{"agent-proxy", "agentproxy"} {
		if _, err := os.Lstat(filepath.Join(dir, l)); err != nil {
			t.Errorf("link %s missing: %v", l, err)
		}
	}

	// both exist: the new name wins
	sums = fakeRelease(t, serve, newName, "fleet-central", "new-binary") + "\n" + sums
	os.WriteFile(filepath.Join(serve, "checksums.txt"), []byte(sums+"\n"), 0o644)
	dir, out, err = runInstallSh(t, srv.URL)
	if err != nil {
		t.Fatalf("new release: %v\n%s", err, out)
	}
	if b, _ := exec.Command(filepath.Join(dir, "fleet-central"), "version").CombinedOutput(); strings.TrimSpace(string(b)) != "new-binary version" {
		t.Errorf("new layout: %q", b)
	}

	// neither exists: an error that says what was missing
	empty := t.TempDir()
	srv2 := httptest.NewServer(http.FileServer(http.Dir(empty)))
	defer srv2.Close()
	if _, out, err = runInstallSh(t, srv2.URL); err == nil || !strings.Contains(out, "404") && !strings.Contains(out, "not found") {
		t.Errorf("no archive at all: err=%v\n%s", err, out)
	}

	// a bad checksum on the fallback archive installs nothing
	os.Remove(filepath.Join(serve, newName+".tar.gz"))
	os.WriteFile(filepath.Join(serve, "checksums.txt"), []byte(strings.Repeat("0", 64)+"  "+oldName+".tar.gz\n"), 0o644)
	dir, out, err = runInstallSh(t, srv.URL)
	if err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Errorf("bad checksum: err=%v\n%s", err, out)
	}
	if fileExists(filepath.Join(dir, "fleet-central")) {
		t.Error("a binary was installed after a checksum mismatch")
	}
}
