package scripts

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGo stands in for the go tool: `go run ./cmd/migrate-test` records the
// URL it would see, and `go test ...` records its environment and prints a
// passing test line, the shape the script's no-skip / some-pass check reads.
const fakeGo = `#!/bin/sh
case "$1" in
  run)
    echo "$*" >>"$FAKE_GO_DIR/calls"
    echo "$TEST_DATABASE_URL" >"$FAKE_GO_DIR/run.url"
    ;;
  test)
    echo "$*" >>"$FAKE_GO_DIR/calls"
    echo "$TEST_DATABASE_URL" >"$FAKE_GO_DIR/test.url"
    echo "$VALKEY_ADDR" >"$FAKE_GO_DIR/test.valkey"
    echo "--- PASS: TestFake (0.00s)"
    echo "ok  	fake	0.001s"
    ;;
  *)
    echo "$*" >>"$FAKE_GO_DIR/calls"
    echo "fake go: unexpected call: $*" >&2
    exit 97
    ;;
esac
`

type envRun struct {
	stdout, stderr string
	exit           int
	fakeDir        string
	marker         string
}

func (r envRun) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.fakeDir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// stoodIn lists the denied tools that ran (the stand-ins' marker file).
func (r envRun) stoodIn(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(r.marker)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// runScript runs scripts/test-integration.sh through scripts/without-docker.sh
// (failing docker, psql, timeout and gtimeout first on PATH, DOCKER_HOST at a
// missing socket) with a fake go ahead of the real one. env replaces the
// service variables: only the entries given are set.
func runScript(t *testing.T, env []string) envRun {
	t.Helper()
	fakeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeDir, "go"), []byte(fakeGo), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")

	cmd := exec.Command("bash", "scripts/without-docker.sh", "bash", "scripts/test-integration.sh")
	cmd.Dir = ".."
	var base []string
	for _, kv := range os.Environ() {
		name := strings.SplitN(kv, "=", 2)[0]
		switch name {
		case "IT_SERVICES", "TEST_DATABASE_URL", "VALKEY_ADDR", "DOCKER_HOST", "PATH":
			continue
		}
		base = append(base, kv)
	}
	cmd.Env = append(base,
		"PATH="+fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GO_DIR="+fakeDir,
		"WITHOUT_DOCKER_MARKER="+marker,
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
	return envRun{stdout: out.String(), stderr: errb.String(), exit: exit, fakeDir: fakeDir, marker: marker}
}

// Claims 2.5 and 2.9: env mode reaches go test and exits 0 without docker,
// psql, timeout or gtimeout, and hands the migrator and go test exactly the
// values it was given.
func TestIntegrationScriptEnvMode(t *testing.T) {
	const (
		url    = "postgres://u:p@db.example:6543/custom_db?sslmode=disable"
		valkey = "cache.example:7777"
	)
	r := runScript(t, []string{"IT_SERVICES=env", "TEST_DATABASE_URL=" + url, "VALKEY_ADDR=" + valkey})

	if r.exit != 0 {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", r.exit, r.stdout, r.stderr)
	}
	if got := r.stoodIn(t); got != "" {
		t.Fatalf("env mode ran denied tools: %q", got)
	}
	calls := r.read(t, "calls")
	if !strings.Contains(calls, "run ./cmd/migrate-test -timeout 120s") {
		t.Errorf("migrator was not run with the default 120s per-file timeout; go calls:\n%s", calls)
	}
	// -count=1 disables test result caching, so the PASS lines the script
	// checks cannot be replayed from an earlier run.
	if !strings.Contains(calls, "test -count=1 -tags integration -p 1 ") {
		t.Errorf("go test was not run with -count=1 -tags integration -p 1; go calls:\n%s", calls)
	}
	// Claim 2.9: the supplied values reach the migrator and go test unchanged.
	for _, c := range []struct{ file, want string }{
		{"run.url", url},
		{"test.url", url},
		{"test.valkey", valkey},
	} {
		if got := r.read(t, c.file); got != c.want {
			t.Errorf("%s = %q, want the supplied %q", c.file, got, c.want)
		}
	}
	// The migrator runs before go test.
	if i, j := strings.Index(calls, "run "), strings.Index(calls, "test "); i < 0 || j < 0 || i > j {
		t.Errorf("migrations must be applied before go test; go calls:\n%s", calls)
	}
}

// Claim 2.8: bad mode input is refused before any service is touched.
func TestIntegrationScriptRefusesBadInput(t *testing.T) {
	const url = "postgres://u:p@db.example:6543/x?sslmode=disable"
	cases := []struct {
		name string
		env  []string
		want []string // every one must appear in stderr
	}{
		{"env without TEST_DATABASE_URL", []string{"IT_SERVICES=env", "VALKEY_ADDR=v:1"}, []string{"TEST_DATABASE_URL"}},
		{"env with empty TEST_DATABASE_URL", []string{"IT_SERVICES=env", "TEST_DATABASE_URL=", "VALKEY_ADDR=v:1"}, []string{"TEST_DATABASE_URL"}},
		{"env without VALKEY_ADDR", []string{"IT_SERVICES=env", "TEST_DATABASE_URL=" + url}, []string{"VALKEY_ADDR"}},
		{"env with empty VALKEY_ADDR", []string{"IT_SERVICES=env", "TEST_DATABASE_URL=" + url, "VALKEY_ADDR="}, []string{"VALKEY_ADDR"}},
		{"unknown mode", []string{"IT_SERVICES=bogus", "TEST_DATABASE_URL=" + url, "VALKEY_ADDR=v:1"}, []string{"bogus", "env", "docker"}},
		{"empty mode", []string{"IT_SERVICES=", "TEST_DATABASE_URL=" + url, "VALKEY_ADDR=v:1"}, []string{"IT_SERVICES=", "env", "docker"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runScript(t, c.env)
			if r.exit == 0 {
				t.Fatalf("exit = 0, want non-zero\nstderr:\n%s", r.stderr)
			}
			for _, w := range c.want {
				if !strings.Contains(r.stderr, w) {
					t.Errorf("stderr does not name %q:\n%s", w, r.stderr)
				}
			}
			if got := r.stoodIn(t); got != "" {
				t.Errorf("a denied tool ran before the refusal: %q", got)
			}
			if calls := r.read(t, "calls"); calls != "" {
				t.Errorf("go was called before the refusal:\n%s", calls)
			}
		})
	}
}

// Claim 2.8: unset IT_SERVICES means docker mode. Docker is denied here, so
// the run stops at the docker gate (it names Docker) and never reaches go.
func TestIntegrationScriptDefaultsToDocker(t *testing.T) {
	r := runScript(t, []string{"TEST_DATABASE_URL=postgres://u:p@h:1/x", "VALKEY_ADDR=v:1"})
	if r.exit == 0 {
		t.Fatalf("exit = 0, want non-zero with docker denied\nstderr:\n%s", r.stderr)
	}
	if !strings.Contains(r.stderr, "Docker is not running or unreachable") {
		t.Errorf("stderr does not show the docker gate:\n%s", r.stderr)
	}
	if calls := r.read(t, "calls"); calls != "" {
		t.Errorf("go was called although docker mode never got services:\n%s", calls)
	}
}

// MIGRATION_TIMEOUT (whole seconds, as the old psql loop read it) reaches the
// migrator's -timeout in env mode; an invalid value is refused before go runs.
func TestIntegrationScriptMigrationTimeout(t *testing.T) {
	base := []string{"IT_SERVICES=env", "TEST_DATABASE_URL=postgres://u:p@h:1/x", "VALKEY_ADDR=v:1"}

	r := runScript(t, append(base, "MIGRATION_TIMEOUT=7"))
	if r.exit != 0 {
		t.Fatalf("exit = %d, want 0\nstderr:\n%s", r.exit, r.stderr)
	}
	calls := r.read(t, "calls")
	if !strings.Contains(calls, "run ./cmd/migrate-test -timeout 7s") {
		t.Errorf("MIGRATION_TIMEOUT=7 did not reach the migrator as -timeout 7s; go calls:\n%s", calls)
	}

	for _, bad := range []string{"0", "abc", "5s", "-3"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			r := runScript(t, append(base, "MIGRATION_TIMEOUT="+bad))
			if r.exit == 0 {
				t.Fatalf("exit = 0 for MIGRATION_TIMEOUT=%s", bad)
			}
			if !strings.Contains(r.stderr, "MIGRATION_TIMEOUT="+bad) {
				t.Errorf("stderr does not name the value:\n%s", r.stderr)
			}
			if calls := r.read(t, "calls"); calls != "" {
				t.Errorf("go was called despite the invalid value:\n%s", calls)
			}
		})
	}
}
