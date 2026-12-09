package repocheck

import (
	"io/fs"
	"os"
	"path/filepath"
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
// digest, and breaking that download in the real tree is caught (claim 4.3).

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

// realTree copies what the guard reads (the workflow, the Makefile, the
// provider script and every *.sh the guard's walk finds) into a MapFS, so a
// case can edit one file and leave the rest real.
func realTree(t *testing.T) fstest.MapFS {
	t.Helper()
	root := os.DirFS(repoRoot(t))
	files, err := shellFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	m := fstest.MapFS{}
	for _, f := range append([]string{".github/workflows/ci.yml", "Makefile"}, files...) {
		b, err := fs.ReadFile(root, f)
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: b}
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

func TestRepoCI(t *testing.T) {
	root := os.DirFS(repoRoot(t))
	cfg := realConfig()

	t.Run("the real job passes the guard", func(t *testing.T) {
		for _, v := range checkRepo(root, cfg) {
			t.Error(v)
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
			"go build -ldflags=",             // build
			"./scripts/test-integration.sh",  // test-integration-env
			// sqlc-install downloads through the helper, with the pinned
			// release URL and the pinned digest as Make expands them.
			`./scripts/fetch-verified.sh "https://github.com/sqlc-dev/sqlc/releases/download/v1.31.1/sqlc_1.31.1_`,
		} {
			if !strings.Contains(all.String(), want) {
				t.Errorf("the dry-run of the CI steps does not print %q:\n%s", want, all.String())
			}
		}
		if steps := integrationStep(texts, cfg); len(steps) != 1 {
			t.Errorf("exactly one step must reach the integration script, found %v", steps)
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
			"Make's dry-run runs psql"},
		"a bare make in a CI recipe": {"Makefile", "\t@$(MAKE) --no-print-directory sqlc-generate", "\t@make --no-print-directory sqlc-generate",
			"runs a bare `make`"},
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
