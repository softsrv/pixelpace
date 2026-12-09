package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Tests of scripts/fetch-verified.sh run as a command (and once sourced), the
// one verified-fetch helper behind sqlc-install and the local services. Real
// bash and real curl on file:// URLs: no network. The function's cache and
// HTTP behaviour is covered through the sourced form in local_services_test.go.

func helperPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("fetch-verified.sh")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// runHelper executes the helper with args and returns its result.
func runHelper(t *testing.T, args ...string) bashResult {
	t.Helper()
	cmd := exec.Command(helperPath(t), args...)
	cmd.Env = libEnv()
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	exit := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		exit = ee.ExitCode()
	}
	return bashResult{out.String(), errb.String(), exit}
}

// dirEntries lists dir's names (nil when dir does not exist).
func dirEntries(t *testing.T, dir string) []string {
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

func TestFetchVerifiedExecuted(t *testing.T) {
	good := []byte("the pinned tarball bytes")
	want := sha(good)
	src := filepath.Join(t.TempDir(), "src.tar.gz")
	if err := os.WriteFile(src, good, 0o644); err != nil {
		t.Fatal(err)
	}
	srcURL := "file://" + src
	// A source that does not exist: any download attempt fails with exit 3.
	missingURL := "file://" + filepath.Join(t.TempDir(), "absent.tar.gz")

	t.Run("a matching download is installed at dest", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "out")
		dest := filepath.Join(dir, "sqlc.tar.gz")
		r := runHelper(t, srcURL, dest, want)
		if r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		got, err := os.ReadFile(dest)
		if err != nil || string(got) != string(good) {
			t.Fatalf("dest = %q, %v; want the source bytes", got, err)
		}
		if names := dirEntries(t, dir); len(names) != 1 {
			t.Errorf("dest dir holds %v, want only the file", names)
		}
	})

	t.Run("a mismatch exits 4 and leaves nothing at dest", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "sqlc.tar.gz")
		other := sha([]byte("another file"))
		r := runHelper(t, srcURL, dest, other)
		if r.exit != 4 {
			t.Fatalf("exit = %d, want 4; stderr: %s", r.exit, r.stderr)
		}
		if !strings.Contains(r.stderr, "mismatch") || !strings.Contains(r.stderr, want) || !strings.Contains(r.stderr, dest) {
			t.Errorf("message must name the mismatch, the got digest and dest: %q", r.stderr)
		}
		if names := dirEntries(t, dir); len(names) != 0 {
			t.Errorf("dest dir holds %v after a mismatch, want nothing", names)
		}
	})

	t.Run("a failed download exits 3 and leaves nothing at dest", func(t *testing.T) {
		dir := t.TempDir()
		r := runHelper(t, missingURL, filepath.Join(dir, "sqlc.tar.gz"), want)
		if r.exit != 3 || !strings.Contains(r.stderr, "download failed") {
			t.Fatalf("exit = %d, want 3 with \"download failed\"; stderr: %s", r.exit, r.stderr)
		}
		if names := dirEntries(t, dir); len(names) != 0 {
			t.Errorf("dest dir holds %v after a failed download", names)
		}
	})

	// A bad digest is refused before anything is fetched or created: the
	// source is missing, so a fetch attempt would exit 3, not 2, and the dest
	// directory must not even be created.
	for name, digest := range map[string]string{
		"empty digest":     "",
		"short digest":     want[:63],
		"long digest":      want + "0",
		"non-hex digest":   strings.Repeat("g", 64),
		"upper-case hex":   strings.ToUpper(want),
		"digest with text": want[:60] + " x y",
	} {
		t.Run(name+" exits 2 before any fetch", func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			r := runHelper(t, missingURL, filepath.Join(dir, "sqlc.tar.gz"), digest)
			if r.exit != 2 {
				t.Fatalf("exit = %d, want 2; stderr: %s", r.exit, r.stderr)
			}
			if !strings.Contains(r.stderr, "'"+digest+"'") || !strings.Contains(r.stderr, "64 lowercase hex") {
				t.Errorf("message must name the refused digest: %q", r.stderr)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("dest dir was created (%v): a bad digest must create nothing", err)
			}
		})
	}

	t.Run("a bad digest removes a cached dest, even one that matched", func(t *testing.T) {
		for name, digest := range map[string]string{"empty": "", "short": want[:63], "blank": "  "} {
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				dest := filepath.Join(dir, "sqlc.tar.gz")
				if err := os.WriteFile(dest, good, 0o644); err != nil {
					t.Fatal(err)
				}
				if r := runHelper(t, missingURL, dest, digest); r.exit != 2 {
					t.Fatalf("exit = %d, want 2; stderr: %s", r.exit, r.stderr)
				}
				if names := dirEntries(t, dir); len(names) != 0 {
					t.Errorf("dest dir holds %v after a bad digest, want nothing", names)
				}
			})
		}
	})

	t.Run("a missing digest argument removes a cached dest", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "sqlc.tar.gz")
		if err := os.WriteFile(dest, good, 0o644); err != nil {
			t.Fatal(err)
		}
		if r := runHelper(t, missingURL, dest); r.exit != 2 || !strings.Contains(r.stderr, "usage:") {
			t.Fatalf("exit = %d, want 2 with usage; stderr: %s", r.exit, r.stderr)
		}
		if names := dirEntries(t, dir); len(names) != 0 {
			t.Errorf("dest dir holds %v after a missing digest, want nothing", names)
		}
	})

	t.Run("a cached dest that cannot be removed fails, never reused", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "sqlc.tar.gz")
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		r := runHelper(t, srcURL, dest, want)
		if r.exit != 3 || !strings.Contains(r.stderr, "is a directory") {
			t.Fatalf("exit = %d, want 3 naming the directory; stderr: %s", r.exit, r.stderr)
		}
	})

	for name, args := range map[string][]string{
		"no arguments":   nil,
		"two arguments":  {srcURL, "x"},
		"four arguments": {srcURL, "x", want, "extra"},
	} {
		t.Run(name+" prints usage and exits 2", func(t *testing.T) {
			r := runHelper(t, args...)
			if r.exit != 2 || !strings.Contains(r.stderr, "usage:") {
				t.Fatalf("exit = %d, stderr %q; want 2 with usage", r.exit, r.stderr)
			}
		})
	}

	t.Run("sourced, it defines the function and neither exits nor sets options", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "a.tar.gz")
		script := `opts_before="$-"; source "$HELPER"
[ "$-" = "$opts_before" ] || { echo "options changed: $opts_before -> $-"; exit 9; }
fetch_verified "$URL" "$DEST" "$BAD"; echo "mismatch=$?"
fetch_verified "$URL" "$DEST" ""; echo "baddigest=$?"
fetch_verified "$URL" "$DEST" "$SHA"; echo "ok=$?"
echo still-running`
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = libEnv("HELPER="+helperPath(t), "URL="+srcURL, "DEST="+dest, "SHA="+want, "BAD="+sha([]byte("x")))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("bash: %v; stdout %q", err, out)
		}
		if got, wantOut := string(out), "mismatch=4\nbaddigest=2\nok=0\nstill-running\n"; got != wantOut {
			t.Fatalf("stdout = %q, want %q", got, wantOut)
		}
		if got, err := os.ReadFile(dest); err != nil || string(got) != string(good) {
			t.Errorf("dest = %q, %v; want the source bytes", got, err)
		}
	})
}
