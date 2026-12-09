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
