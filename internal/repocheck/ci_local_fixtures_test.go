package repocheck

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// fixtureMakefile is the smallest Makefile the fixtures build on.
const fixtureMakefile = `
.PHONY: build lint test-integration-env
build:
	go build ./...
lint:
	golangci-lint run
`

const fixtureHeader = `jobs:
  ci:
    runs-on: ubuntu-latest
`

func fixtureFS(workflow, makefile string, extra map[string]string) fs.FS {
	m := fstest.MapFS{
		".github/workflows/ci.yml": {Data: []byte(workflow)},
		"Makefile":                 {Data: []byte(makefile)},
	}
	for name, body := range extra {
		m[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return m
}

// fixtureConfig is the real config with its allowlists (they are the policy)
// pointed at fixture files.
func fixtureConfig() config { return realConfig() }

func violationsContain(vs []string, want string) bool {
	for _, v := range vs {
		if strings.Contains(v, want) {
			return true
		}
	}
	return false
}

func wantViolation(t *testing.T, vs []string, want string) {
	t.Helper()
	if !violationsContain(vs, want) {
		t.Fatalf("want a violation containing %q, got %q", want, vs)
	}
}

func wantClean(t *testing.T, vs []string) {
	t.Helper()
	if len(vs) != 0 {
		t.Fatalf("want no violation, got %q", vs)
	}
}

func stepsViolations(t *testing.T, steps string) []string {
	t.Helper()
	j, err := parseWorkflow(fixtureHeader+"    steps:\n"+steps, "ci")
	if err != nil {
		t.Fatal(err)
	}
	_, vs := checkSteps(j, parseMakefile(fixtureMakefile), fixtureConfig())
	return vs
}

// Claim 4.1.
func TestCheckStepsRefusesAnythingButOneMakeTarget(t *testing.T) {
	wantClean(t, stepsViolations(t, `      - uses: actions/checkout@v4
      - run: make build
      - run: go test ./...
`))
	for _, tc := range []struct{ name, step, want string }{
		{"and", "      - run: make build && psql x\n", "shell syntax"},
		{"or", "      - run: make build || true\n", "shell syntax"},
		{"semicolon", "      - run: make build; make lint\n", "shell syntax"},
		{"pipe", "      - run: make build | tee out\n", "shell syntax"},
		{"redirect", "      - run: make build > out\n", "shell syntax"},
		{"command substitution", "      - run: make $(echo build)\n", "shell syntax"},
		{"backtick", "      - run: make `echo build`\n", "shell syntax"},
		{"double quote", "      - run: make \"build\"\n", "shell syntax"},
		{"single quote", "      - run: make 'build'\n", "shell syntax"},
		{"env prefix", "      - run: FOO=1 make build\n", "neither"},
		{"extra argument", "      - run: make build lint\n", "neither"},
		{"make variable", "      - run: make build X=1\n", "neither"},
		{"literal block", "      - run: |\n          make build\n", "multi-line"},
		{"folded block", "      - run: >\n          make build\n", "multi-line"},
		{"multi-line literal", "      - run: |\n          echo hi\n          make build\n", "multi-line"},
		{"missing target", "      - run: make nosuchtarget\n", `no target "nosuchtarget"`},
		{"inline shell", "      - run: gofmt -l .\n", "neither"},
		{"other go command", "      - run: go run ./cmd/app\n", "neither"},
		{"go test with flags", "      - run: go test -tags integration ./...\n", "neither"},
		{"empty run", "      - run:\n", "run is empty"},
		{"unknown step key", "      - run: make build\n        shell: bash\n", `key "shell"`},
		{"uses and run", "      - uses: actions/checkout@v4\n        run: make build\n", "exactly one"},
		{"neither uses nor run", "      - name: nothing\n", "exactly one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantViolation(t, stepsViolations(t, tc.step), tc.want)
		})
	}
}

func TestCheckStepsRefusesAnUnknownJobKey(t *testing.T) {
	for _, key := range []string{"container: node:20", "needs: other", "defaults:\n      run:\n        shell: bash", "name: CI"} {
		src := fixtureHeader + "    " + key + "\n    steps:\n      - run: make build\n"
		j, err := parseWorkflow(src, "ci")
		if err != nil {
			t.Fatal(err)
		}
		_, vs := checkSteps(j, parseMakefile(fixtureMakefile), fixtureConfig())
		wantViolation(t, vs, "which the guard does not know")
	}
}

func TestParseWorkflowRefusesWhatItCannotRead(t *testing.T) {
	for name, src := range map[string]string{
		"no jobs":          "name: x\n",
		"no ci job":        "jobs:\n  other:\n    steps:\n      - run: make build\n",
		"no steps":         fixtureHeader,
		"step not mapping": fixtureHeader + "    steps:\n      - make build\n",
		"duplicate key":    fixtureHeader + "    steps:\n      - run: make build\n        run: make lint\n",
		"tab indentation":  "jobs:\n\tci:\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseWorkflow(src, "ci"); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestParseWorkflowReadsTheRealShapes(t *testing.T) {
	src := `jobs:
  ci:
    runs-on: ubuntu-latest # c
    services:
      pg:
        image: postgres:17
        options: >-
          --health-cmd "x"
          --health-retries 5
      cache:
        image: valkey/valkey
    steps:
      - name: A
        uses: actions/checkout@v4
      - name: B
        run: make build
        env:
          K: v
`
	j, err := parseWorkflow(src, "ci")
	if err != nil {
		t.Fatal(err)
	}
	if len(j.steps) != 2 || j.steps[0].uses != "actions/checkout@v4" || j.steps[1].run != "make build" || j.steps[1].env["K"] != "v" {
		t.Fatalf("steps misread: %+v", j.steps)
	}
	if strings.Join(j.services, ",") != "pg,cache" {
		t.Fatalf("services misread: %v", j.services)
	}
}

func usesViolations(t *testing.T, steps string, cfg config) []string {
	t.Helper()
	j, err := parseWorkflow(fixtureHeader+"    steps:\n"+steps, "ci")
	if err != nil {
		t.Fatal(err)
	}
	return checkUses(j, parseMakefile(fixtureMakefile), cfg)
}

const allUsesSteps = `      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
      - uses: golangci/golangci-lint-action@v8
`

// Claim 4.4.
func TestCheckUsesIsAClosedAllowlist(t *testing.T) {
	wantClean(t, usesViolations(t, allUsesSteps, fixtureConfig()))

	wantViolation(t, usesViolations(t, allUsesSteps+"      - uses: docker/setup-buildx-action@v3\n", fixtureConfig()),
		"docker/setup-buildx-action@v3")
	// A look-alike owner or a path inside an allowed action is another action.
	wantViolation(t, usesViolations(t, allUsesSteps+"      - uses: evil/checkout@v4\n", fixtureConfig()), "evil/checkout@v4")
	wantViolation(t, usesViolations(t, allUsesSteps+"      - uses: ./.github/actions/x\n", fixtureConfig()), "./.github/actions/x")
}

func TestCheckUsesReportsAnUnusedAllowlistEntry(t *testing.T) {
	// No step uses setup-go or the lint action.
	vs := usesViolations(t, "      - uses: actions/checkout@v4\n", fixtureConfig())
	wantViolation(t, vs, `"actions/setup-go" is used by no step`)
	wantViolation(t, vs, `"golangci/golangci-lint-action" is used by no step`)
}

func TestCheckUsesNeedsTheLocalFormInTheMakefile(t *testing.T) {
	cfg := fixtureConfig()
	cfg.uses = map[string]useEntry{"actions/checkout": {local: "nosuchtarget"}}
	wantViolation(t, usesViolations(t, "      - uses: actions/checkout@v4\n", cfg), `no target "nosuchtarget"`)
}

func TestTheLintActionExclusionIsReasoned(t *testing.T) {
	e, ok := usesAllowlist["golangci/golangci-lint-action"]
	if !ok || e.local != "lint" || strings.TrimSpace(e.exclusion) == "" {
		t.Fatalf("golangci-lint-action must map to make lint with a written exclusion, got %+v", e)
	}
	for name, e := range usesAllowlist {
		if name != "golangci/golangci-lint-action" && e.local != "" {
			t.Errorf("%s: only the lint action has a local make form, got %q", name, e.local)
		}
	}
}

// toolFixture is a repo whose one CI step runs `make it`; recipe is the body of
// target it, and files are extra repository files.
func toolFixture(recipe string, files map[string]string) []string {
	wf := fixtureHeader + "    steps:\n      - run: make it\n"
	mk := ".PHONY: it\nit:\n\t" + recipe + "\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.dockerScripts = map[string]string{"scripts/it.sh": "scripts/provider.sh"}
	cfg.denyScripts = set("scripts/deny.sh")
	return checkRepo(fixtureFS(wf, mk, files), cfg)
}

const (
	itBegin = "# repocheck: docker-mode begin\n"
	itEnd   = "# repocheck: docker-mode end\n"
)

// Claim 4.2.
func TestScanToolsRefusesPsqlAndDockerOutsideMarkedBlocks(t *testing.T) {
	provider := map[string]string{"scripts/provider.sh": "start_local() { :; }\n"}
	with := func(script string) map[string]string {
		m := map[string]string{"scripts/it.sh": script, "scripts/provider.sh": provider["scripts/provider.sh"]}
		return m
	}
	for _, tc := range []struct {
		name, recipe string
		files        map[string]string
		want         string // "" = clean
	}{
		{"clean script", "./scripts/it.sh", with("source scripts/provider.sh\ngo test ./...\n"), ""},
		{"psql in a recipe", "psql -c x", nil, "runs psql"},
		{"psql after env prefix", "PGPASSWORD=x psql -c x", nil, "runs psql"},
		{"psql in a subshell", "echo $$(psql -c x)", nil, "runs psql"},
		{"docker in a recipe", "docker run x", nil, "runs docker"},
		{"docker behind a path", "/usr/bin/docker ps", nil, "runs docker"},
		{"docker behind sudo", "sudo docker ps", nil, "runs docker"},
		{"command -v docker", "command -v docker", nil, "runs docker"},
		{"pg_isready in a recipe", "pg_isready -h x", nil, "runs pg_isready"},
		{"psql in a script", "./scripts/it.sh", with("source scripts/provider.sh\npsql -c x\n"), "scripts/it.sh:2 runs psql"},
		{"docker in a script outside blocks", "./scripts/it.sh", with("source scripts/provider.sh\ndocker info\n"), "scripts/it.sh:2 runs docker outside a marked docker-mode block"},
		{"docker via run_bounded", "./scripts/it.sh", with("source scripts/provider.sh\nrun_bounded 15 x docker info\n"), "runs docker"},
		{"docker in a subshell assignment", "./scripts/it.sh", with("source scripts/provider.sh\nout=\"$(docker ps)\"\n"), "runs docker"},
		{"docker in a script no marker allows", "./scripts/other.sh", map[string]string{"scripts/other.sh": "docker ps\n"}, "scripts/other.sh:1 runs docker"},
		{"docker inside a block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + "docker info\n" + itEnd), ""},
		{"psql inside a block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + "psql -c x\n" + itEnd), "runs psql anywhere"},
		{"pg_isready inside a block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + "pg_isready\n" + itEnd), "runs pg_isready anywhere"},
		{"docker after a block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + itEnd + "docker info\n"), "runs docker outside"},
		{"docker before a block", "./scripts/it.sh", with("source scripts/provider.sh\ndocker info\n" + itBegin + itEnd), "runs docker outside"},
		{"unclosed block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + "docker info\n"), "never closed"},
		{"end with no begin", "./scripts/it.sh", with("source scripts/provider.sh\n" + itEnd), "end with no begin"},
		{"nested block", "./scripts/it.sh", with("source scripts/provider.sh\n" + itBegin + itBegin + itEnd + itEnd), "nested"},
		{"misspelled marker", "./scripts/it.sh", with("source scripts/provider.sh\n# repocheck: docker-mode start\ndocker info\n"), "is not a docker-mode marker"},
		{"markers in an unlisted script", "./scripts/other.sh", map[string]string{"scripts/other.sh": itBegin + "docker ps\n" + itEnd}, "not in the table"},
		{"provider missing on disk", "./scripts/it.sh", map[string]string{"scripts/it.sh": itBegin + itEnd}, "provider scripts/provider.sh does not exist"},
		{"provider not reached", "./scripts/it.sh", map[string]string{"scripts/it.sh": "echo hi\n" + itBegin + itEnd, "scripts/provider.sh": "x\n"}, "is not reached from it"},
		{"script reached through a script", "./scripts/it.sh", map[string]string{"scripts/it.sh": "source scripts/provider.sh\n./scripts/inner.sh\n", "scripts/provider.sh": "x\n", "scripts/inner.sh": "psql -c x\n"}, "scripts/inner.sh:1 runs psql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := toolFixture(tc.recipe, tc.files)
			if tc.want == "" {
				wantClean(t, vs)
				return
			}
			wantViolation(t, vs, tc.want)
		})
	}
}

// Words that merely mention a tool are not uses of it.
func TestScanToolsIgnoresMentionsThatAreNotUses(t *testing.T) {
	script := "source scripts/provider.sh\n" +
		"# docker and psql are named here only in a comment\n" +
		"echo \"needs docker or psql\" >&2\n" +
		"if [ \"$IT_SERVICES\" = docker ]; then :; fi\n" +
		"case \"$IT_SERVICES\" in\n  docker | local) ;;\nesac\n" +
		"start_docker_services() { :; }\n" +
		"start_docker_services\n"
	wantClean(t, toolFixture("./scripts/it.sh", map[string]string{"scripts/it.sh": script, "scripts/provider.sh": "x\n"}))
}

func TestScanToolsSkipsOnlyTheDenyScript(t *testing.T) {
	files := map[string]string{"scripts/deny.sh": "docker psql\n", "scripts/other.sh": "psql\n"}
	wantClean(t, toolFixture("./scripts/deny.sh", files))
	wantViolation(t, toolFixture("./scripts/other.sh", files), "runs psql")
}

func TestClosureFollowsPrerequisitesAndMakeCalls(t *testing.T) {
	mk := parseMakefile(".PHONY: a b c d\na: b\n\t@$(MAKE) --no-print-directory c\nb:\n\t./scripts/b.sh\nc:\n\tmake d\nd:\n\t@:\ne:\n\t./scripts/e.sh\n")
	fsys := fixtureFS("", "", map[string]string{"scripts/b.sh": "source ./lib.sh\n", "scripts/lib.sh": "x\n", "scripts/e.sh": "x\n"})
	r := closure(fsys, mk, []string{"a"})
	if got := strings.Join(r.targets, ","); got != "a,b,c,d" {
		t.Fatalf("targets = %s", got)
	}
	if got := strings.Join(r.scriptPaths(), ","); got != "scripts/b.sh,scripts/lib.sh" {
		t.Fatalf("scripts = %s", got)
	}
}

// serviceFixture is a job with the given services and one integration step.
func serviceFixture(services, env string, files map[string]string, mutate func(*config)) []string {
	wf := fixtureHeader + services + "    steps:\n      - run: make it\n" + env
	mk := ".PHONY: it\nit:\n\t./scripts/it.sh\n"
	m := map[string]string{"scripts/it.sh": "source scripts/provider.sh\n", "scripts/provider.sh": "x\n"}
	for k, v := range files {
		m[k] = v
	}
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.dockerScripts = map[string]string{}
	cfg.providers = map[string]provider{
		"db":    {script: "scripts/provider.sh", vars: []string{"DB_URL"}},
		"cache": {script: "scripts/provider.sh", vars: []string{"CACHE_ADDR"}},
	}
	cfg.integrationScript = "scripts/it.sh"
	if mutate != nil {
		mutate(&cfg)
	}
	return checkRepo(fixtureFS(wf, mk, m), cfg)
}

const (
	svcBoth = "    services:\n      db:\n        image: x\n      cache:\n        image: y\n"
	envBoth = "        env:\n          DB_URL: a\n          CACHE_ADDR: b\n"
)

// Claim 4.5.
func TestCheckServicesNeedsAProviderAndItsVariables(t *testing.T) {
	wantClean(t, serviceFixture(svcBoth, envBoth, nil, nil))

	wantViolation(t, serviceFixture(svcBoth+"      mail:\n        image: z\n", envBoth, nil, nil),
		`service "mail" has no declared no-Docker provider`)
	wantViolation(t, serviceFixture(svcBoth, "        env:\n          DB_URL: a\n", nil, nil), "does not set CACHE_ADDR")
	wantViolation(t, serviceFixture(svcBoth, "        env:\n          CACHE_ADDR: b\n", nil, nil), "does not set DB_URL")
	wantViolation(t, serviceFixture(svcBoth, "", nil, nil), "does not set DB_URL")
	wantViolation(t, serviceFixture(svcBoth, "        env:\n          DB_URL:\n          CACHE_ADDR: b\n", nil, nil), "does not set DB_URL")
	wantViolation(t, serviceFixture(svcBoth, envBoth, nil, func(c *config) {
		c.providers["db"] = provider{script: "scripts/missing.sh", vars: []string{"DB_URL"}}
	}), "provider script scripts/missing.sh does not exist")
}

func TestCheckServicesFindsTheIntegrationStepByItsClosure(t *testing.T) {
	// No step reaches the integration script.
	wantViolation(t, serviceFixture(svcBoth, envBoth, nil, func(c *config) { c.integrationScript = "scripts/provider.sh.nothere" }),
		"found 0")
	// Two steps reach it.
	wf := fixtureHeader + svcBoth + "    steps:\n      - run: make it\n" + envBoth + "      - run: make it2\n" + envBoth
	mk := ".PHONY: it it2\nit:\n\t./scripts/it.sh\nit2:\n\t./scripts/it.sh\n"
	cfg := fixtureConfig()
	cfg.uses, cfg.dockerScripts = nil, map[string]string{}
	cfg.providers = map[string]provider{"db": {script: "scripts/p.sh"}, "cache": {script: "scripts/p.sh"}}
	cfg.integrationScript = "scripts/it.sh"
	vs := checkRepo(fixtureFS(wf, mk, map[string]string{"scripts/it.sh": "x\n", "scripts/p.sh": "x\n"}), cfg)
	wantViolation(t, vs, "found 2")
	// A job with no services asks nothing of any step.
	wantClean(t, serviceFixture("", "", nil, nil))
}

// fetchFixture runs the guard over a repo whose one CI step is `make it`, with
// the given Makefile text (after the .PHONY line) and script files.
func fetchFixture(makefileBody string, files map[string]string) []string {
	wf := fixtureHeader + "    steps:\n      - run: make it\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.dockerScripts = map[string]string{}
	return checkRepo(fixtureFS(wf, ".PHONY: it\n"+makefileBody, files), cfg)
}

// Claim 4.3: a pinned, checksummed download is the one shape that passes.
func TestScanFetchAcceptsAPinnedVerifiedDownload(t *testing.T) {
	for name, mk := range map[string]string{
		"make recipe":            "V := v1.2.3\nit:\n\tcurl -fsSL -o \"$$tmp/x.tgz\" https://h/x/$(V)/x.tgz && got=$$(sha256sum \"$$tmp/x.tgz\") && if [ \"$${got%% *}\" != abc ]; then exit 1; fi\n",
		"sha256sum -c":           "V := 1.2.3\nit:\n\tcurl -fsSL -o x.tgz https://h/$(V)/x.tgz\n\techo \"abc  x.tgz\" | sha256sum -c -\n",
		"suffix subst":           "V := v1.2.3\nU = https://h/$(V)/x_$(V:v%=%).tgz\nit:\n\tcurl -fsSLo x.tgz $(U)\n\techo \"abc  x.tgz\" | sha256sum -c -\n",
		"go install":             "V := v1.2.3\nit:\n\tgo install example.com/m/cmd/t@$(V)\n",
		"go install literal":     "it:\n\tgo install example.com/m/cmd/t@v0.9.0\n",
		"plain recipe, no fetch": "it:\n\tgo build ./...\n",
	} {
		t.Run(name, func(t *testing.T) { wantClean(t, fetchFixture(mk, nil)) })
	}
	script := "V=1.2.3\nURL=https://h/$V/x.tgz\ncurl -fsSL --output \"$tmp\" \"$URL\"\nhave=$(sha256sum \"$tmp\")\nif [ \"$have\" != \"$want\" ]; then exit 1; fi\n"
	wantClean(t, fetchFixture("it:\n\t./scripts/it.sh\n", map[string]string{"scripts/it.sh": script}))
	for name, script := range map[string]string{
		"equal or exit":             "curl -fsSL -o \"$f\" https://h/v1.2.3/x\nhave=$(sha256sum \"$f\")\n[ \"$have\" = \"$want\" ] || { echo bad >&2; exit 1; }\n",
		"else branch exits":         "curl -fsSL -o \"$f\" https://h/v1.2.3/x\nhave=$(sha256sum \"$f\")\nif [ \"$have\" = \"$want\" ]; then echo ok; else echo bad >&2; exit 2; fi\n",
		"sha256sum -c under set -e": "set -euo pipefail\ncurl -fsSL -o x https://h/v1.2.3/x\necho \"abc  x\" | sha256sum -c -\n",
		"two URLs, each verified":   "A=https://h/v1.2.3/a\nB=https://h/v4.5.6/b\nget() {\n  curl -fsSL -o \"$2\" \"$1\"\n  have=$(sha256sum \"$2\")\n  [ \"$have\" = \"$3\" ] || return 4\n}\nget \"$A\" a abc\nget \"$B\" b def\necho \"fetched $A\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			wantClean(t, fetchFixture("it:\n\t./scripts/it.sh\n", map[string]string{"scripts/it.sh": script}))
		})
	}
}

// Claim 4.3, enforcement: a digest counts only when its mismatch stops the
// unit. Each case hashes the downloaded file and compares something, but goes
// on to use the file when the digest differs.
func TestScanFetchRefusesADigestThatDoesNotStopTheUnit(t *testing.T) {
	for _, tc := range []struct{ name, mk string }{
		{"mismatch warns and extracts", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && got=$$(sha256sum x) && if [ \"$$got\" != abc ]; then echo mismatch >&2; fi; tar -xzf x\n"},
		{"mismatch exits 0", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && got=$$(sha256sum x) && if [ \"$$got\" != abc ]; then exit 0; fi\n"},
		{"bare hash, then an unrelated comparison", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && sha256sum x && [ \"$$a\" != b ] && exit 1\n"},
		{"match branch exits", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && got=$$(sha256sum x) && if [ \"$$got\" = abc ]; then exit 1; fi\n"},
		{"equal and exit", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && got=$$(sha256sum x) && [ \"$$got\" = abc ] && exit 1\n"},
		{"sha256sum -c whose failure is ignored", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz\n\techo \"abc  x\" | sha256sum -c - || true\n"},
		{"sha256sum -c inside an if", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz\n\tif echo \"abc  x\" | sha256sum -c -; then echo ok; fi\n"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantViolation(t, fetchFixture(tc.mk, nil), "sha256 is checked") })
	}
	// A script that does not stop on a failing line goes on past sha256sum -c.
	vs := fetchFixture("it:\n\t./scripts/it.sh\n", map[string]string{"scripts/it.sh": "curl -fsSL -o x https://h/v1.2.3/x\necho \"abc  x\" | sha256sum -c -\ntar -xzf x\n"})
	wantViolation(t, vs, "sha256 is checked")
}

// Claim 4.3, association: every URL needs a verified download of its own; a
// verified curl elsewhere in the unit does not vouch for it.
func TestScanFetchRefusesAURLNoVerifiedDownloadFetches(t *testing.T) {
	verified := "curl -fsSL -o \"$f\" https://h/v1.2.3/x\nhave=$(sha256sum \"$f\")\nif [ \"$have\" != \"$want\" ]; then exit 1; fi\n"
	for _, tc := range []struct{ name, extra string }{
		{"python one-liner beside a verified curl", "python3 -c 'import urllib.request as u; u.urlretrieve(\"https://h/v2.0.0/y\", \"y\")'\n"},
		{"variable given to another tool", "Y=https://h/v2.0.0/y\npython3 fetch.py \"$Y\"\n"},
		{"unverified curl in a function", "get() {\n  curl -fsSL -o \"$2\" \"$1\"\n}\nget https://h/v2.0.0/y y\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := fetchFixture("it:\n\t./scripts/it.sh\n", map[string]string{"scripts/it.sh": verified + tc.extra})
			wantViolation(t, vs, "https://h/v2.0.0/y but fetches it with no curl or wget")
		})
	}
	mk := "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && got=$$(sha256sum x) && if [ \"$$got\" != abc ]; then exit 1; fi\n\tpython3 -c 'u.urlretrieve(\"https://h/v2.0.0/y\", \"y\")'\n"
	wantViolation(t, fetchFixture(mk, nil), "https://h/v2.0.0/y but fetches it with no curl or wget")
}

// Claim 4.3, source builds: sqlc is never built from source, pinned or not:
// linking it fails under the runner's file-size limit.
func TestScanFetchRefusesBuildingSqlcFromSource(t *testing.T) {
	for name, mk := range map[string]string{
		"go install pinned":  "it:\n\tgo install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1\n",
		"go install via var": "V := v1.31.1\nit:\n\tgo install github.com/sqlc-dev/sqlc/cmd/sqlc@$(V)\n",
		"go run pinned":      "it:\n\tgo run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate\n",
		"go build":           "it:\n\tgo build -o bin/sqlc github.com/sqlc-dev/sqlc/cmd/sqlc\n",
		"go get":             "it:\n\tgo get github.com/sqlc-dev/sqlc@v1.31.1\n",
	} {
		t.Run(name, func(t *testing.T) {
			wantViolation(t, fetchFixture(mk, nil), "builds github.com/sqlc-dev/sqlc from source")
		})
	}
	// A module that only shares the prefix is not sqlc.
	wantClean(t, fetchFixture("it:\n\tgo install github.com/sqlc-dev/sqlc-gen-x/cmd/x@v1.0.0\n", nil))
}

func TestScanFetchRefusesEveryUnpinnedOrUnverifiedShape(t *testing.T) {
	for _, tc := range []struct{ name, mk, want string }{
		{"curl latest", "it:\n\tcurl -o x https://h/releases/latest/x && sha256sum x && [ a != b ]\n", "not pinned"},
		{"curl no version", "it:\n\tcurl -o x https://h/x.tgz && sha256sum x && [ a != b ]\n", "not pinned"},
		{"curl no checksum", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz\n", "sha256 is checked"},
		{"wget no checksum", "it:\n\twget -O x https://h/v1.2.3/x.tgz\n", "sha256 is checked"},
		{"curl piped to sh next to an unrelated sha256sum", "it:\n\tsha256sum other.txt && [ a != b ]; curl -fsSL https://h/v1.2.3/i.sh | sh\n", "sha256 is checked"},
		{"sha256sum of another file", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && sha256sum y && [ a != b ]\n", "sha256 is checked"},
		{"digest computed, never compared", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && sha256sum x\n", "sha256 is checked"},
		{"digest of a file not downloaded", "it:\n\tcurl -o x https://h/v1.2.3/x.tgz && echo \"abc  y\" | sha256sum -c -\n", "sha256 is checked"},
		{"url in a python one-liner", "it:\n\tpython3 -c 'import urllib.request as u; u.urlretrieve(\"https://h/v1.2.3/x\", \"x\")'\n", "no curl or wget"},
		{"url in a python one-liner, latest", "it:\n\tpython3 -c 'u.urlretrieve(\"https://h/latest/x\", \"x\")'\n", "not pinned"},
		{"go run latest", "it:\n\tgo run example.com/m/cmd/t@latest\n", "not pinned"},
		{"go install latest", "it:\n\tgo install example.com/m/cmd/t@latest\n", "not pinned"},
		{"go get no digit", "it:\n\tgo get example.com/m@master\n", "not pinned"},
		{"go install var latest", "V := latest\nit:\n\tgo install example.com/m/cmd/t@$(V)\n", "not pinned"},
		{"go install var unresolved", "it:\n\tgo install example.com/m/cmd/t@$(NOWHERE)\n", "not pinned"},
		{"go install shell version", "V := $(shell git describe)\nit:\n\tgo install example.com/m/cmd/t@$(V)\n", "not pinned"},
		{"url var unresolved", "it:\n\tcurl -fsSL -o x $(NOWHERE)/x.tgz && sha256sum x && [ a != b ]\n", "resolves nowhere"},
		{"url var latest", "V := latest\nit:\n\tcurl -fsSL -o x https://h/$(V)/x.tgz && sha256sum x && [ a != b ]\n", "not pinned"},
		{"apt", "it:\n\tapt install -y postgresql\n", "package manager apt"},
		{"apt-get", "it:\n\tsudo apt-get install -y postgresql\n", "package manager apt-get"},
		{"pip", "it:\n\tpip install requests\n", "package manager pip"},
		{"npm", "it:\n\tnpm install -g x\n", "package manager npm"},
		{"brew", "it:\n\tbrew install postgresql\n", "package manager brew"},
		{"brew in a subshell", "it:\n\techo $$(brew --prefix)\n", "package manager brew"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantViolation(t, fetchFixture(tc.mk, nil), tc.want) })
	}
	for _, tc := range []struct{ name, script, want string }{
		{"script curl latest", "curl -fsSL -o \"$f\" https://h/latest/x\nsha256sum \"$f\"\n[ \"$a\" != \"$b\" ]\n", "not pinned"},
		{"script curl no checksum", "curl -fsSL -o \"$f\" https://h/v1.2.3/x\n", "sha256 is checked"},
		{"script curl | sh next to an unrelated checksum", "sha256sum \"$f\"\n[ \"$a\" != \"$b\" ]\ncurl -fsSL https://h/v1.2.3/i.sh | sh\n", "sha256 is checked"},
		{"script var latest", "V=latest\ncurl -fsSL -o \"$f\" \"https://h/$V/x\"\nsha256sum \"$f\"\n[ \"$a\" != \"$b\" ]\n", "not pinned"},
		{"script go run latest", "go run example.com/m@latest\n", "not pinned"},
		{"script apt", "apt-get install -y x\n", "package manager apt-get"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := fetchFixture("it:\n\t./scripts/it.sh\n", map[string]string{"scripts/it.sh": tc.script})
			wantViolation(t, vs, tc.want)
		})
	}
}

// A fetch through a tool with no URL, no go module and no listed package
// manager is outside the claim.
func TestScanFetchLeavesOtherToolsAlone(t *testing.T) {
	wantClean(t, fetchFixture("it:\n\tgit clone repo\n\tgo build ./...\n", nil))
}
