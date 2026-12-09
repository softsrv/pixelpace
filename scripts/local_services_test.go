package scripts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Tests of scripts/local-services.sh, the pinned and sha256-verified local
// Postgres and Valkey. The download and host checks run in real bash with file
// URLs and shadowed commands; the service tests start the real binaries from
// the cache (.local/cache, downloaded once). A download failure skips them with
// the stderr as the reason, except on CI, where it fails them (downloadFailed);
// a host the services refuse (not linux/amd64, or root) skips them.

const libName = "local-services.sh"

func libPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(libName)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// libEnv is the caller's environment without the settings the library reads,
// plus entries of the case.
func libEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(name, "LOCAL_SERVICES_"), strings.HasPrefix(name, "READY_"),
			name == "TEST_DATABASE_URL", name == "VALKEY_ADDR", name == "TMPDIR":
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

type bashResult struct {
	stdout, stderr string
	exit           int
}

// runBash sources the library and runs script in real bash.
func runBash(t *testing.T, script string, extra ...string) bashResult {
	t.Helper()
	cmd := exec.Command("bash", "-c", `source "$LIB"; `+script)
	cmd.Env = libEnv(append([]string{"LIB=" + libPath(t)}, extra...)...)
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

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func partials(t *testing.T, dest string) []string {
	t.Helper()
	m, err := filepath.Glob(dest + ".partial.*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Finding relative-tmpdir-launch-paths: abs_dir prints exactly one absolute
// line for every form of directory name, never consults CDPATH (a decoy
// directory of the same name sits on it in every case) and fails by name on a
// non-directory.
func TestAbsDirIgnoresCDPATH(t *testing.T) {
	work := t.TempDir()
	decoyRoot := t.TempDir()
	for _, d := range []string{"rel/tmp", "-dash", "rel/file"} {
		for _, root := range []string{work, decoyRoot} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	// In work, rel/file is a file; on CDPATH it is a directory.
	if err := os.Remove(filepath.Join(work, "rel/file")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "rel/file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, arg, want string
		ok              bool
	}{
		{"relative under a matching CDPATH", "rel/tmp", filepath.Join(work, "rel/tmp"), true},
		{"leading-dash name", "-dash", filepath.Join(work, "-dash"), true},
		{"absolute", filepath.Join(work, "rel"), filepath.Join(work, "rel"), true},
		{"dot", ".", work, true},
		{"file, a directory on CDPATH", "rel/file", "", false},
		{"missing, a directory on CDPATH", "nope", "", false},
		{"empty", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runBash(t, `cd -- "$WORK" >/dev/null && abs_dir "$ARG"`,
				"CDPATH="+decoyRoot, "WORK="+work, "ARG="+c.arg)
			if !c.ok {
				if r.exit == 0 || r.stdout != "" || !strings.Contains(r.stderr, "not a directory") {
					t.Fatalf("abs_dir %q: exit %d stdout %q stderr %q, want a named failure", c.arg, r.exit, r.stdout, r.stderr)
				}
				return
			}
			if r.exit != 0 || r.stdout != c.want+"\n" {
				t.Fatalf("abs_dir %q: exit %d stdout %q stderr %q, want one line %q", c.arg, r.exit, r.stdout, r.stderr, c.want)
			}
		})
	}

	// The library's own directory, sourced by a relative path whose directory
	// name also exists on CDPATH.
	if err := os.MkdirAll(filepath.Join(decoyRoot, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `source scripts/local-services.sh; printf '%s\n' "$LOCAL_SERVICES_LIB_DIR"`)
	cmd.Dir = ".."
	cmd.Env = libEnv("CDPATH=" + decoyRoot)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.Abs(".")
	if string(out) != want+"\n" {
		t.Fatalf("LOCAL_SERVICES_LIB_DIR = %q, want one line %q", out, want)
	}
}

// Claim 3.2: fetch_verified.
func TestFetchVerified(t *testing.T) {
	requireSha256sum(t)
	good := []byte("the pinned archive bytes")
	want := sha(good)

	// fetch runs fetch_verified(url, dest, want) and returns the result.
	fetch := func(t *testing.T, url, dest, digest string) bashResult {
		return runBash(t, `fetch_verified "$URL" "$DEST" "$SHA"`, "URL="+url, "DEST="+dest, "SHA="+digest)
	}
	source := func(t *testing.T, content []byte) string {
		p := filepath.Join(t.TempDir(), "src.bin")
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatal(err)
		}
		return "file://" + p
	}
	read := func(t *testing.T, p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("a matching download is kept", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "cache", "a.bin")
		r := fetch(t, source(t, good), dest, want)
		if r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		if read(t, dest) != string(good) {
			t.Error("dest does not hold the downloaded bytes")
		}
		if p := partials(t, dest); len(p) != 0 {
			t.Errorf("partial files left: %v", p)
		}
	})

	t.Run("a cached file that matches is reused without a download", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "a.bin")
		if err := os.WriteFile(dest, good, 0o644); err != nil {
			t.Fatal(err)
		}
		// The source does not exist: a download attempt would exit 3.
		r := fetch(t, "file:///nonexistent/pinned.bin", dest, want)
		if r.exit != 0 {
			t.Fatalf("a matching cached file triggered a download: exit = %d, stderr: %s", r.exit, r.stderr)
		}
		if read(t, dest) != string(good) {
			t.Error("cached file changed")
		}
	})

	t.Run("a curl failure exits 3 naming dest and leaves no file", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "a.bin")
		r := fetch(t, "file:///nonexistent/pinned.bin", dest, want)
		if r.exit != 3 {
			t.Fatalf("exit = %d, want 3; stderr: %s", r.exit, r.stderr)
		}
		if !strings.Contains(r.stderr, dest) || !strings.Contains(r.stderr, "download failed") {
			t.Errorf("message must name dest and the failure: %q", r.stderr)
		}
		if _, err := os.Stat(dest); err == nil {
			t.Error("dest exists after a failed download")
		}
		if p := partials(t, dest); len(p) != 0 {
			t.Errorf("partial files left: %v", p)
		}
	})

	t.Run("a checksum mismatch exits 4 naming dest and leaves no file", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "a.bin")
		r := fetch(t, source(t, []byte("tampered")), dest, want)
		if r.exit != 4 {
			t.Fatalf("exit = %d, want 4; stderr: %s", r.exit, r.stderr)
		}
		if !strings.Contains(r.stderr, dest) || !strings.Contains(r.stderr, "mismatch") {
			t.Errorf("message must name dest and the mismatch: %q", r.stderr)
		}
		if _, err := os.Stat(dest); err == nil {
			t.Error("the unverified file was left at dest")
		}
		if p := partials(t, dest); len(p) != 0 {
			t.Errorf("partial files left: %v", p)
		}
	})

	t.Run("a corrupt cached file is fetched again", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "a.bin")
		if err := os.WriteFile(dest, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := fetch(t, source(t, good), dest, want)
		if r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		if read(t, dest) != string(good) {
			t.Error("the corrupt cached file was accepted")
		}
	})

	t.Run("a corrupt cached file is never kept when the fetch fails", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "a.bin")
		if err := os.WriteFile(dest, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := fetch(t, "file:///nonexistent/pinned.bin", dest, want)
		if r.exit == 0 {
			t.Fatal("a corrupt cached file was accepted")
		}
		if _, err := os.Stat(dest); err == nil {
			t.Error("the corrupt file is still at dest")
		}
	})

	t.Run("a leftover partial file never counts as the archive", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "a.bin")
		// A partial with the right bytes and the right name shape.
		if err := os.WriteFile(dest+".partial.AbCdEf", good, 0o644); err != nil {
			t.Fatal(err)
		}
		r := fetch(t, "file:///nonexistent/pinned.bin", dest, want)
		if r.exit != 3 {
			t.Fatalf("exit = %d, want 3 (the partial must not be used); stderr: %s", r.exit, r.stderr)
		}
		if _, err := os.Stat(dest); err == nil {
			t.Error("a leftover partial became the archive")
		}
	})

	// File URLs have no HTTP status and cannot hang: these cases serve over real
	// HTTP from a loopback server.
	httpEnv := []string{"no_proxy=127.0.0.1", "NO_PROXY=127.0.0.1"}

	t.Run("an HTTP error status exits 3 and leaves no file", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A body whose digest matches: only --fail makes the 404 a failure.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(good)
		}))
		defer srv.Close()
		dest := filepath.Join(t.TempDir(), "a.bin")
		r := runBash(t, `fetch_verified "$URL" "$DEST" "$SHA"`, append(httpEnv, "URL="+srv.URL+"/a.bin", "DEST="+dest, "SHA="+want)...)
		if r.exit != 3 {
			t.Fatalf("exit = %d, want 3 for an HTTP 404; stderr: %s", r.exit, r.stderr)
		}
		if !strings.Contains(r.stderr, "download failed") {
			t.Errorf("message must name the failure: %q", r.stderr)
		}
		if _, err := os.Stat(dest); err == nil {
			t.Error("dest exists after an HTTP error")
		}
		if p := partials(t, dest); len(p) != 0 {
			t.Errorf("partial files left: %v", p)
		}
	})

	t.Run("a transient HTTP 503 is retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(good)
		}))
		defer srv.Close()
		dest := filepath.Join(t.TempDir(), "a.bin")
		r := runBash(t, `fetch_verified "$URL" "$DEST" "$SHA"`, append(httpEnv, "URL="+srv.URL+"/a.bin", "DEST="+dest, "SHA="+want)...)
		if r.exit != 0 {
			t.Fatalf("exit = %d after one 503, want a retry to succeed; stderr: %s", r.exit, r.stderr)
		}
		if read(t, dest) != string(good) {
			t.Error("dest does not hold the downloaded bytes")
		}
		if n := calls.Load(); n != 2 {
			t.Errorf("server saw %d requests, want 2", n)
		}
	})

	// A stall cannot be waited out in a unit test (the bound is minutes), so
	// this records the arguments of the curl fetch_verified actually runs and
	// asserts each bound is applied there with a finite value.
	t.Run("the curl it runs is bounded in time", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(good)
		}))
		defer srv.Close()
		dest := filepath.Join(t.TempDir(), "a.bin")
		argsPath := filepath.Join(t.TempDir(), "args")
		r := runBash(t, `curl() { printf '%s\n' "$@" >"$ARGS"; command curl "$@"; }; fetch_verified "$URL" "$DEST" "$SHA"`,
			append(httpEnv, "URL="+srv.URL+"/a.bin", "DEST="+dest, "SHA="+want, "ARGS="+argsPath)...)
		if r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		b, err := os.ReadFile(argsPath)
		if err != nil {
			t.Fatalf("fetch_verified did not run curl: %v", err)
		}
		args := strings.Split(strings.TrimSpace(string(b)), "\n")
		value := func(flag string) (int, bool) {
			for i, a := range args {
				if a == flag && i+1 < len(args) {
					n, err := strconv.Atoi(args[i+1])
					return n, err == nil
				}
			}
			return 0, false
		}
		for _, flag := range []string{"--connect-timeout", "--max-time"} {
			if n, ok := value(flag); !ok || n <= 0 || n > 600 {
				t.Errorf("curl %s = %d (set %v), want a bound in 1..600 s; args: %q", flag, n, ok, args)
			}
		}
	})

	t.Run("the pins are well formed", func(t *testing.T) {
		r := runBash(t, `printf '%s\n%s\n%s\n%s\n' "$PG_JAR_URL" "$PG_JAR_SHA256" "$VALKEY_URL" "$VALKEY_SHA256"`)
		if r.exit != 0 {
			t.Fatal(r.stderr)
		}
		lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
		if len(lines) != 4 {
			t.Fatalf("pins: %q", r.stdout)
		}
		hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
		for _, i := range []int{0, 2} {
			if !strings.HasPrefix(lines[i], "https://") {
				t.Errorf("pinned URL must be https: %s", lines[i])
			}
		}
		for _, i := range []int{1, 3} {
			if !hex64.MatchString(lines[i]) {
				t.Errorf("pinned digest is not a sha256: %s", lines[i])
			}
		}
	})
}

// Claim 3.3: an unsupported host is refused by name before anything starts.
func TestRequireSupportedHost(t *testing.T) {
	cases := []struct {
		os, arch string
		ok       bool
	}{
		{"Linux", "x86_64", true},
		{"Darwin", "x86_64", false},
		{"Linux", "aarch64", false},
		{"Darwin", "arm64", false},
	}
	for _, c := range cases {
		t.Run(c.os+"/"+c.arch, func(t *testing.T) {
			r := runBash(t, `require_supported_host "$OS" "$ARCH"`, "OS="+c.os, "ARCH="+c.arch)
			if c.ok {
				if r.exit != 0 {
					t.Fatalf("refused the supported pair: %s", r.stderr)
				}
				return
			}
			if r.exit == 0 {
				t.Fatal("accepted an unsupported pair")
			}
			if !strings.Contains(r.stderr, c.os+"/"+c.arch) {
				t.Errorf("the error must name the platform: %q", r.stderr)
			}
		})
	}
}

func TestStartLocalServicesRefusesBeforeAnything(t *testing.T) {
	cases := []struct {
		name, shadow, want string
	}{
		{"root", `id() { echo 0; }`, "root"},
		{"darwin/x86_64", `uname() { case "$1" in -s) echo Darwin ;; -m) echo x86_64 ;; esac; }`, "Darwin/x86_64"},
		{"linux/aarch64", `uname() { case "$1" in -s) echo Linux ;; -m) echo aarch64 ;; esac; }`, "Linux/aarch64"},
		{"darwin/arm64", `uname() { case "$1" in -s) echo Darwin ;; -m) echo arm64 ;; esac; }`, "Darwin/arm64"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := filepath.Join(t.TempDir(), "cache")
			tmp := t.TempDir()
			r := runBash(t, c.shadow+`; start_local_services`, "LOCAL_SERVICES_CACHE="+cache, "TMPDIR="+tmp)
			if r.exit == 0 {
				t.Fatal("start_local_services accepted the host")
			}
			if !strings.Contains(r.stderr, c.want) {
				t.Errorf("the error must name %q: %q", c.want, r.stderr)
			}
			if _, err := os.Stat(cache); err == nil {
				t.Error("the cache directory was created before the refusal")
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("a run directory or file was created in TMPDIR: %v", left)
			}
		})
	}
}

// --- tests that start the real services ----------------------------------------

// wrapperScript is the caller of start_local_services: a trap on EXIT and
// INT/TERM/HUP, then the start in the main shell, then the case's ending. A
// failed start is marked START_FAILED with the status of start_local_services
// itself (never the wrapper's exit status), so only a real download failure
// is read as one.
const wrapperScript = `
trap stop_local_services EXIT
trap 'if [ -n "${SL:-}" ]; then kill "$SL" 2>/dev/null; fi; exit 143' INT TERM HUP
# list_run PREFIX: each process holding the run's run.lock, as cleanup finds
# them (run_holder_pids), with the binary it runs.
list_run() {
  local p id
  id="$(run_lock_id "$LOCAL_SERVICES_RUN_DIR")" || return 0
  for p in $(run_holder_pids "$LOCAL_SERVICES_RUN_DIR" "$id"); do
    printf '%s%s\t%s\n' "$1" "$p" "$(readlink -f "/proc/$p/exe" 2>/dev/null)"
  done
}
start_local_services
rc=$?
if [ "$rc" -ne 0 ]; then
  echo "START_FAILED rc=$rc" >&2
  echo "FAILED_DIR $LOCAL_SERVICES_RUN_DIR"
  [ -n "$LOCAL_SERVICES_RUN_DIR" ] && list_run "FAILED_PROC "
  exit 99
fi
sleep 120 >/dev/null 2>&1 &
SL=$!
list_run "PROC "
echo "READY dir=$LOCAL_SERVICES_RUN_DIR pg=$TEST_DATABASE_URL valkey=$VALKEY_ADDR sleep=$SL"
case "$ENDING" in
  exit0) exit 0 ;;
  exit3) exit 3 ;;
  wait) wait "$SL" ;;
esac
`

type proc struct {
	pid int
	exe string
}

type wrapper struct {
	t           *testing.T
	cmd         *exec.Cmd
	outPath     string
	errPath     string
	done        chan struct{}
	exit        int
	dir         string
	pgURL       string
	valkey      string
	sleepPid    int
	procs       []proc
	failedDir   string
	failedProcs []proc
}

func (w *wrapper) stdout() string { b, _ := os.ReadFile(w.outPath); return string(b) }
func (w *wrapper) stderr() string { b, _ := os.ReadFile(w.errPath); return string(b) }

func parseProcs(t *testing.T, text, prefix string) []proc {
	t.Helper()
	var ps []proc
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimPrefix(line, prefix)
		pidS, exe, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(pidS)
		if err != nil {
			continue
		}
		ps = append(ps, proc{pid, exe})
	}
	return ps
}

// startWrapper runs the wrapper with the given ending and TMPDIR. It returns
// once the services are up (READY) or the wrapper ended without them: a
// download failure (START_FAILED rc=3 and "download failed:") skips the test
// with the stderr; any other early end is returned to the case to judge only
// when allowFail is set, else it fails the test.
func startWrapper(t *testing.T, tmp, ending string, allowFail bool, extra ...string) *wrapper {
	t.Helper()
	dir := t.TempDir()
	w := &wrapper{
		t:       t,
		outPath: filepath.Join(dir, "out"),
		errPath: filepath.Join(dir, "err"),
		done:    make(chan struct{}),
	}
	outF, err := os.Create(w.outPath)
	if err != nil {
		t.Fatal(err)
	}
	errF, err := os.Create(w.errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOrLog(t, "wrapper stdout", outF)
	defer closeOrLog(t, "wrapper stderr", errF)
	w.cmd = exec.Command("bash", "-c", `source "$LIB"; `+wrapperScript)
	w.cmd.Env = libEnv(append([]string{"LIB=" + libPath(t), "TMPDIR=" + tmp, "ENDING=" + ending}, extra...)...)
	w.cmd.Stdout, w.cmd.Stderr = outF, errF
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		err := w.cmd.Wait()
		w.exit = 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			w.exit = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				w.exit = 128 + int(ws.Signal())
			}
		}
		close(w.done)
	}()
	t.Cleanup(func() {
		select {
		case <-w.done:
		default:
			_ = w.cmd.Process.Kill()
			<-w.done
		}
		for _, p := range append(append([]proc{}, w.procs...), w.failedProcs...) {
			if pidAlive(p.pid) {
				_ = syscall.Kill(p.pid, syscall.SIGKILL)
			}
		}
		if w.sleepPid > 0 {
			_ = syscall.Kill(w.sleepPid, syscall.SIGKILL)
		}
	})

	deadline := time.Now().Add(240 * time.Second)
	for {
		out := w.stdout()
		if i := strings.Index(out, "READY "); i >= 0 && strings.Contains(out[i:], "\n") {
			line := strings.SplitN(out[i:], "\n", 2)[0]
			for _, f := range strings.Fields(line) {
				k, v, _ := strings.Cut(f, "=")
				switch k {
				case "dir":
					w.dir = v
				case "pg":
					w.pgURL = v
				case "valkey":
					w.valkey = v
				case "sleep":
					w.sleepPid, _ = strconv.Atoi(v)
				}
			}
			// The wrapper lists the run's processes before READY, so the pids
			// are read even when a case's ending removes the run directory.
			for _, l := range strings.Split(out[:i], "\n") {
				if strings.HasPrefix(l, "PROC ") {
					w.procs = append(w.procs, parseProcs(t, strings.TrimPrefix(l, "PROC "), "")...)
				}
			}
			if len(w.procs) == 0 {
				t.Fatalf("no processes hold the run's run.lock; stdout:\n%s\nstderr:\n%s", out, w.stderr())
			}
			return w
		}
		select {
		case <-w.done:
			// Re-read: the final output may have landed after the check above.
			out = w.stdout()
			if strings.Contains(out, "READY ") {
				continue
			}
			stderr := w.stderr()
			for _, line := range strings.Split(out, "\n") {
				switch {
				case strings.HasPrefix(line, "FAILED_DIR "):
					w.failedDir = strings.TrimPrefix(line, "FAILED_DIR ")
				case strings.HasPrefix(line, "FAILED_PROC "):
					w.failedProcs = append(w.failedProcs, parseProcs(t, strings.TrimPrefix(line, "FAILED_PROC "), "")...)
				}
			}
			if strings.Contains(stderr, "START_FAILED rc=3") && strings.Contains(stderr, "download failed:") {
				downloadFailed(t, stderr)
			}
			if !allowFail {
				t.Fatalf("start_local_services failed (wrapper exit %d):\n%s", w.exit, stderr)
			}
			return w
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("services not ready in time; stderr:\n%s", w.stderr())
		}
	}
}

// downloadFailed ends a test whose pinned archives could not be downloaded:
// a failure where downloadMustSucceed says the host must reach them, else a
// skip with the stderr.
func downloadFailed(t *testing.T, stderr string) {
	t.Helper()
	if downloadMustSucceed(os.Getenv("CI")) {
		t.Fatalf("local services unavailable on CI (download failed); the runner must reach the pinned archives:\n%s", stderr)
	}
	t.Skipf("local services unavailable (download failed): %s", stderr)
}

// downloadMustSucceed reports whether a download failure fails the test: on CI
// (CI set non-empty and not "false", as every GitHub Actions runner sets it)
// a removed release or a mistyped URL must turn the run red, never skip it.
func downloadMustSucceed(ci string) bool {
	return ci != "" && !strings.EqualFold(ci, "false") && ci != "0"
}

func TestDownloadMustSucceed(t *testing.T) {
	for ci, want := range map[string]bool{
		"true": true, "1": true, "TRUE": true, "yes": true,
		"": false, "false": false, "False": false, "0": false,
	} {
		if got := downloadMustSucceed(ci); got != want {
			t.Errorf("downloadMustSucceed(%q) = %v, want %v", ci, got, want)
		}
	}
}

// requireServiceHost skips a test that starts the real services on a host
// start_local_services refuses by design: one not linux/amd64, or root (initdb
// refuses root). Those refusals are TestStartLocalServicesRefusesBeforeAnything's.
func requireServiceHost(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("local services support linux/amd64 only, this is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if os.Geteuid() == 0 {
		t.Skip("local services refuse root (initdb); the refusal is covered by TestStartLocalServicesRefusesBeforeAnything")
	}
}

// warmCache downloads and unpacks both archives once, serially, so the parallel
// cases never race on the shared repo cache. It first skips hosts the services
// refuse; a download failure ends the test as downloadFailed says.
func warmCache(t *testing.T) {
	t.Helper()
	requireServiceHost(t)
	tmp := t.TempDir()
	r := runBash(t, `
fetch_verified "$PG_JAR_URL" "$LOCAL_SERVICES_LIB_DIR/../.local/cache/embedded-postgres-${PG_VERSION}.jar" "$PG_JAR_SHA256" || exit $?
fetch_verified "$VALKEY_URL" "$LOCAL_SERVICES_LIB_DIR/../.local/cache/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz" "$VALKEY_SHA256" || exit $?
`, "TMPDIR="+tmp)
	if r.exit == 3 && strings.Contains(r.stderr, "download failed:") {
		downloadFailed(t, r.stderr)
	}
	if r.exit != 0 {
		t.Fatalf("fetching the pinned archives failed (exit %d): %s", r.exit, r.stderr)
	}
}

func pidAlive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndex(s, ") ")
	if i < 0 || i+2 >= len(s) {
		return false
	}
	return s[i+2] != 'Z'
}

func portOf(t *testing.T, hostPort string) string {
	t.Helper()
	// postgres://postgres@127.0.0.1:PORT/postgres?... or 127.0.0.1:PORT
	s := hostPort
	if i := strings.Index(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexAny(s, "/?"); i >= 0 {
		s = s[:i]
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		t.Fatalf("bad address %q: %v", hostPort, err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("service not on loopback 127.0.0.1: %q", hostPort)
	}
	return port
}

func waitDone(t *testing.T, w *wrapper) {
	t.Helper()
	select {
	case <-w.done:
	case <-time.After(60 * time.Second):
		t.Fatalf("wrapper did not end; stderr:\n%s", w.stderr())
	}
}

// assertStopped checks claim 3.4's after-state: no process that held the
// run's run.lock (the postmaster, its children and valkey) is alive, the ports
// refuse connections, and the run directory is gone. Requiring both a
// postgres and a valkey among the holders proves the real binaries keep the
// inherited descriptor, the identity cleanup relies on.
func assertStopped(t *testing.T, w *wrapper) {
	t.Helper()
	var pg, vk bool
	for _, p := range w.procs {
		pg = pg || strings.HasSuffix(p.exe, "/bin/postgres")
		vk = vk || strings.HasSuffix(p.exe, "/bin/valkey-server")
	}
	if !pg || !vk {
		t.Fatalf("expected a postgres and a valkey process holding the run's run.lock, got %v", w.procs)
	}
	for _, p := range w.procs {
		if pidAlive(p.pid) {
			t.Errorf("pid %d (%s) is still alive", p.pid, p.exe)
		}
	}
	for _, addr := range []string{w.pgURL, w.valkey} {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+portOf(t, addr), time.Second)
		if err == nil {
			closeOrLog(t, "probe connection", c)
			t.Errorf("port of %s still accepts connections", addr)
		}
	}
	if _, err := os.Stat(w.dir); err == nil {
		t.Errorf("run directory %s still exists", w.dir)
	}
}

func valkeyCmd(t *testing.T, addr, cmd string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOrLog(t, "valkey connection", c)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(cmd + "\r\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

// Claim 3.5: the services are up, exported and non-persistent.
func TestStartLocalServices(t *testing.T) {
	warmCache(t)
	w := startWrapper(t, t.TempDir(), "wait", false)

	pgPort, vPort := portOf(t, w.pgURL), portOf(t, w.valkey)
	if pgPort == vPort {
		t.Errorf("both services on port %s", pgPort)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, w.pgURL)
	if err != nil {
		t.Fatalf("trust-auth TCP connection as the URL says: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Logf("closing postgres connection: %v", err)
		}
	}()

	var version, user, db, fsync string
	if err := conn.QueryRow(ctx, `SELECT version(), current_user, current_database(), current_setting('fsync')`).Scan(&version, &user, &db, &fsync); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(version, "PostgreSQL 17") {
		t.Errorf("version = %q", version)
	}
	if user != "postgres" || db != "postgres" {
		t.Errorf("user/database = %s/%s, want postgres/postgres", user, db)
	}
	if fsync != "off" {
		t.Errorf("fsync = %s, want off", fsync)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE public.local_services_probe (id int PRIMARY KEY, v text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.local_services_probe VALUES (1, 'x')`); err != nil {
		t.Fatal(err)
	}
	var v string
	if err := conn.QueryRow(ctx, `SELECT v FROM public.local_services_probe WHERE id = 1`).Scan(&v); err != nil || v != "x" {
		t.Errorf("round trip: %q, %v", v, err)
	}

	if got := valkeyCmd(t, w.valkey, "PING"); got != "+PONG\r\n" {
		t.Errorf("PING = %q", got)
	}
	if got := valkeyCmd(t, w.valkey, "CONFIG GET appendonly"); !strings.Contains(got, "$2\r\nno\r\n") {
		t.Errorf("appendonly = %q, want no", got)
	}
	if got := valkeyCmd(t, w.valkey, "CONFIG GET save"); !strings.HasSuffix(got, "$0\r\n\r\n") {
		t.Errorf("save = %q, want empty", got)
	}

	b, err := os.ReadFile(libName)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "-w -t 60") {
		t.Error("pg_ctl readiness is not bounded by -w -t 60")
	}

	_ = w.cmd.Process.Signal(syscall.SIGTERM)
	waitDone(t, w)
	assertStopped(t, w)
}

// Claim 3.4: every enumerated ending removes the run.
func TestStopOnEveryEnding(t *testing.T) {
	warmCache(t)
	cases := []struct {
		name, ending string
		signal       syscall.Signal
		wantExit     int
	}{
		{"exit 0", "exit0", 0, 0},
		{"exit 3", "exit3", 0, 3},
		{"SIGINT", "wait", syscall.SIGINT, 143},
		{"SIGTERM", "wait", syscall.SIGTERM, 143},
		{"SIGHUP", "wait", syscall.SIGHUP, 143},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := startWrapper(t, t.TempDir(), c.ending, false)
			if c.signal != 0 {
				if !pidAlive(w.procs[0].pid) {
					t.Fatal("services not running before the signal")
				}
				_ = w.cmd.Process.Signal(c.signal)
			}
			waitDone(t, w)
			if w.exit != c.wantExit {
				t.Errorf("wrapper exit = %d, want %d (the case did not end the way it claims)", w.exit, c.wantExit)
			}
			assertStopped(t, w)
		})
	}
}

// Claim 3.7: a run killed with SIGKILL is swept by the next start.
func TestSweepStaleRuns(t *testing.T) {
	warmCache(t)
	tmp := t.TempDir()

	live := startWrapper(t, tmp, "wait", false)
	stale := startWrapper(t, tmp, "wait", false)

	// A stale run directory that no process refers to: the sweep removes it.
	decoy := filepath.Join(tmp, "pixelpace-it.decoy")
	if err := os.Mkdir(decoy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoy, "owner"), []byte("999999 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := stale.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, stale)
	// The honest exclusion of claim 3.4: no trap ran, so the services live on.
	for _, p := range stale.procs {
		if !pidAlive(p.pid) {
			t.Fatalf("pid %d died with the SIGKILLed wrapper; the case proves nothing", p.pid)
		}
	}

	// Same-user processes that refer to the stale run by path but do not
	// hold its run.lock: one standing in the run directory, one following
	// its postgres.log. The sweep stops the services and never signals these.
	decoys := map[string]*exec.Cmd{
		"standing in the stale run directory": exec.Command("sleep", "120"),
		"following its postgres.log":          exec.Command("tail", "-f", filepath.Join(stale.dir, "postgres.log")),
	}
	decoys["standing in the stale run directory"].Dir = stale.dir
	for name, c := range decoys {
		if err := c.Start(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	}
	time.Sleep(200 * time.Millisecond) // let each exec
	for name, c := range decoys {
		if left := procsReferring(t, stale.dir); !strings.Contains(strings.Join(left, "\n"), strconv.Itoa(c.Process.Pid)+" ") {
			t.Fatalf("%s: the decoy does not refer to the stale run; the case proves nothing: %v", name, left)
		}
	}

	// An independently started copy of the same pinned valkey-server, its
	// working directory and --dir the stale run directory, on its own port,
	// holding no run.lock descriptor: same binary and same paths as a
	// service of the stale run, yet not one of its processes.
	indep, indepAddr := startIndependentValkey(t, stale.dir)
	if left := procsReferring(t, stale.dir); !strings.Contains(strings.Join(left, "\n"), strconv.Itoa(indep.Process.Pid)+" ") {
		t.Fatalf("the independent valkey does not refer to the stale run; the case proves nothing: %v", left)
	}

	next := startWrapper(t, tmp, "exit0", false)
	waitDone(t, next)

	for _, p := range stale.procs {
		if pidAlive(p.pid) {
			t.Errorf("stale pid %d (%s) survived the sweep", p.pid, p.exe)
		}
	}
	if _, err := os.Stat(stale.dir); err == nil {
		t.Error("the stale run directory was not removed")
	}
	if _, err := os.Stat(decoy); err == nil {
		t.Error("the decoy run directory was not removed")
	}
	for name, c := range decoys {
		if !pidAlive(c.Process.Pid) {
			t.Errorf("%s: a same-user process that is not a service of the stale run was signalled", name)
		}
	}
	if !pidAlive(indep.Process.Pid) {
		t.Error("an independently started valkey-server naming the stale run was signalled")
	} else if got := valkeyCmd(t, indepAddr, "PING"); got != "+PONG\r\n" {
		t.Errorf("the independent valkey after the sweep: %q", got)
	}
	for _, p := range live.procs {
		if !pidAlive(p.pid) {
			t.Errorf("live run's pid %d (%s) was stopped", p.pid, p.exe)
		}
	}
	if _, err := os.Stat(filepath.Join(live.dir, "owner")); err != nil {
		t.Errorf("live run's directory was touched: %v", err)
	}
	if got := valkeyCmd(t, live.valkey, "PING"); got != "+PONG\r\n" {
		t.Errorf("live run's valkey: %q", got)
	}

	_ = live.cmd.Process.Signal(syscall.SIGTERM)
	waitDone(t, live)
	assertStopped(t, live)
}

// startIndependentValkey starts the pinned valkey-server of the repo cache
// from Go, with cwd and --dir set to dir, on a free loopback port, and waits
// until it answers PING. It inherits no run.lock descriptor.
func startIndependentValkey(t *testing.T, dir string) (*exec.Cmd, string) {
	t.Helper()
	r := runBash(t, `c="$LOCAL_SERVICES_LIB_DIR/../.local/cache"; extract_archives "$c" >&2 || exit 1; echo "$LS_VALKEY_HOME/bin/valkey-server"`, "TMPDIR="+t.TempDir())
	if r.exit != 0 {
		t.Fatalf("no pinned valkey-server: %s", r.stderr)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	closeOrLog(t, "port-finding listener", l)
	c := exec.Command(strings.TrimSpace(r.stdout), "--port", port, "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no", "--dir", dir)
	c.Dir = dir
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	addr := "127.0.0.1:" + port
	deadline := time.Now().Add(10 * time.Second)
	for {
		if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			closeOrLog(t, "probe connection", conn)
			if got := valkeyCmd(t, addr, "PING"); got == "+PONG\r\n" {
				return c, addr
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the independent valkey did not answer PING on %s", addr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Claim 3.8: a Valkey that cannot start fails the start by name and the
// caller's trap removes the Postgres already started.
func TestValkeyPortTaken(t *testing.T) {
	warmCache(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOrLog(t, "port-holding listener", l)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			// This goroutine can outlive the test, where t.Logf panics;
			// the listener only holds the port, so a close error is moot.
			_ = c.Close()
		}
	}()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)

	w := startWrapper(t, t.TempDir(), "exit0", true, "LOCAL_SERVICES_VALKEY_PORT="+port)
	waitDone(t, w)
	if w.exit == 0 {
		t.Fatal("start_local_services succeeded with the Valkey port occupied")
	}
	if !strings.Contains(w.stderr(), "START_FAILED rc=1") {
		t.Errorf("start did not fail with status 1: %s", w.stderr())
	}
	if !strings.Contains(w.stderr(), "Valkey") {
		t.Errorf("the error does not name Valkey: %s", w.stderr())
	}
	var pg *proc
	for i, p := range w.failedProcs {
		if strings.HasSuffix(p.exe, "/bin/postgres") {
			pg = &w.failedProcs[i]
		}
	}
	if pg == nil {
		t.Fatalf("no postmaster was recorded before the failure: %v", w.failedProcs)
	}
	for _, p := range w.failedProcs {
		if pidAlive(p.pid) {
			t.Errorf("pid %d (%s) is still running after the failed start", p.pid, p.exe)
		}
	}
	if _, err := os.Stat(w.failedDir); err == nil {
		t.Errorf("run directory %s still exists", w.failedDir)
	}
}
