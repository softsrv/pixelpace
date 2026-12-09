// Package sqlcinstall tests the Makefile's sqlc-install target offline: it runs
// the real `make sqlc-install` against generated tarballs served by file:// and
// a local HTTP server, with temp install dirs.
package sqlcinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fakeSQLC = "#!/bin/sh\necho v1.31.1\n"

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test's directory")
		}
		dir = parent
	}
}

// tarball builds a .tar.gz holding one executable file, "sqlc", like a release.
func tarball(t *testing.T, content string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "sqlc", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// cleanEnv drops what would leak the outer make or an outer override into the
// nested make, and points GOBIN/GOPATH at empty dirs so a `go install` would
// show up there.
func cleanEnv(t *testing.T) []string {
	t.Helper()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "MAKEFLAGS", k == "MAKELEVEL", k == "MFLAGS", k == "GOBIN", k == "GOPATH", strings.HasPrefix(k, "SQLC_"):
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GOBIN="+t.TempDir(), "GOPATH="+t.TempDir())
}

type result struct {
	out  string
	code int
}

func run(t *testing.T, env []string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", args...)
	cmd.Dir = repoRoot(t)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("make %v did not finish in bounded time:\n%s", args, out)
	}
	if err == nil {
		return result{string(out), 0}
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("running make: %v", err)
	}
	return result{string(out), ee.ExitCode()}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func fileURL(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sqlc.tar.gz")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return "file://" + p
}

func TestInstallsTarballsSqlcWhenDigestMatches(t *testing.T) {
	data, sum := tarball(t, fakeSQLC)
	dir := filepath.Join(t.TempDir(), "bin")
	env := cleanEnv(t)
	vars := []string{"SQLC_INSTALL_DIR=" + dir, "SQLC_URL=" + fileURL(t, data), "SQLC_SHA256=" + sum}

	r := run(t, env, append([]string{"sqlc-install"}, vars...)...)
	if r.code != 0 {
		t.Fatalf("exit %d:\n%s", r.code, r.out)
	}
	installed := filepath.Join(dir, "sqlc")
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("sqlc not installed: %v\n%s", err, r.out)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", info.Mode().Perm())
	}
	got, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != fakeSQLC {
		t.Errorf("installed file is not the tarball's sqlc: %q", got)
	}
	if names := entries(t, dir); len(names) != 1 {
		t.Errorf("install dir holds %v, want only sqlc", names)
	}
	// Nothing was built with `go install`: GOBIN and GOPATH stay empty.
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GOBIN="); ok {
			if names := entries(t, v); len(names) != 0 {
				t.Errorf("GOBIN holds %v: go install ran", names)
			}
		}
	}

	// SQLC resolves to the installed binary under the same override.
	p := run(t, env, append([]string{"--no-print-directory", "--eval", "print-sqlc: ; @echo $(SQLC)", "print-sqlc"}, vars...)...)
	if p.code != 0 || strings.TrimSpace(p.out) != installed {
		t.Errorf("SQLC = %q (exit %d), want %q", strings.TrimSpace(p.out), p.code, installed)
	}
}

func TestRejectsDigestMismatchAndLeavesInstallDirUnchanged(t *testing.T) {
	data, sum := tarball(t, "#!/bin/sh\necho tampered\n")
	wrong := strings.Repeat("0", len(sum))
	env := cleanEnv(t)

	t.Run("empty dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "bin")
		r := run(t, env, "sqlc-install", "SQLC_INSTALL_DIR="+dir, "SQLC_URL="+fileURL(t, data), "SQLC_SHA256="+wrong)
		if r.code == 0 {
			t.Fatalf("exit 0 on a digest mismatch:\n%s", r.out)
		}
		if !strings.Contains(r.out, "mismatch") || !strings.Contains(r.out, sum) {
			t.Errorf("message does not name the mismatch and the got digest:\n%s", r.out)
		}
		if names := entries(t, dir); len(names) != 0 {
			t.Errorf("install dir holds %v after a rejected tarball", names)
		}
	})

	t.Run("existing sqlc kept", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sqlc"), []byte(fakeSQLC), 0o755); err != nil {
			t.Fatal(err)
		}
		r := run(t, env, "sqlc-install", "SQLC_INSTALL_DIR="+dir, "SQLC_URL="+fileURL(t, data), "SQLC_SHA256="+wrong)
		if r.code == 0 {
			t.Fatalf("exit 0 on a digest mismatch:\n%s", r.out)
		}
		got, err := os.ReadFile(filepath.Join(dir, "sqlc"))
		if err != nil || string(got) != fakeSQLC {
			t.Errorf("existing sqlc changed: %q, %v", got, err)
		}
		if names := entries(t, dir); len(names) != 1 {
			t.Errorf("install dir holds %v, want only the old sqlc", names)
		}
	})
}

func TestFailedDownloadOrMissingDigestInstallsNothing(t *testing.T) {
	data, sum := tarball(t, fakeSQLC)
	env := cleanEnv(t)

	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close() // connection refused

	cases := []struct {
		name     string
		vars     []string
		wantText string
	}{
		{"missing file", []string{"SQLC_URL=file://" + filepath.Join(t.TempDir(), "absent.tar.gz"), "SQLC_SHA256=" + sum}, "download"},
		{"http 404", []string{"SQLC_URL=" + notFound.URL + "/sqlc.tar.gz", "SQLC_SHA256=" + sum}, "download"},
		{"connection refused", []string{"SQLC_URL=" + closedURL + "/sqlc.tar.gz", "SQLC_SHA256=" + sum}, "download"},
		{"unsupported os/arch", []string{"SQLC_OS=plan9", "SQLC_ARCH=mips", "SQLC_URL=" + fileURL(t, data)}, "no pinned sha256"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "bin")
			r := run(t, env, append([]string{"sqlc-install", "SQLC_INSTALL_DIR=" + dir}, c.vars...)...)
			if r.code == 0 {
				t.Fatalf("exit 0:\n%s", r.out)
			}
			if !strings.Contains(r.out, c.wantText) {
				t.Errorf("message lacks %q:\n%s", c.wantText, r.out)
			}
			if names := entries(t, dir); len(names) != 0 {
				t.Errorf("install dir holds %v", names)
			}
		})
	}
}
