package scripts

import (
	"context"
	"fmt"
	"io"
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
	"syscall"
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

// closeOrLog closes c and logs a close error: such an error says nothing
// about the outcome under test, so it is reported, not fatal.
func closeOrLog(t *testing.T, what string, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Logf("closing %s: %v", what, err)
	}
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

// procsReferring lists this user's live processes whose command line or
// working directory names path: what cleanup must leave none of.
func procsReferring(t *testing.T, path string) []string {
	t.Helper()
	var left []string
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		pid, err := strconv.Atoi(filepath.Base(d))
		if err != nil || pid == os.Getpid() || !pidAlive(pid) {
			continue
		}
		cmd, _ := os.ReadFile(filepath.Join(d, "cmdline"))
		cwd, _ := os.Readlink(filepath.Join(d, "cwd"))
		if strings.Contains(string(cmd), path) || strings.HasPrefix(cwd, path) {
			left = append(left, fmt.Sprintf("%d cwd=%s cmd=%s", pid, cwd, strings.ReplaceAll(string(cmd), "\x00", " ")))
		}
	}
	return left
}

// killReferring SIGKILLs whatever still refers to path when a test ends, so a
// failing case leaves nothing behind.
func killReferring(t *testing.T, path string) {
	t.Cleanup(func() {
		for _, l := range procsReferring(t, path) {
			if pid, err := strconv.Atoi(strings.Fields(l)[0]); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

// startIn starts name args with its working directory at dir.
func startIn(t *testing.T, dir, name string, args ...string) *exec.Cmd {
	t.Helper()
	c := exec.Command(name, args...)
	c.Dir = dir
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	return c
}

// fakeServiceExe copies the program src (looked up on PATH) to bin/NAME of
// the pinned tree KIND ("pg" or "valkey") under a fresh cache, so a process
// started from it has the /proc/<pid>/exe and comm of a service this library
// installs, whatever it does: the look-alike that path-based identity would
// mistake for a run's service. A copy, not a link: the kernel resolves links.
func fakeServiceExe(t *testing.T, kind, name, src string) string {
	t.Helper()
	r := runBash(t, `case "$KIND" in
  pg) echo "postgres-${PG_VERSION}-${PG_JAR_SHA256:0:12}" ;;
  valkey) echo "valkey-${VALKEY_VERSION}-${VALKEY_SHA256:0:12}" ;;
esac`, "KIND="+kind)
	tree := strings.TrimSpace(r.stdout)
	if r.exit != 0 || tree == "" {
		t.Fatalf("no pinned tree for %q: %s", kind, r.stderr)
	}
	from, err := exec.LookPath(src)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), tree, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(bin, name)
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// makeRun creates a run directory at dir with its run.lock (and pgdata and a
// postgres.log, as a real run has) and returns the lock's path.
func makeRun(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "pgdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "postgres.log"), []byte("log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "run.lock")
}

// startHolder starts name args with its working directory at cwd, holding
// the lock file on an inherited descriptor, as a process launched by
// start_local_services holds its run's run.lock. The test process closes
// its own copy at once, as the owner shell does after a launch: a holder
// left in the test process would be signalled with the run.
func startHolder(t *testing.T, lock, cwd, name string, args ...string) *exec.Cmd {
	t.Helper()
	f, err := os.Open(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOrLog(t, "lock file", f)
	c := exec.Command(name, args...)
	c.Dir = cwd
	c.ExtraFiles = []*os.File{f}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	return c
}

// Findings pg-unrecorded-during-start, valkey-recorded-before-exec and
// run-path-is-not-process-identity, the class: a run's processes are exactly
// the processes holding its run.lock open (inherited at launch), compared by
// device and inode, never by a path. Every holder is stopped, whatever its
// name, whatever signal it ignores; a same-user process that only names the
// run directory, stands in it, reads its files or runs the same pinned binary
// there, or holds another run's lock, is never signalled; the directory goes
// once no holder is left, and a spent bound fails by name.
func TestStopRunDirFindsProcessesByRunDirectory(t *testing.T) {
	requireLinuxProc(t)
	base := t.TempDir()
	dir := filepath.Join(base, "pixelpace-it.case")
	lock := makeRun(t, dir)
	other := filepath.Join(base, "pixelpace-it.casex")
	otherLock := makeRun(t, other)
	killReferring(t, dir)
	killReferring(t, other)
	postgres := fakeServiceExe(t, "pg", "postgres", "sleep")
	pgCtl := fakeServiceExe(t, "pg", "pg_ctl", "bash")
	valkey := fakeServiceExe(t, "valkey", "valkey-server", "bash")
	holders := map[string]*exec.Cmd{
		// A postmaster standing in the run directory.
		"postgres standing in the run directory": startHolder(t, lock, dir, postgres, "120"),
		// A postmaster's child: its cwd is pgdata.
		"postgres standing in pgdata": startHolder(t, lock, filepath.Join(dir, "pgdata"), postgres, "120"),
		// Valkey with its cwd elsewhere and no argument naming the run.
		"valkey standing elsewhere": startHolder(t, lock, base, valkey, "-c", `while :; do sleep 0.2; done`),
		// A holder that ignores TERM is KILLed by a later round.
		"pg_ctl ignoring TERM": startHolder(t, lock, dir, pgCtl, "-c", `trap "" TERM; while :; do sleep 0.2; done`),
		// A launch killed before exec: whatever it runs, it holds the lock.
		"a plain sleep": startHolder(t, lock, base, "sleep", "120"),
	}
	nonHolders := map[string]*exec.Cmd{
		"a sleep standing in the run directory": startIn(t, dir, "sleep", "120"),
		"a tail following postgres.log":         startIn(t, base, "tail", "-f", filepath.Join(dir, "postgres.log")),
		"a shell naming the run in arguments":   startIn(t, base, "bash", "-c", `exec -a "$0" sleep 120`, dir+"/valkey-server"),
		// The same pinned binary path, standing in the run and naming it.
		"the pinned valkey-server in the run naming it": startIn(t, dir, valkey, "-c", `while :; do sleep 0.2; done`, "--dir", dir),
		// A holder of another run's lock under a look-alike directory.
		"a holder of a look-alike run's lock": startHolder(t, otherLock, other, valkey, "-c", `while :; do sleep 0.2; done`, dir+"/valkey-server"),
	}
	time.Sleep(300 * time.Millisecond) // let each exec

	r := runBash(t, `stop_run_dir "$DIR"`, "DIR="+dir)
	if r.exit != 0 {
		t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
	}
	for name, c := range holders {
		if !waitGone(c, 10*time.Second) {
			t.Errorf("%s: pid %d still runs after stop_run_dir", name, c.Process.Pid)
		}
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the run directory was not removed")
	}
	for name, c := range nonHolders {
		if !pidAlive(c.Process.Pid) {
			t.Errorf("%s: pid %d holds no lock of the run and was signalled", name, c.Process.Pid)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("the look-alike run was touched: %v", err)
	}

	t.Run("no run.lock means no launch: the directory is removed", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "pixelpace-it.nolock")
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		bystander := startIn(t, d, valkey, "-c", `while :; do sleep 0.2; done`, d)
		if r := runBash(t, `stop_run_dir "$DIR"`, "DIR="+d); r.exit != 0 {
			t.Fatalf("exit = %d, stderr: %s", r.exit, r.stderr)
		}
		if _, err := os.Stat(d); err == nil {
			t.Error("the directory was not removed")
		}
		if !pidAlive(bystander.Process.Pid) {
			t.Error("a process standing in a lock-less run was signalled")
		}
	})

	t.Run("a spent bound fails by name and keeps the directory", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "pixelpace-it.stuck")
		l := makeRun(t, d)
		killReferring(t, d)
		stuck := startHolder(t, l, base, pgCtl, "-c", `trap "" TERM; while :; do sleep 0.2; done`)
		time.Sleep(200 * time.Millisecond)
		r := runBash(t, `STOP_RUN_DIR_ROUNDS=1; stop_run_dir "$DIR"`, "DIR="+d)
		if r.exit == 0 {
			t.Fatal("stop_run_dir returned 0 with a holder still running")
		}
		if !strings.Contains(r.stderr, d) || !strings.Contains(r.stderr, "within 1 rounds") ||
			!strings.Contains(r.stderr, strconv.Itoa(stuck.Process.Pid)) {
			t.Errorf("the error must name the directory, the bound and the pid: %q", r.stderr)
		}
		if _, err := os.Stat(d); err != nil {
			t.Error("the directory was removed while a holder still ran")
		}
		if !pidAlive(stuck.Process.Pid) {
			t.Error("the stand-in died; the case proves nothing")
		}
	})
}

// Finding cleanup-wait-before-escalation, the class: stop_run_dir never
// blocks in wait on a live child of the shell doing cleanup. The cleaning
// shell itself launches each service as its own direct child holding the
// run.lock (as start_local_services launches Valkey), then one is stopped (SIGSTOP: TERM
// stays pending) or ignores TERM. Cleanup must KILL and reap each within the
// shutdown budget (round 1's 10s wait, then round 2's KILL).
func TestStopRunDirKillsAndReapsOwnLiveChildren(t *testing.T) {
	requireLinuxProc(t)
	valkey := fakeServiceExe(t, "valkey", "valkey-server", "bash")
	for _, form := range []string{"stopped with SIGSTOP", "ignoring TERM"} {
		t.Run(form, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "pixelpace-it.own")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			killReferring(t, dir)
			script := `: >"$DIR/run.lock"
run_lock_open "$DIR" || exit 1
"$VALKEY" -c 'trap "" TERM; while :; do sleep 0.2; done' >/dev/null 2>&1 </dev/null &
pid=$!
run_lock_close
sleep 0.3
if [ "$FORM" = "stopped with SIGSTOP" ]; then kill -STOP "$pid"; fi
echo "CHILD $pid"
stop_run_dir "$DIR"; rc=$?
if [ -e "/proc/$pid" ]; then echo "LEFT $pid"; fi
exit "$rc"`
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "-c", `source "$LIB"; `+script)
			cmd.Env = libEnv("LIB="+libPath(t), "DIR="+dir, "VALKEY="+valkey, "FORM="+form)
			var out, errb strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &errb
			// A killed shell's child may still hold the output pipes: stop
			// waiting for them so a blocked cleanup fails instead of hanging.
			cmd.WaitDelay = 2 * time.Second
			start := time.Now()
			err := cmd.Run()
			took := time.Since(start)
			if ctx.Err() != nil {
				t.Fatalf("cleanup blocked past 45s on its own live child (the shutdown budget is 6 rounds of 10s, the escalation comes in round 2): %s", out.String())
			}
			if err != nil {
				t.Fatalf("stop_run_dir failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errb.String())
			}
			if !strings.Contains(out.String(), "CHILD ") {
				t.Fatalf("the child was not started: %s %s", out.String(), errb.String())
			}
			if strings.Contains(out.String(), "LEFT ") {
				t.Errorf("the child is still present (alive or an unreaped zombie): %s", out.String())
			}
			if took > 30*time.Second {
				t.Errorf("cleanup took %s; KILL must follow round 1's 10s wait", took)
			}
			if _, err := os.Stat(dir); err == nil {
				t.Error("the run directory was not removed")
			}
		})
	}
}

// slowCache builds a cache of the real pinned archives and extracted trees in
// which one launcher (bin/pg_ctl or bin/valkey-server) touches MARK and waits
// a second before it execs the real binary: the window between a service's
// launch and its exec that an interrupt can land in.
func slowCache(t *testing.T, slow, mark string) string {
	t.Helper()
	warmCache(t)
	r := runBash(t, `c="$LOCAL_SERVICES_LIB_DIR/../.local/cache"; extract_archives "$c" || exit 1
c="$(cd "$c" && pwd)"
echo "$c/embedded-postgres-${PG_VERSION}.jar"
echo "$c/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz"
echo "$LS_PG_HOME"
echo "$LS_VALKEY_HOME"`, "TMPDIR="+t.TempDir())
	if r.exit != 0 {
		t.Fatalf("extracting the pinned archives failed: %s", r.stderr)
	}
	p := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(p) != 4 {
		t.Fatalf("unexpected output: %q", r.stdout)
	}
	cache := t.TempDir()
	for _, f := range p[:2] {
		if err := os.Symlink(f, filepath.Join(cache, filepath.Base(f))); err != nil {
			t.Fatal(err)
		}
	}
	for _, home := range p[2:] {
		bin := filepath.Join(cache, filepath.Base(home), "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(filepath.Join(home, "bin"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			real := filepath.Join(home, "bin", e.Name())
			if e.Name() == slow {
				writeExe(t, bin, e.Name(), fmt.Sprintf("touch %q\nsleep 1\nexec %q \"$@\"\n", mark, real))
				continue
			}
			if err := os.Symlink(real, filepath.Join(bin, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		// pg_ctl finds postgres next to itself, so the Postgres tree's other
		// directories are linked too.
		others, _ := os.ReadDir(home)
		for _, e := range others {
			if e.Name() != "bin" {
				_ = os.Symlink(filepath.Join(home, e.Name()), filepath.Join(cache, filepath.Base(home), e.Name()))
			}
		}
	}
	return cache
}

// startOwner runs the wrapper with the given cache and returns once MARK
// exists: the launch under test has begun and has not exec'd yet.
func startOwner(t *testing.T, tmp, cache, mark string) *wrapper {
	t.Helper()
	w := &wrapper{t: t, done: make(chan struct{})}
	var errb strings.Builder
	w.cmd = exec.Command("bash", "-c", `source "$LIB"; `+wrapperScript)
	w.cmd.Env = libEnv("LIB="+libPath(t), "TMPDIR="+tmp, "ENDING=wait", "LOCAL_SERVICES_CACHE="+cache)
	w.cmd.Stderr = &errb
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = w.cmd.Wait(); close(w.done) }()
	t.Cleanup(func() {
		_ = w.cmd.Process.Kill()
		<-w.done
	})
	deadline := time.Now().Add(120 * time.Second)
	for {
		if _, err := os.Stat(mark); err == nil {
			return w
		}
		select {
		case <-w.done:
			t.Fatalf("the wrapper ended before the launch under test began: %s", errb.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the launch under test did not begin in time")
		}
	}
}

// Finding pg-unrecorded-during-start, against the real Postgres: the owner is
// SIGKILLed while pg_ctl is starting the postmaster (no trap runs). The next
// sweep, run while the start is still before exec or once the postmaster
// runs on its own, leaves no process that refers to the run and removes it.
func TestSweepAfterOwnerKilledDuringPgCtlStart(t *testing.T) {
	requireServiceHost(t)
	requireLinuxProc(t)
	for _, when := range []string{"before the postmaster exists", "once the postmaster runs"} {
		t.Run(when, func(t *testing.T) {
			tmp := t.TempDir()
			killReferring(t, tmp+"/")
			mark := filepath.Join(t.TempDir(), "launched")
			cache := slowCache(t, "pg_ctl", mark)
			w := startOwner(t, tmp, cache, mark)
			if err := w.cmd.Process.Signal(syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			<-w.done
			if when == "once the postmaster runs" {
				deadline := time.Now().Add(60 * time.Second)
				for !postmasterIn(t, tmp) {
					if time.Now().After(deadline) {
						t.Fatalf("pg_ctl did not go on to start a postmaster; the case proves nothing: %v", procsReferring(t, tmp+"/"))
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
			r := runBash(t, `sweep_stale_runs`, "TMPDIR="+tmp)
			if r.exit != 0 {
				t.Fatalf("sweep exit = %d, stderr: %s", r.exit, r.stderr)
			}
			// Past the launcher's delay: a missed launch would have exec'd now.
			time.Sleep(2 * time.Second)
			if left := procsReferring(t, tmp+"/"); len(left) != 0 {
				t.Errorf("processes of the killed run survived the sweep: %v", left)
			}
			if postmasterIn(t, tmp) {
				t.Error("a postmaster of the killed run is still running")
			}
			if runs, _ := filepath.Glob(filepath.Join(tmp, "pixelpace-it.*")); len(runs) != 0 {
				t.Errorf("run directories left: %v", runs)
			}
		})
	}
}

// postmasterIn reports whether a postgres process names a directory under tmp.
func postmasterIn(t *testing.T, tmp string) bool {
	t.Helper()
	for _, l := range procsReferring(t, tmp+"/") {
		if strings.Contains(l, "/bin/postgres ") || strings.Contains(l, "postgres -D") {
			return true
		}
	}
	return false
}

// Finding valkey-recorded-before-exec, against the real Valkey: the owner is
// TERMed after Valkey's launch forked and before it exec'd. The owner's trap
// stops everything of the run; no Valkey comes up afterwards.
func TestOwnerTermedBetweenValkeyForkAndExec(t *testing.T) {
	requireServiceHost(t)
	requireLinuxProc(t)
	tmp := t.TempDir()
	killReferring(t, tmp+"/")
	mark := filepath.Join(t.TempDir(), "launched")
	cache := slowCache(t, "valkey-server", mark)
	w := startOwner(t, tmp, cache, mark)
	if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.done:
	case <-time.After(60 * time.Second):
		t.Fatal("the owner did not end after TERM")
	}
	// Past the launcher's delay: a missed child would have exec'd Valkey now.
	time.Sleep(2 * time.Second)
	if left := procsReferring(t, tmp+"/"); len(left) != 0 {
		t.Errorf("processes of the run survived the owner's cleanup: %v", left)
	}
	if runs, _ := filepath.Glob(filepath.Join(tmp, "pixelpace-it.*")); len(runs) != 0 {
		t.Errorf("run directories left: %v", runs)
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
	defer closeOrLog(t, "listener", l)
	var (
		mu   sync.Mutex
		held []net.Conn
	)
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			closeOrLog(t, "held connection", c)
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
