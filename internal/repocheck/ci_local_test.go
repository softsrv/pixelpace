package repocheck

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// Claim 4.7: the guard holds on the repository's own tree. TestRepoCI runs the
// checker on the real workflow, Makefile and scripts, and proves the scan is
// not vacuous: Make's dry-run of the steps reaches the CI targets and the
// integration script, and the docker-mode markers of
// scripts/test-integration.sh are what keeps docker out of the rest of it.
// The sqlc download reaches the verified-fetch helper with the pinned URL and
// digest, the scripts holding the hard cases (the loopback /dev/tcp probe,
// without-docker.sh's DENIED_TOOLS) pass unedited, and each listed break of a
// copy of the real tree is caught: by checkRepo, by the provider probe
// (claim 4.9) or by the helper check (claim 4.8).

// repoRoot finds the repository by walking up from the test's directory to
// go.mod, so the test does not depend on how deep this package sits.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's directory")
		}
		dir = parent
	}
}

// realTree is the repository's checkout as git tracks it (trackedTree): what
// CI's checkout holds, so a case can edit one file and leave the rest real.
func realTree(t *testing.T) fstest.MapFS {
	t.Helper()
	m, err := trackedTree(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// edit replaces `old` with `new` in one file of the tree, failing when `old`
// is not there exactly once (so a case cannot go stale and pass unnoticed).
func edit(t *testing.T, m fstest.MapFS, file, old, new string) {
	t.Helper()
	src := string(m[file].Data)
	if n := strings.Count(src, old); n != 1 {
		t.Fatalf("%s holds %q %d times, want once: the case is stale", file, old, n)
	}
	m[file] = &fstest.MapFile{Data: []byte(strings.Replace(src, old, new, 1))}
}

// sqlcHelperCall is the sqlc download as Make prints it: the helper, a URL
// under the pinned release, a destination and a 64-hex digest.
var sqlcHelperCall = regexp.MustCompile(`\./scripts/fetch-verified\.sh "https://github\.com/sqlc-dev/sqlc/releases/download/v1\.31\.1/[^" ]+" "[^"]+" "[0-9a-f]{64}"`)

func TestRepoCI(t *testing.T) {
	root := realTree(t)
	cfg := realConfig()

	t.Run("the real job passes the guard", func(t *testing.T) {
		for _, v := range checkRepo(root, cfg) {
			t.Error(v)
		}
	})

	// The scripts that hold the guard's hard cases (a loopback /dev/tcp
	// probe, the DENIED_TOOLS data naming docker and psql) are scanned, not
	// skipped, so their passing above is not vacuous.
	t.Run("the real scripts with hard cases are scanned", func(t *testing.T) {
		files, err := shellFiles(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct{ file, holds string }{
			{"scripts/local-services.sh", `"/dev/tcp/127.0.0.1/$port"`},
			{"scripts/without-docker.sh", "DENIED_TOOLS=(docker psql"},
			{cfg.integrationScript, dockerBegin},
		} {
			if !slices.Contains(files, want.file) {
				t.Errorf("the guard's walk does not reach %s (found %v)", want.file, files)
				continue
			}
			src, err := fs.ReadFile(root, want.file)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(src), want.holds) {
				t.Errorf("%s no longer holds %q; this case no longer tests what it says", want.file, want.holds)
			}
		}
	})

	// The provider link is checked by running the script (claim 4.9): a copy
	// of the real scripts with the source line removed must be refused.
	t.Run("the integration script no longer sourcing the provider", func(t *testing.T) {
		dir := t.TempDir()
		for _, f := range []string{"test-integration.sh", "local-services.sh", "fetch-verified.sh"} {
			b, err := fs.ReadFile(root, "scripts/"+f)
			if err != nil {
				t.Fatal(err)
			}
			if f == "test-integration.sh" {
				m := fstest.MapFS{f: &fstest.MapFile{Data: b}}
				edit(t, m, f, "source \"$(dirname \"${BASH_SOURCE[0]}\")/local-services.sh\"\n", "")
				b = m[f].Data
			}
			if err := os.WriteFile(filepath.Join(dir, f), b, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if ps := checkProviderLoads(filepath.Join(dir, "test-integration.sh")); !violationsContain(ps, "did not reach the local provider") {
			t.Errorf("want the probe to refuse the script that no longer sources the provider, got %q", ps)
		}
	})

	wf, _ := fs.ReadFile(root, cfg.workflow)
	j, err := parseWorkflow(string(wf), cfg.jobID)
	if err != nil {
		t.Fatalf("parse the real workflow: %v", err)
	}
	targets, v := checkSteps(j, cfg)
	if len(v) > 0 {
		t.Fatalf("the real steps violate the guard: %v", v)
	}

	t.Run("Make's dry-run reaches the targets and script it claims to", func(t *testing.T) {
		texts, problems := dryRunSteps(root, j, targets)
		if len(problems) > 0 {
			t.Fatalf("dry-run problems: %v", problems)
		}
		var all strings.Builder
		for _, text := range texts {
			all.WriteString(text)
		}
		// One recipe line of each CI target, as Make prints it.
		for _, want := range []string{
			"gofmt -l .",                     // fmt-check
			"sqlc-install: no pinned sha256", // sqlc-install
			"sqlc generate -f db/sqlc.yaml",  // sqlc-check, through $(MAKE) sqlc-generate
			// sqlc-check as CI runs it, after sqlc-install put the binary
			// in .local/bin (Makefile's SQLC selects it when present).
			".local/bin/sqlc generate -f db/sqlc.yaml",
			"go build -ldflags=",            // build
			"./scripts/test-integration.sh", // test-integration-env
			// sqlc-install downloads through the helper, with the pinned
			// release URL and the pinned digest as Make expands them.
			`./scripts/fetch-verified.sh "https://github.com/sqlc-dev/sqlc/releases/download/v1.31.1/sqlc_1.31.1_`,
		} {
			if !strings.Contains(all.String(), want) {
				t.Errorf("the dry-run of the CI steps does not print %q:\n%s", want, all.String())
			}
		}
		// The helper call carries the pinned release URL and a full digest.
		if !sqlcHelperCall.MatchString(all.String()) {
			t.Errorf("the dry-run of the CI steps has no helper call matching %s:\n%s", sqlcHelperCall, all.String())
		}
		if steps := integrationStep(texts, cfg); len(steps) != 1 {
			t.Errorf("exactly one step must reach the integration script, found %v", steps)
		}
	})

	// The endpoint variables the guard requires are the ones the script's env
	// mode checks, in its own `for var in ...; do` line.
	t.Run("the required endpoints are the script's own", func(t *testing.T) {
		src, err := fs.ReadFile(root, cfg.integrationScript)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(`(?m)^\s*for var in ([A-Z_ ]+); do$`).FindStringSubmatch(string(src))
		if m == nil {
			t.Fatalf("%s: no `for var in ...; do` endpoint check found", cfg.integrationScript)
		}
		if got, want := strings.Fields(m[1]), cfg.integrationVars; strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s requires %v in env mode, the guard requires %v", cfg.integrationScript, got, want)
		}
	})

	// The valkey service and its endpoint removed together: the script still
	// needs VALKEY_ADDR in env mode, so the guard fails.
	t.Run("a service removed with its endpoint", func(t *testing.T) {
		m := realTree(t)
		edit(t, m, cfg.workflow, "      valkey:\n        image: valkey/valkey\n        ports:\n          - 6379:6379\n        options: >-\n          --health-cmd \"valkey-cli ping\"\n          --health-interval 10s\n          --health-timeout 5s\n          --health-retries 5\n", "")
		edit(t, m, cfg.workflow, "          VALKEY_ADDR: localhost:6379\n", "")
		if vs := checkRepo(m, cfg); !violationsContain(vs, "does not set VALKEY_ADDR") {
			t.Errorf("want the missing VALKEY_ADDR named, got %v", vs)
		}
	})

	// Each case breaks the real tree in one way; the guard must name it. A
	// case that stops failing means the scan went blind to that part.
	for name, c := range map[string]struct {
		file, old, new, want string
	}{
		"docker run in the script outside the markers": {"scripts/test-integration.sh", "# repocheck: docker-mode end\n\nif [ \"$IT_SERVICES\" = docker ]", "# repocheck: docker-mode end\n\ndocker run --rm hello-world\nif [ \"$IT_SERVICES\" = docker ]",
			"outside a marked docker-mode block"},
		"psql in the script": {"scripts/test-integration.sh", "# repocheck: docker-mode end\n\nif [ \"$IT_SERVICES\" = docker ]", "# repocheck: docker-mode end\n\npsql \"$TEST_DATABASE_URL\" -c 'select 1'\nif [ \"$IT_SERVICES\" = docker ]",
			"runs psql"},
		"an optional include beside .env": {"Makefile", "-include .env\n", "-include .env\n-include ci.mk\n",
			`"-include ci.mk"`},
		"psql in a CI recipe": {"Makefile", "\tgo build -ldflags=", "\tpsql -c 'select 1'\n\tgo build -ldflags=",
			"runs psql (psql -c 'select 1'): CI's make steps must not need it"},
		"a bare make in a CI recipe": {"Makefile", "\t@$(MAKE) --no-print-directory sqlc-generate", "\t@make --no-print-directory sqlc-generate",
			"runs a bare `make`"},
		"sqlc-check runs psql through the installed binary's branch": {"Makefile", "$(if $(wildcard $(SQLC_INSTALL_DIR)/sqlc),$(SQLC_INSTALL_DIR)/sqlc,sqlc)", "$(if $(wildcard $(SQLC_INSTALL_DIR)/sqlc),psql,sqlc)",
			"runs psql"},
		"uses with an empty value": {".github/workflows/ci.yml", "uses: actions/setup-go@v5", `uses: ""`,
			"empty or null value"},
		"sqlc downloaded with curl instead of the helper": {"Makefile", `./scripts/fetch-verified.sh "$(SQLC_URL)" "$$tmp/sqlc.tar.gz" "$(SQLC_SHA256)"`, `curl -fsSL -o "$$tmp/sqlc.tar.gz" "$(SQLC_URL)"`,
			"runs curl"},
		"sqlc built from source": {"Makefile", `./scripts/fetch-verified.sh "$(SQLC_URL)" "$$tmp/sqlc.tar.gz" "$(SQLC_SHA256)" || exit 1; \`, `go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) || exit 1; \`,
			"runs go install"},
		"a second URL beside the sqlc download": {"Makefile", `"$$tmp/sqlc.tar.gz" "$(SQLC_SHA256)" || exit 1`, `"$$tmp/sqlc.tar.gz" "$(SQLC_SHA256)" "https://example.com/x" || exit 1`,
			"the URL https://example.com/x"},
		"the local provider downloads with wget": {"scripts/local-services.sh", `fetch_verified "$VALKEY_URL"`, `wget -O - "$VALKEY_URL" >`,
			"downloads outside scripts/fetch-verified.sh: runs wget"},
		"sqlc built from source behind env": {"Makefile", `./scripts/fetch-verified.sh "$(SQLC_URL)" "$$tmp/sqlc.tar.gz" "$(SQLC_SHA256)" || exit 1; \`, `env GOBIN=x go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 || exit 1; \`,
			"runs go install"},
		"the port probe aimed at a named remote host": {"scripts/local-services.sh", `"/dev/tcp/127.0.0.1/$port"`, `"/dev/tcp/example.com/80"`,
			`opens /dev/tcp to the host "example.com"`},
		"the port probe aimed off loopback": {"scripts/local-services.sh", `"/dev/tcp/127.0.0.1/$port"`, `"/dev/tcp/$host/$port"`,
			`opens /dev/tcp to the host "$host"`},
	} {
		t.Run(name, func(t *testing.T) {
			m := realTree(t)
			edit(t, m, c.file, c.old, c.new)
			vs := checkRepo(m, cfg)
			if !violationsContain(vs, c.want) {
				t.Errorf("want a violation containing %q, got %v", c.want, vs)
			}
		})
	}

	// The real helper edited to install the file despite a mismatch is
	// refused by the helper check run in the same go test (claim 4.8).
	t.Run("the helper installing the file despite a mismatch", func(t *testing.T) {
		src, err := fs.ReadFile(root, fetchHelper)
		if err != nil {
			t.Fatal(err)
		}
		m := fstest.MapFS{fetchHelper: &fstest.MapFile{Data: src}}
		edit(t, m, fetchHelper, "  if [ \"$have\" != \"$want\" ]; then\n    rm -f \"$partial\"\n", "  if [ \"$have\" != \"$want\" ]; then\n    mv -f \"$partial\" \"$dest\"\n")
		broken := filepath.Join(t.TempDir(), "fetch-verified.sh")
		if err := os.WriteFile(broken, m[fetchHelper].Data, 0o755); err != nil {
			t.Fatal(err)
		}
		if ps := checkFetchHelper(broken); !violationsContain(ps, "a checksum mismatch: left a file at the destination") {
			t.Errorf("want the helper check to refuse the broken helper, got %q", ps)
		}
	})

	t.Run("the runner-docker markers are what allows docker in the script", func(t *testing.T) {
		src, err := fs.ReadFile(root, cfg.integrationScript)
		if err != nil {
			t.Fatal(err)
		}
		blocks, problems := parseDockerBlocks(string(src))
		if len(problems) > 0 || len(blocks) == 0 {
			t.Fatalf("%s: want well-formed docker-mode blocks, got %d blocks, problems %v", cfg.integrationScript, len(blocks), problems)
		}
		m := realTree(t)
		stripped := strings.NewReplacer(dockerBegin+"\n", "", dockerEnd+"\n", "").Replace(string(src))
		if stripped == string(src) {
			t.Fatal("no marker line found to strip")
		}
		m[cfg.integrationScript] = &fstest.MapFile{Data: []byte(stripped)}
		if vs := checkRepo(m, cfg); !violationsContain(vs, "outside a marked docker-mode block") {
			t.Errorf("with the markers removed the guard must flag docker in %s, got %v", cfg.integrationScript, vs)
		}
	})
}
