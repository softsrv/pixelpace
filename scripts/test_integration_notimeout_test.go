package scripts

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// With IT_SERVICES unset, Docker installed and neither timeout nor gtimeout on
// PATH (a stock macOS), the script must not treat the missing tool as an
// unreachable Docker: it stays on the Docker path and names the missing
// prerequisite, never falling back to local services. PATH holds only the
// docker stub and dirname (the script's one external call before the check),
// so timeout and gtimeout are absent whatever the host has.
func TestIntegrationScriptNoTimeoutStaysOnDocker(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	dirname, err := exec.LookPath("dirname")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "docker"), []byte(stubDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirname, filepath.Join(shim, "dirname")); err != nil {
		t.Fatal(err)
	}
	stubLog := filepath.Join(shim, "docker.log")
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}

	var base []string
	for _, kv := range isolatedEnv(os.Environ()) {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "LOCAL_SERVICES_") || name == "TMPDIR" {
			continue
		}
		base = append(base, kv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "scripts/test-integration.sh")
	cmd.Dir = ".."
	cmd.Env = append(base,
		"PATH="+shim,
		"STUB_LOG="+stubLog,
		"STUB_INFO=ok",
		"LOCAL_SERVICES_CACHE="+cache,
		"TMPDIR="+t.TempDir(),
	)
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
	stderr := errb.String()
	if exit == 0 {
		t.Fatalf("exit = 0, want the missing-timeout refusal\nstderr:\n%s", stderr)
	}
	if !strings.Contains(stderr, "GNU coreutils 'timeout' (or 'gtimeout') is required") {
		t.Errorf("stderr does not name the missing timeout prerequisite:\n%s", stderr)
	}
	for _, bad := range []string{"starting local Postgres", "Docker is not reachable", "local services support", "cleanup left"} {
		if strings.Contains(stderr, bad) {
			t.Errorf("stderr has %q:\n%s", bad, stderr)
		}
	}
	if entries, _ := os.ReadDir(cache); len(entries) != 0 {
		t.Errorf("a local archive was fetched into the cache: %v", entries)
	}
}
