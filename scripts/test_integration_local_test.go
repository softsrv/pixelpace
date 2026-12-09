package scripts

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Tests of how scripts/test-integration.sh picks local services: used when
// Docker is unreachable (or IT_SERVICES=local), never when Docker answers or
// IT_SERVICES asks for docker.

// stubDocker stands in for docker: it logs its arguments to $STUB_LOG, `info`
// succeeds only when STUB_INFO=ok, `ps` and `rm` succeed quietly (the sweep
// and the cleanup), and everything else, `pull` included, fails so the Docker
// branch ends fast.
const stubDocker = `#!/bin/sh
echo "$*" >>"$STUB_LOG"
case "$1" in
  info) [ "$STUB_INFO" = ok ] || exit 1 ;;
  ps|rm) exit 0 ;;
  *) exit 1 ;;
esac
`

type localRun struct {
	stdout, stderr string
	exit           int
	stubLog        string
	goCalls        string
	tmp            string // the run's TMPDIR
}

// runLocalScript runs the real scripts/test-integration.sh with the stub
// docker first on PATH. The script's configuration and service variables of
// the caller are cleared; env adds the case's own. realGo false puts the fake
// go (env test) ahead of the real one.
func runLocalScript(t *testing.T, env []string, realGo bool, args ...string) localRun {
	t.Helper()
	if _, err := exec.LookPath("timeout"); err != nil {
		if _, err := exec.LookPath("gtimeout"); err != nil {
			t.Skip("neither timeout nor gtimeout on PATH: the script cannot probe docker")
		}
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "docker"), []byte(stubDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	pathDirs := shim
	if !realGo {
		if err := os.WriteFile(filepath.Join(shim, "go"), []byte(fakeGo), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tmp := t.TempDir()
	stubLog := filepath.Join(shim, "docker.log")

	var base []string
	for _, kv := range isolatedEnv(os.Environ()) {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "LOCAL_SERVICES_") || name == "TMPDIR" {
			continue
		}
		base = append(base, kv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", append([]string{"scripts/test-integration.sh"}, args...)...)
	cmd.Dir = ".."
	cmd.Env = append(base,
		"PATH="+pathDirs+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GO_DIR="+shim,
		"STUB_LOG="+stubLog,
		"TMPDIR="+tmp,
	)
	cmd.Env = append(cmd.Env, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	exit := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		exit = ee.ExitCode()
	}
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return string(b)
	}
	return localRun{
		stdout: out.String(), stderr: errb.String(), exit: exit,
		stubLog: read(stubLog), goCalls: read(filepath.Join(shim, "calls")), tmp: tmp,
	}
}

// leftovers lists run directories under tmp and processes whose command line
// names tmp: what a run that cleaned up after itself does not leave.
func leftovers(t *testing.T, tmp string) []string {
	t.Helper()
	var left []string
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		left = append(left, "file:"+e.Name())
	}
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		b, err := os.ReadFile(p)
		if err == nil && bytes.Contains(b, []byte(tmp)) {
			left = append(left, "process:"+filepath.Base(filepath.Dir(p))+" "+strings.ReplaceAll(string(b), "\x00", " "))
		}
	}
	return left
}

// Claim 3.1: with Docker unreachable and IT_SERVICES unset, the script starts
// the pinned local services, migrates, runs the filtered integration test
// without a skip and leaves nothing running. The same holds for
// IT_SERVICES=local with a Docker that would answer.
func TestIntegrationScriptLocalServices(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("local services support linux/amd64 only, this is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if os.Geteuid() == 0 {
		// initdb refuses root: the run ends at the named refusal.
		r := runLocalScript(t, nil, true, "-run", "TestMigration000020ReversibleIntegration")
		if r.exit == 0 || !strings.Contains(r.stderr, "cannot run as root") {
			t.Fatalf("as root: exit = %d, want the named root refusal\nstderr:\n%s", r.exit, r.stderr)
		}
		return
	}
	requireServiceHost(t)

	cases := []struct {
		name   string
		env    []string
		relTmp bool // TMPDIR is an existing repo-relative directory
	}{
		{"docker down, IT_SERVICES unset", []string{"STUB_INFO=down"}, false},
		{"IT_SERVICES=local, docker up", []string{"STUB_INFO=ok", "IT_SERVICES=local"}, false},
		// Finding relative-tmpdir-launch-paths: a relative TMPDIR is resolved
		// by abs_dir under ./, never through CDPATH. The case exports a CDPATH
		// holding a decoy directory of the same relative name: a bare cd
		// would jump there and print it, giving a two-line run base.
		{"IT_SERVICES=local, repo-relative TMPDIR", []string{"STUB_INFO=down", "IT_SERVICES=local"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A fresh, empty, isolated cache: the script itself must download
			// and verify both pinned archives; nothing is prewarmed.
			cache := filepath.Join(t.TempDir(), "cache")
			env := append(append([]string{}, c.env...), "LOCAL_SERVICES_CACHE="+cache)
			relTmp, decoy := "", ""
			var err error
			if c.relTmp {
				if err := os.MkdirAll(filepath.Join("..", ".local"), 0o755); err != nil {
					t.Fatal(err)
				}
				abs, err := os.MkdirTemp(filepath.Join("..", ".local"), "tmp-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(abs) })
				// Relative to the repo root, where the script runs.
				relTmp = filepath.Join(".local", filepath.Base(abs))
				env = append(env, "TMPDIR="+relTmp)
				decoyRoot := t.TempDir()
				decoy = filepath.Join(decoyRoot, relTmp)
				if err := os.MkdirAll(decoy, 0o755); err != nil {
					t.Fatal(err)
				}
				env = append(env, "CDPATH="+decoyRoot)
			}
			r := runLocalScript(t, env, true, "-run", "TestMigration000020ReversibleIntegration")
			if relTmp != "" {
				// Leftovers are looked for by the absolute run base.
				if r.tmp, err = filepath.Abs(filepath.Join("..", relTmp)); err != nil {
					t.Fatal(err)
				}
			}
			if r.exit == 3 && strings.Contains(r.stderr, "download failed:") {
				downloadFailed(t, r.stderr)
			}
			if r.exit != 0 {
				t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", r.exit, r.stdout, r.stderr)
			}
			for _, name := range []string{"embedded-postgres-17.6.0.jar", "valkey-8.1.4-noble-x86_64.tar.gz"} {
				if _, err := os.Stat(filepath.Join(cache, name)); err != nil {
					t.Errorf("the script did not fetch %s into the empty cache: %v", name, err)
				}
			}
			if !strings.Contains(r.stdout, "--- PASS: TestMigration000020ReversibleIntegration") {
				t.Errorf("the filtered test did not pass:\n%s", r.stdout)
			}
			if strings.Contains(r.stdout, "--- SKIP:") {
				t.Errorf("a test skipped:\n%s", r.stdout)
			}
			if strings.Contains(r.stubLog, "pull ") || strings.Contains(r.stubLog, "run ") {
				t.Errorf("the docker path ran:\n%s", r.stubLog)
			}
			if left := leftovers(t, r.tmp); len(left) != 0 {
				t.Errorf("the run left behind: %v", left)
			}
			if decoy != "" {
				if left := leftovers(t, decoy); len(left) != 0 {
					t.Errorf("the run used the CDPATH decoy %s: %v", decoy, left)
				}
			}
		})
	}
}

// Claim 3.6: local services are used only when Docker is unreachable and
// IT_SERVICES is not docker or env. Each case runs the script with an empty
// cache and the fake go; a download or a local process would show as a
// cache entry, a run directory, or a go call.
func TestIntegrationScriptLocalOnlyWhenDockerUnreachable(t *testing.T) {
	cases := []struct {
		name       string
		env        []string
		wantStderr string
		wantDocker string // a command the docker stub must have seen
	}{
		{"docker up, IT_SERVICES unset", []string{"STUB_INFO=ok"}, "Failed to pull image", "pull"},
		{"docker up, IT_SERVICES=docker", []string{"STUB_INFO=ok", "IT_SERVICES=docker"}, "Failed to pull image", "pull"},
		{"docker down, IT_SERVICES=docker", []string{"STUB_INFO=down", "IT_SERVICES=docker"}, "Docker is not running or unreachable", "info"},
		{
			"docker down, IT_SERVICES=env",
			[]string{"STUB_INFO=down", "IT_SERVICES=env", "TEST_DATABASE_URL=postgres://u:p@h:1/x", "VALKEY_ADDR=v:1"},
			"", "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := filepath.Join(t.TempDir(), "cache")
			if err := os.Mkdir(cache, 0o755); err != nil {
				t.Fatal(err)
			}
			r := runLocalScript(t, append(c.env, "LOCAL_SERVICES_CACHE="+cache), false)
			if c.wantDocker == "" {
				// env mode: services are used as given, docker is never asked.
				if r.exit != 0 || r.stubLog != "" {
					t.Errorf("env mode: exit = %d, docker calls = %q\nstderr:\n%s", r.exit, r.stubLog, r.stderr)
				}
			} else {
				if r.exit == 0 {
					t.Fatalf("exit = 0, want a docker failure\nstderr:\n%s", r.stderr)
				}
				if !strings.Contains(r.stderr, c.wantStderr) {
					t.Errorf("stderr lacks %q:\n%s", c.wantStderr, r.stderr)
				}
				if !strings.Contains(r.stubLog, c.wantDocker) {
					t.Errorf("the docker path did not run (stub saw %q):\n%s", c.wantDocker, r.stubLog)
				}
				if strings.Contains(r.stderr, "starting local Postgres") {
					t.Errorf("fell back to local services:\n%s", r.stderr)
				}
				if r.goCalls != "" {
					t.Errorf("go was called although no services came up:\n%s", r.goCalls)
				}
			}
			if entries, _ := os.ReadDir(cache); len(entries) != 0 {
				t.Errorf("a local archive was fetched into the cache: %v", entries)
			}
			if left := leftovers(t, r.tmp); len(left) != 0 {
				t.Errorf("a local service or run directory exists: %v", left)
			}
		})
	}
}
