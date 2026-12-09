package scripts

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// scriptConfigVars is every variable scripts/test-integration.sh or
// scripts/without-docker.sh reads as configuration, plus the ones runScript
// sets itself. The caller's values of these never reach the script under test
// (a `MIGRATION_TIMEOUT=7 make test-integration-env` run reaches this test
// through the nested go test), so a case sees only the defaults and its own
// entries. TestScriptConfigVarsComplete keeps the list in step with the script.
var scriptConfigVars = map[string]bool{
	"IT_SERVICES":           true,
	"TEST_DATABASE_URL":     true,
	"VALKEY_ADDR":           true,
	"MIGRATION_TIMEOUT":     true,
	"IT_TIMEOUT":            true,
	"PULL_TIMEOUT":          true,
	"DOCKER_TIMEOUT":        true,
	"PROBE_TIMEOUT":         true,
	"READY_ATTEMPTS":        true,
	"READY_INTERVAL":        true,
	"DOCKER_HOST":           true,
	"WITHOUT_DOCKER_MARKER": true,
	"FAKE_GO_DIR":           true,
	"PATH":                  true,
}

// isolatedEnv drops every scriptConfigVars entry from environ.
func isolatedEnv(environ []string) []string {
	var base []string
	for _, kv := range environ {
		if scriptConfigVars[strings.SplitN(kv, "=", 2)[0]] {
			continue
		}
		base = append(base, kv)
	}
	return base
}

// configReadPattern matches a script's read of a variable with a default
// (${NAME-x} or ${NAME:-x}), the shape a configuration knob takes.
var configReadPattern = regexp.MustCompile(`\$\{([A-Z_][A-Z0-9_]*):?-`)

// The class: a variable the script reads as configuration but runScript
// inherits from the caller would let outer configuration override the
// defaults a case tests. Every defaulted read must be stripped.
func TestScriptConfigVarsComplete(t *testing.T) {
	seen := 0
	for _, f := range []string{"test-integration.sh", "without-docker.sh"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range configReadPattern.FindAllStringSubmatch(string(b), -1) {
			seen++
			if !scriptConfigVars[m[1]] {
				t.Errorf("%s reads %s with a default, but runScript would inherit the caller's value: add it to scriptConfigVars", f, m[1])
			}
		}
	}
	if seen == 0 {
		t.Fatal("found no defaulted variable reads; the pattern no longer matches the scripts")
	}
}

// The defaults hold even when the test process itself carries nondefault
// values of the script's configuration (as a `MIGRATION_TIMEOUT=7 make
// test-integration-env` run gives the nested go test).
func TestIntegrationScriptIgnoresCallerConfig(t *testing.T) {
	t.Setenv("MIGRATION_TIMEOUT", "7")
	t.Setenv("IT_TIMEOUT", "3s")
	t.Setenv("IT_SERVICES", "bogus")
	t.Setenv("TEST_DATABASE_URL", "postgres://leaked:leaked@leaked:1/leaked")
	t.Setenv("VALKEY_ADDR", "leaked:1")

	const (
		url    = "postgres://u:p@db.example:6543/custom_db?sslmode=disable"
		valkey = "cache.example:7777"
	)
	r := runScript(t, []string{"IT_SERVICES=env", "TEST_DATABASE_URL=" + url, "VALKEY_ADDR=" + valkey})
	if r.exit != 0 {
		t.Fatalf("exit = %d, want 0\nstderr:\n%s", r.exit, r.stderr)
	}
	calls := r.read(t, "calls")
	if !strings.Contains(calls, "run ./cmd/migrate-test -timeout 120s") {
		t.Errorf("the caller's MIGRATION_TIMEOUT=7 leaked in; want the default -timeout 120s; go calls:\n%s", calls)
	}
	if !strings.Contains(calls, "-timeout 15m ") {
		t.Errorf("the caller's IT_TIMEOUT leaked in; want the default -timeout 15m; go calls:\n%s", calls)
	}
	if got := r.read(t, "test.url"); got != url {
		t.Errorf("test.url = %q, want the case's %q", got, url)
	}
	if got := r.read(t, "test.valkey"); got != valkey {
		t.Errorf("test.valkey = %q, want the case's %q", got, valkey)
	}

	// A variable the case leaves out stays unset, whatever the caller had.
	r = runScript(t, []string{"IT_SERVICES=env", "VALKEY_ADDR=" + valkey})
	if r.exit == 0 || !strings.Contains(r.stderr, "TEST_DATABASE_URL") {
		t.Errorf("the caller's TEST_DATABASE_URL leaked in: exit = %d\nstderr:\n%s", r.exit, r.stderr)
	}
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
	cmd.Env = append(isolatedEnv(os.Environ()),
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

// Claim 2.8, kept by claim 3.6: IT_SERVICES=docker means docker mode and never
// falls back to local services. Docker is denied here, so the run stops at the
// docker gate (it names Docker) and never reaches go.
func TestIntegrationScriptDockerMode(t *testing.T) {
	r := runScript(t, []string{"IT_SERVICES=docker", "TEST_DATABASE_URL=postgres://u:p@h:1/x", "VALKEY_ADDR=v:1"})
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
