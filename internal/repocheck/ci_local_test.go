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
// not vacuous: the closure of the steps reaches both integration scripts, the
// sqlc download is judged pinned and verified (and each way of breaking that
// in the real Makefile is caught), and the runner-docker markers of
// scripts/test-integration.sh are what keeps docker out of the rest of it.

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

// realTree copies what the guard reads (the workflow, the Makefile and every
// script) into a MapFS, so a case can edit one file and leave the rest real.
func realTree(t *testing.T) fstest.MapFS {
	t.Helper()
	root := os.DirFS(repoRoot(t))
	m := fstest.MapFS{}
	for _, f := range []string{".github/workflows/ci.yml", "Makefile"} {
		b, err := fs.ReadFile(root, f)
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: b}
	}
	entries, err := fs.ReadDir(root, "scripts")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sh") {
			continue
		}
		b, err := fs.ReadFile(root, "scripts/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		m["scripts/"+e.Name()] = &fstest.MapFile{Data: b}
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
	mf, _ := fs.ReadFile(root, cfg.makefile)
	mk := parseMakefile(string(mf))
	j, err := parseWorkflow(string(wf), cfg.jobID)
	if err != nil {
		t.Fatalf("parse the real workflow: %v", err)
	}
	targets, v := checkSteps(j, mk, cfg)
	if len(v) > 0 {
		t.Fatalf("the real steps violate the guard: %v", v)
	}
	var roots []string
	for _, tg := range targets {
		roots = append(roots, tg)
	}

	t.Run("the scan reaches the scripts and targets it claims to", func(t *testing.T) {
		r := closure(root, mk, roots)
		for _, s := range []string{"scripts/test-integration.sh", "scripts/local-services.sh"} {
			if !r.hasScript(s) {
				t.Errorf("the closure of the CI steps does not reach %s; reached %v", s, r.scriptPaths())
			}
		}
		have := map[string]bool{}
		for _, tg := range r.targets {
			have[tg] = true
		}
		for _, tg := range []string{"fmt-check", "sqlc-install", "sqlc-check", "build", "test-integration-env"} {
			if !have[tg] {
				t.Errorf("the closure of the CI steps does not reach make target %q; reached %v", tg, r.targets)
			}
		}
		if steps := integrationStep(root, mk, targets, cfg); len(steps) != 1 {
			t.Errorf("exactly one step must reach the integration script, found %v", steps)
		}
	})

	t.Run("the sqlc download is classified pinned and verified", func(t *testing.T) {
		recipe := strings.Join(mk.targets["sqlc-install"].recipe, "\n")
		text, unresolved := resolveVars(recipe, mk, nil)
		if len(unresolved) > 0 {
			t.Errorf("sqlc-install resolves through names defined nowhere: %v", unresolved)
		}
		if !strings.Contains(text, "https://github.com/sqlc-dev/sqlc/releases/download/"+mk.vars["SQLC_VERSION"]+"/") {
			t.Fatalf("sqlc-install's URL does not resolve to the pinned release: %s", text)
		}
		if got := scanUnit(makeUnit+`"sqlc-install"`, mk.targets["sqlc-install"].recipe, strings.Split(text, "\n"), nil); len(got) > 0 {
			t.Errorf("the guard does not accept sqlc-install as pinned and verified: %v", got)
		}
	})

	// Each case breaks the real tree in one way; the guard must name it. A
	// case that stops failing means the scan went blind to that part.
	for name, c := range map[string]struct {
		file, old, new, want string
	}{
		"sqlc URL unpinned": {"Makefile", "releases/download/$(SQLC_VERSION)", "releases/download/latest", "not pinned"},
		"sqlc digest unchecked": {"Makefile", `if [ "$$got" != "$(SQLC_SHA256)" ]; then`, `if true; then`,
			"is not written to a file whose sha256 is checked"},
		"sqlc download unverified": {"Makefile", `if command -v sha256sum >/dev/null 2>&1; then got=$$(sha256sum "$$tmp/sqlc.tar.gz"); else got=$$(shasum -a 256 "$$tmp/sqlc.tar.gz"); fi`, `got=$$(wc -c "$$tmp/sqlc.tar.gz")`,
			"is not written to a file whose sha256 is checked"},
		"sqlc mismatch warns and installs": {"Makefile", "pinned $(SQLC_SHA256)\" >&2; \\\n\t\texit 1; \\", "pinned $(SQLC_SHA256)\" >&2; \\\n\t\ttrue; \\",
			"is not written to a file whose sha256 is checked"},
		"sqlc built from source before its download": {"Makefile", "\t@tmp=$$(mktemp -d) ||", "\tgo install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)\n\t@tmp=$$(mktemp -d) ||",
			"builds github.com/sqlc-dev/sqlc from source"},
		"an unverified URL beside the verified sqlc download": {"Makefile", "\t@tmp=$$(mktemp -d) ||", "\tpython3 -c 'import urllib.request as u; u.urlretrieve(\"https://h/v1.0.0/x\", \"x\")'\n\t@tmp=$$(mktemp -d) ||",
			"https://h/v1.0.0/x but fetches it with no curl or wget"},
		"docker run in the script outside the markers": {"scripts/test-integration.sh", "# repocheck: docker-mode end\n\nif [ \"$IT_SERVICES\" = docker ]", "# repocheck: docker-mode end\n\ndocker run --rm hello-world\nif [ \"$IT_SERVICES\" = docker ]",
			"outside a marked docker-mode block"},
		"psql in the script": {"scripts/test-integration.sh", "# repocheck: docker-mode end\n\nif [ \"$IT_SERVICES\" = docker ]", "# repocheck: docker-mode end\n\npsql \"$TEST_DATABASE_URL\" -c 'select 1'\nif [ \"$IT_SERVICES\" = docker ]",
			"runs psql"},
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
