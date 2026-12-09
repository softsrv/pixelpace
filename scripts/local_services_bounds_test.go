package scripts

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Cleanup and time bounds of scripts/local-services.sh that need no real
// Postgres or Valkey: each case drives the library's own functions in real
// bash with stand-in processes and executables.

// writeExe writes an executable shell script and returns its path.
func writeExe(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// startSleep starts an unrelated long-lived process the test owns.
func startSleep(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command("sleep", "120")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	return c
}

// requireLinuxProc skips a test that reads /proc/<pid> (directly or through
// the library's pid helpers) on a host that has none, e.g. stock macOS. On
// the Linux CI runner it never skips.
func requireLinuxProc(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("needs Linux /proc; this host is %s", runtime.GOOS)
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skipf("needs /proc/<pid>/stat, absent here: %v", err)
	}
}

// requireGNUTimeout skips a test that runs the library's bounded Valkey probe
// on a host without GNU timeout (stock macOS); local mode itself refuses such
// a host by name.
func requireGNUTimeout(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("needs GNU timeout on PATH (local services refuse a host without it)")
	}
}

// requireSha256sum skips a test of fetch_verified on a host without GNU
// sha256sum (stock macOS ships only shasum); local mode supports linux only.
func requireSha256sum(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("needs sha256sum on PATH (fetch_verified checks digests with it)")
	}
}

func exeOf(t *testing.T, pid int) string {
	t.Helper()
	requireLinuxProc(t)
	p, err := filepath.EvalSymlinks(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// waitGone waits until the process has exited (Wait reaps it).
func waitGone(c *exec.Cmd, d time.Duration) bool {
	done := make(chan struct{})
	go func() { _, _ = c.Process.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Finding pg-unrecorded-during-start: a postmaster started by pg_ctl that has
// no procs line yet (the start was interrupted by TERM, or the owner was
// SIGKILLed, before pg_ctl returned) is still stopped, through
// pgdata/postmaster.pid and the binary named in pg_exe; a pid there that runs
// another binary is never signalled.
func TestStopRunDirFindsUnrecordedPostmaster(t *testing.T) {
	requireLinuxProc(t)
	newRun := func(t *testing.T, base string, pid int, exe string) string {
		t.Helper()
		dir := filepath.Join(base, "pixelpace-it.case")
		if err := os.MkdirAll(filepath.Join(dir, "pgdata"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "owner"), []byte("999999 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pg_exe"), []byte(exe+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pidFile := fmt.Sprintf("%d\n%s\n", pid, filepath.Join(dir, "pgdata"))
		if err := os.WriteFile(filepath.Join(dir, "pgdata", "postmaster.pid"), []byte(pidFile), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	for _, entry := range []string{"stop_run_dir", "sweep_stale_runs"} {
		t.Run(entry+" stops the postmaster with no procs line", func(t *testing.T) {
			base := t.TempDir()
			pm := startSleep(t)
			dir := newRun(t, base, pm.Process.Pid, exeOf(t, pm.Process.Pid))
			script := `stop_run_dir "$DIR"`
			if entry == "sweep_stale_runs" {
				script = `sweep_stale_runs`
			}
			r := runBash(t, script, "DIR="+dir, "TMPDIR="+base)
			if r.exit != 0 {
				t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
			}
			if !waitGone(pm, 10*time.Second) {
				t.Errorf("the unrecorded postmaster %d is still running", pm.Process.Pid)
			}
			if _, err := os.Stat(dir); err == nil {
				t.Error("the run directory was not removed")
			}
		})
	}

	t.Run("a pid file naming another binary is never signalled", func(t *testing.T) {
		base := t.TempDir()
		other := startSleep(t)
		dir := newRun(t, base, other.Process.Pid, "/opt/not/the/bin/postgres")
		r := runBash(t, `stop_run_dir "$DIR"`, "DIR="+dir)
		if r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		if !pidAlive(other.Process.Pid) {
			t.Error("a process whose binary is not the recorded postgres was signalled")
		}
	})

	t.Run("pg_exe is written before pg_ctl runs", func(t *testing.T) {
		b, err := os.ReadFile(libName)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		w, s := strings.Index(src, `>"$dir/pg_exe"`), strings.Index(src, `"$LS_PG_HOME/bin/pg_ctl" -D`)
		if w < 0 || s < 0 || w > s {
			t.Errorf("pg_exe must be written before pg_ctl starts the postmaster (write at %d, pg_ctl at %d)", w, s)
		}
	})
}

// Finding valkey-recorded-before-exec: the recorded binary is the one the
// caller executed, never what /proc/PID/exe reads at the time (a child forked
// by & that has not reached exec reads as bash).
func TestRecordProcRecordsTheExecutedBinary(t *testing.T) {
	dir := t.TempDir()
	target := writeExe(t, dir, "valkey-server", "exit 0\n")
	link := filepath.Join(dir, "link-to-server")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// $$ is a bash, the state of a child that has not exec'd yet.
	r := runBash(t, `record_proc "$D" "$$" "$EXE"; echo "$$"`, "D="+dir, "EXE="+link)
	if r.exit != 0 {
		t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
	}
	b, err := os.ReadFile(filepath.Join(dir, "procs"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(r.stdout) + "\t" + target + "\n"
	if string(b) != want {
		t.Errorf("procs = %q, want %q (the canonical executed binary, not the forked shell)", string(b), want)
	}
}

// Finding valkey-probe-without-deadline: a listener that accepts and never
// answers INFO fails one probe within VALKEY_PROBE_SECONDS instead of hanging.
func TestValkeyAnswersIsBounded(t *testing.T) {
	requireGNUTimeout(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var (
		mu   sync.Mutex
		held []net.Conn
	)
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c) // accepted, never answered
			mu.Unlock()
		}
	}()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	dir := t.TempDir()
	// A CLI that sends INFO and waits for the reply, as valkey-cli does.
	cli := writeExe(t, dir, "valkey-cli", `exec 3<>"/dev/tcp/$2/$4" || exit 1
printf 'INFO server\r\n' >&3
exec cat <&3
`)
	answering := writeExe(t, dir, "answering-cli", `printf '# Server\r\nprocess_id:%s\r\n' "$PID_WANT"`)

	t.Run("a silent listener fails the probe in bounded time", func(t *testing.T) {
		start := time.Now()
		r := runBash(t, `valkey_answers "$CLI" "$PORT" 4242`, "CLI="+cli, "PORT="+port)
		elapsed := time.Since(start)
		if r.exit == 0 {
			t.Error("a listener that never answered was taken as Valkey")
		}
		if elapsed > 10*time.Second {
			t.Errorf("the probe took %v; it must end within VALKEY_PROBE_SECONDS", elapsed)
		}
	})
	t.Run("the answer must carry this process id", func(t *testing.T) {
		if r := runBash(t, `valkey_answers "$CLI" "$PORT" 4242`, "CLI="+answering, "PORT="+port, "PID_WANT=4242"); r.exit != 0 {
			t.Errorf("the matching answer was refused: %s", r.stderr)
		}
		if r := runBash(t, `valkey_answers "$CLI" "$PORT" 4242`, "CLI="+answering, "PORT="+port, "PID_WANT=42421"); r.exit == 0 {
			t.Error("an answer from another process id was accepted")
		}
	})
}

// Finding download-retry-deadline: a host that answers a retryable status
// with a long Retry-After cannot hold the download past
// LOCAL_SERVICES_DOWNLOAD_DEADLINE; it ends as a named download failure
// (exit 3) leaving no file.
func TestFetchVerifiedDeadline(t *testing.T) {
	requireSha256sum(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "a.bin")
	start := time.Now()
	r := runBash(t, `fetch_verified "$URL" "$DEST" "$SHA"`,
		"URL="+srv.URL+"/a.bin", "DEST="+dest, "SHA="+sha([]byte("x")),
		"no_proxy=127.0.0.1", "NO_PROXY=127.0.0.1", "LOCAL_SERVICES_DOWNLOAD_DEADLINE=2")
	elapsed := time.Since(start)
	if r.exit != 3 {
		t.Fatalf("exit = %d, want 3; stderr: %s", r.exit, r.stderr)
	}
	if elapsed > 20*time.Second {
		t.Errorf("the download took %v; a 60s Retry-After outran the 2s retry budget", elapsed)
	}
	if !strings.Contains(r.stderr, "download failed:") || !strings.Contains(r.stderr, "bounded by 2s") {
		t.Errorf("the message must name the download failure and its budget: %q", r.stderr)
	}
	if _, err := os.Stat(dest); err == nil {
		t.Error("dest exists after a timed-out download")
	}
	if p := partials(t, dest); len(p) != 0 {
		t.Errorf("partial files left: %v", p)
	}
}
