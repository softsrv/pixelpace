package repocheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Claim 4.9: the real scripts/test-integration.sh loads the local provider
// and reaches start_local_services. checkProviderLoads runs a script with
// IT_SERVICES=local under a PATH whose `uname` reports Darwin/arm64: only a
// script that really calls the provider's start_local_services gets its
// refusal naming linux/x86_64, and it must come before any download, cache
// directory or run directory exists. No network, no services are needed.

// unameShim reports a host the local provider refuses.
const unameShim = `#!/bin/sh
case "$1" in
  -s) echo Darwin ;;
  -m) echo arm64 ;;
  *) echo Darwin ;;
esac
`

// providerRefusal is the provider's own refusal text (scripts/local-services.sh,
// require_supported_host).
const providerRefusal = "local services support linux/x86_64 only; this host is Darwin/arm64"

// checkProviderLoads returns every way the script at script fails to reach
// the local provider; none when it does.
func checkProviderLoads(script string) []string {
	var out []string
	work, err := os.MkdirTemp("", "repocheck-provider-")
	if err != nil {
		return []string{err.Error()}
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			out = append(out, fmt.Sprintf("removing %s: %v", work, err))
		}
	}()
	shim := filepath.Join(work, "bin")
	runBase := filepath.Join(work, "run")
	cache := filepath.Join(work, "cache")
	for _, d := range []string{shim, runBase} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return []string{err.Error()}
		}
	}
	if err := os.WriteFile(filepath.Join(shim, "uname"), []byte(unameShim), 0o755); err != nil {
		return []string{err.Error()}
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "PATH", name == "TMPDIR", name == "TEST_DATABASE_URL", name == "VALKEY_ADDR",
			strings.HasPrefix(name, "IT_"), strings.HasPrefix(name, "LOCAL_SERVICES_"):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"),
		"IT_SERVICES=local",
		"TMPDIR="+runBase,
		"LOCAL_SERVICES_CACHE="+cache,
		"LOCAL_SERVICES_DOWNLOAD_DEADLINE=1",
	)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", script)
	cmd.Dir = filepath.Dir(script)
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return append(out, fmt.Sprintf("%s did not finish within 60s", script))
	case err == nil:
		out = append(out, fmt.Sprintf("%s exited 0 on a Darwin/arm64 host with IT_SERVICES=local; want the provider's refusal", script))
	case !errors.As(err, &ee):
		return append(out, err.Error())
	}
	if !strings.Contains(stderr.String(), providerRefusal) {
		out = append(out, fmt.Sprintf("%s did not reach the local provider: no refusal %q in its stderr %q", script, providerRefusal, strings.TrimSpace(stderr.String())))
	}
	if _, err := os.Stat(cache); err == nil {
		out = append(out, fmt.Sprintf("%s created the cache directory before the host was refused", script))
	}
	if es, err := os.ReadDir(runBase); err != nil || len(es) > 0 {
		out = append(out, fmt.Sprintf("%s left %d entries in the run base before the host was refused (%v)", script, len(es), err))
	}
	return out
}

func TestTheIntegrationScriptLoadsTheLocalProvider(t *testing.T) {
	for _, p := range checkProviderLoads(filepath.Join(repoRoot(t), "scripts", "test-integration.sh")) {
		t.Error(p)
	}
}

// A script that only names the provider, or loads it only in Docker mode,
// must not satisfy the probe. Each fixture sits next to real copies of the
// provider and the helper, so only its own link to them differs.
func TestProviderProbeRefusesAScriptThatDoesNotLoadIt(t *testing.T) {
	root := repoRoot(t)
	for name, body := range map[string]string{
		"only echoes the provider's path": "#!/usr/bin/env bash\necho \"$(dirname \"$0\")/local-services.sh\"\nexit 1\n",
		"sources it only in docker mode": "#!/usr/bin/env bash\nset -euo pipefail\n" +
			"if [ \"$IT_SERVICES\" = docker ]; then\n  source \"$(dirname \"$0\")/local-services.sh\"\n  start_local_services\nfi\n" +
			"echo \"Error: no services for $IT_SERVICES\" >&2\nexit 1\n",
		"sources it but never starts it": "#!/usr/bin/env bash\nset -euo pipefail\nsource \"$(dirname \"$0\")/local-services.sh\"\nexit 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{"local-services.sh", "fetch-verified.sh"} {
				b, err := os.ReadFile(filepath.Join(root, "scripts", f))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, f), b, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			script := filepath.Join(dir, "test-integration.sh")
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			if ps := checkProviderLoads(script); !violationsContain(ps, "did not reach the local provider") {
				t.Errorf("want the probe to refuse the fixture, got %q", ps)
			}
		})
	}
}
