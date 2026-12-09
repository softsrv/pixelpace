package repocheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Claim 4.8: scripts/fetch-verified.sh leaves a file at its destination only
// when the file's sha256 equals the given digest. checkFetchHelper runs a
// helper (real bash, real curl on file:// URLs, no network) in a temp dir and
// inspects what is left on disk; it is run on the real helper and on broken
// copies of it, each of which it must refuse.

// helperRun is one run of a helper: its exit status and output.
type helperRun struct {
	exit           int
	stdout, stderr string
}

// runBash runs bash with args in dir, bounded by a timeout.
func runBash(dir string, args ...string) (helperRun, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LOCAL_SERVICES_DOWNLOAD_DEADLINE=5")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	r := helperRun{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return r, fmt.Errorf("bash %v did not finish within 60s", args)
	case errors.As(err, &ee):
		r.exit = ee.ExitCode()
	case err != nil:
		return r, err
	}
	return r, nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// checkFetchHelper returns every way the helper at helper breaks claim 4.8;
// none for a helper that holds it.
func checkFetchHelper(helper string) []string {
	var out []string
	bad := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	work, err := os.MkdirTemp("", "repocheck-helper-")
	if err != nil {
		return []string{err.Error()}
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			bad("removing %s: %v", work, err)
		}
	}()
	payload := []byte("the verified payload\n")
	src := filepath.Join(work, "src.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		return []string{err.Error()}
	}
	good := sha256Hex(payload)
	other := sha256Hex([]byte("something else"))
	srcURL := "file://" + src
	missingURL := "file://" + filepath.Join(work, "missing.bin")

	n := 0
	// state reports what is in dest's directory: whether dest exists with
	// the payload, and any other entry (a partial file, a stray copy).
	state := func(dir, dest string) (hasDest bool, content []byte, strays []string) {
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			if e.Name() == filepath.Base(dest) {
				hasDest = true
				content, _ = os.ReadFile(dest)
				continue
			}
			strays = append(strays, e.Name())
		}
		return hasDest, content, strays
	}
	// run runs the helper as a command in a fresh directory, with dest
	// optionally pre-filled, and returns its result and what it left.
	run := func(url, digest string, cached []byte) (r helperRun, dir, dest string, ok bool) {
		n++
		dir = filepath.Join(work, fmt.Sprintf("case%d", n))
		if err := os.Mkdir(dir, 0o755); err != nil {
			bad("%v", err)
			return r, dir, dest, false
		}
		dest = filepath.Join(dir, "out.bin")
		if cached != nil {
			if err := os.WriteFile(dest, cached, 0o644); err != nil {
				bad("%v", err)
				return r, dir, dest, false
			}
		}
		r, err := runBash(dir, helper, url, dest, digest)
		if err != nil {
			bad("%v", err)
			return r, dir, dest, false
		}
		return r, dir, dest, true
	}
	wantVerified := func(what string, r helperRun, dir, dest string) {
		has, content, strays := state(dir, dest)
		if r.exit != 0 {
			bad("%s: exit %d, want 0 (%s)", what, r.exit, strings.TrimSpace(r.stderr))
		}
		if !has || !bytes.Equal(content, payload) {
			bad("%s: the destination does not hold the verified file", what)
		}
		if len(strays) > 0 {
			bad("%s: left %v next to the destination", what, strays)
		}
	}
	wantNothing := func(what string, wantExit int, r helperRun, dir, dest string) {
		has, _, strays := state(dir, dest)
		if r.exit != wantExit {
			bad("%s: exit %d, want %d (%s)", what, r.exit, wantExit, strings.TrimSpace(r.stderr))
		}
		if has {
			bad("%s: left a file at the destination", what)
		}
		if len(strays) > 0 {
			bad("%s: left %v next to the destination", what, strays)
		}
	}

	if r, dir, dest, ok := run(srcURL, good, nil); ok {
		wantVerified("a matching download", r, dir, dest)
	}
	// The URL does not exist: only a reuse without a download can succeed.
	if r, dir, dest, ok := run(missingURL, good, payload); ok {
		wantVerified("a matching cached file", r, dir, dest)
	}
	if r, dir, dest, ok := run(srcURL, good, []byte("corrupt")); ok {
		wantVerified("a corrupt cached file", r, dir, dest)
	}
	if r, dir, dest, ok := run(srcURL, other, nil); ok {
		wantNothing("a checksum mismatch", 4, r, dir, dest)
	}
	if r, dir, dest, ok := run(srcURL, other, []byte("corrupt")); ok {
		wantNothing("a mismatch over a corrupt cached file", 4, r, dir, dest)
	}
	if r, dir, dest, ok := run(missingURL, good, nil); ok {
		wantNothing("a failed download", 3, r, dir, dest)
	}
	// An invalid digest is refused before any download, and the destination
	// starts populated (with the very payload, so a helper that keeps a
	// cache it can no longer verify is caught): nothing may be left there.
	for _, d := range []string{"", "  ", "abc", good[:63], strings.ToUpper(good), good + "0", "g" + good[1:]} {
		if r, dir, dest, ok := run(missingURL, d, payload); ok {
			wantNothing(fmt.Sprintf("the digest %q over a cached file", d), 2, r, dir, dest)
		}
	}
	// Wrong argument count is a usage error; with URL and DEST but no
	// digest, the file at DEST cannot be verified and is removed.
	if r, err := runBash(work, helper, srcURL); err != nil {
		bad("%v", err)
	} else if r.exit != 2 {
		bad("run with one argument: exit %d, want 2", r.exit)
	}
	n++
	if dir := filepath.Join(work, fmt.Sprintf("case%d", n)); os.Mkdir(dir, 0o755) != nil {
		bad("cannot create %s", dir)
	} else if dest := filepath.Join(dir, "out.bin"); os.WriteFile(dest, payload, 0o644) != nil {
		bad("cannot write %s", dest)
	} else if r, err := runBash(dir, helper, missingURL, dest); err != nil {
		bad("%v", err)
	} else {
		wantNothing("run with no digest over a cached file", 2, r, dir, dest)
	}
	// Sourced, it defines fetch_verified and never exits the sourcing shell.
	dir := filepath.Join(work, "sourced")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return append(out, err.Error())
	}
	dest := filepath.Join(dir, "out.bin")
	script := `source "$1"; fetch_verified "$2" "$3" "$4"; echo "alive $?"; fetch_verified "$2" "$3" ""; echo "alive $?"`
	if r, err := runBash(dir, "-c", script, "sourced", helper, srcURL, dest, other); err != nil {
		bad("%v", err)
	} else {
		if r.exit != 0 || r.stdout != "alive 4\nalive 2\n" {
			bad("sourced: want the shell to go on after statuses 4 and 2, got exit %d, stdout %q (%s)", r.exit, r.stdout, strings.TrimSpace(r.stderr))
		}
		if has, _, strays := state(dir, dest); has || len(strays) > 0 {
			bad("sourced: a failed fetch left a file at the destination (%v) or %v next to it", has, strays)
		}
	}
	return out
}

func TestFetchHelperLeavesOnlyAVerifiedFile(t *testing.T) {
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not on PATH; the helper check needs it: %v", tool, err)
		}
	}
	helper := filepath.Join(repoRoot(t), fetchHelper)
	for _, p := range checkFetchHelper(helper) {
		t.Error(p)
	}
}

// Each broken copy of the real helper must be refused, so the check cannot
// pass a helper that leaves an unverified file behind.
func TestFetchHelperCheckRefusesBrokenHelpers(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), fetchHelper))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, old, new, want string }{
		{"exits 0 on a mismatch", "    return 4\n", "    return 0\n", "a checksum mismatch: exit 0, want 4"},
		{"exits non-zero but leaves the file", "  if [ \"$have\" != \"$want\" ]; then\n    rm -f \"$partial\"\n", "  if [ \"$have\" != \"$want\" ]; then\n    mv -f \"$partial\" \"$dest\"\n", "a checksum mismatch: left a file at the destination"},
		{"accepts an empty or short digest", "^[0-9a-f]{64}$", "^[0-9a-f]*$", `the digest "" over a cached file: exit 3, want 2`},
		{"keeps the cache on an invalid digest", "    _fetch_verified_clear \"$dest\" || return 2\n", "", `the digest "" over a cached file: left a file at the destination`},
		{"keeps the cache on a missing digest", "      _fetch_verified_clear \"$2\" || true\n", "      :\n", "run with no digest over a cached file: left a file at the destination"},
		{"leaves a partial file", "  if [ \"$have\" != \"$want\" ]; then\n    rm -f \"$partial\"\n", "  if [ \"$have\" != \"$want\" ]; then\n", ".partial."},
		{"keeps a failed download's partial file", "  if [ \"$status\" -ne 0 ]; then\n    rm -f \"$partial\"\n", "  if [ \"$status\" -ne 0 ]; then\n", "a failed download: left"},
		{"reuses a corrupt cache", "    if [ \"$have\" = \"$want\" ]; then\n      return 0\n    fi\n", "    return 0\n", "a corrupt cached file: the destination does not hold the verified file"},
		{"exits the sourcing shell", "    return 2\n  fi\n  if [ -e", "    exit 2\n  fi\n  if [ -e", "sourced: want the shell to go on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if n := strings.Count(string(src), tc.old); n != 1 {
				t.Fatalf("%s holds %q %d times, want once: the case is stale", fetchHelper, tc.old, n)
			}
			broken := filepath.Join(t.TempDir(), "fetch-verified.sh")
			if err := os.WriteFile(broken, []byte(strings.Replace(string(src), tc.old, tc.new, 1)), 0o755); err != nil {
				t.Fatal(err)
			}
			if ps := checkFetchHelper(broken); !violationsContain(ps, tc.want) {
				t.Errorf("want a problem containing %q, got %q", tc.want, ps)
			}
		})
	}
}
