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
	_, vs := checkSteps(j, fixtureConfig())
	return vs
}

// Claim 4.1.
func TestCheckStepsRefusesAnythingButOneMakeTarget(t *testing.T) {
	wantClean(t, stepsViolations(t, `      - uses: actions/checkout@v4
      - run: make build
      - run: make build lint
      - run: make 2fa v1.2_x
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
		{"make variable", "      - run: make build X=1\n", `"X=1" is not a plain make target`},
		{"make variable first", "      - run: make X=1 build\n", `"X=1" is not a plain make target`},
		{"make -i", "      - run: make -i build\n", `"-i" is not a plain make target`},
		{"make -f", "      - run: make -f other.mk build\n", `"-f" is not a plain make target`},
		{"make -j", "      - run: make -j4 build\n", `"-j4" is not a plain make target`},
		{"make --", "      - run: make -- build\n", `"--" is not a plain make target`},
		{"bare make", "      - run: make\n", "neither"},
		{"literal block", "      - run: |\n          make build\n", "multi-line"},
		{"folded block", "      - run: >\n          make build\n", "multi-line"},
		{"multi-line literal", "      - run: |\n          echo hi\n          make build\n", "multi-line"},
		{"inline shell", "      - run: gofmt -l .\n", "neither"},
		{"other go command", "      - run: go run ./cmd/app\n", "neither"},
		{"go test with flags", "      - run: go test -tags integration ./...\n", "neither"},
		{"empty run", "      - run:\n", "run is empty"},
		{"quoted empty run", "      - run: \"\"\n", "run is empty"},
		{"null run", "      - run: ~\n", "run is empty"},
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
		_, vs := checkSteps(j, fixtureConfig())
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
	return checkUses(fixtureFS("", fixtureMakefile, nil), j, cfg)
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
	wantViolation(t, usesViolations(t, "      - uses: actions/checkout@v4\n", cfg), "`make nosuchtarget`, which Make cannot resolve")
}

// Claim 4.4: a uses key that is present with an empty or null value fails;
// it never skips the allowlist.
func TestCheckUsesRefusesAnEmptyOrNullAction(t *testing.T) {
	for name, value := range map[string]string{
		"double quoted": ` ""`,
		"single quoted": ` ''`,
		"tilde":         ` ~`,
		"null":          ` null`,
		"bare":          ``,
	} {
		t.Run(name, func(t *testing.T) {
			vs := usesViolations(t, allUsesSteps+"      - uses:"+value+"\n", fixtureConfig())
			wantViolation(t, vs, "step 4 () has a uses key with an empty or null value")
		})
	}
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

// fixtureRepo is a repo whose one CI step runs `make <goal>`, with the given
// Makefile and extra files, checked by the whole guard.
func fixtureRepo(goal, makefile string, files map[string]string) []string {
	wf := fixtureHeader + "    steps:\n      - run: make " + goal + "\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	return checkRepo(fixtureFS(wf, makefile, files), cfg)
}

// Claim 4.1: a target Make cannot resolve fails through Make's own error.
func TestDryRunRefusesWhatMakeCannotResolve(t *testing.T) {
	wantViolation(t, fixtureRepo("nosuchtarget", fixtureMakefile, nil), "No rule to make target 'nosuchtarget'")
	wantViolation(t, fixtureRepo("build", "build:\n\t$(error broken)\n", nil), "broken")
	// A $(shell ...) the sandbox cannot run writes to stderr, so it fails
	// loudly rather than hiding what it would print.
	wantViolation(t, fixtureRepo("it", "X := $(shell curl -s https://example.com)\nit:\n\techo $(X)\n", nil), "wrote to stderr")
	// An include is refused by the include rule even when Make can resolve
	// it (the copy holds other.mk); a missing one is also Make's error.
	vs := fixtureRepo("it", "include other.mk\nit:\n\t@:\n", map[string]string{"other.mk": "x:\n\tpsql\n"})
	wantViolation(t, vs, `the only include allowed is "-include .env"`)
	wantViolation(t, fixtureRepo("it", "include missing.mk\nit:\n\t@:\n", nil), "dry-run")
	wantClean(t, fixtureRepo("build lint", fixtureMakefile, nil))
}

// Claim 4.2: what a CI target reaches is what Make prints for it.
func TestDryRunTextIsWhatIsScanned(t *testing.T) {
	for _, tc := range []struct{ name, goal, mk, want string }{
		{"inline recipe", "it", "it: ; psql x\n", "runs psql"},
		{"prerequisite through :=", "t", "DEPS := a\nt: $(DEPS)\n\t@:\na:\n\tpsql -c x\n", "runs psql"},
		{"prerequisite through =", "t", "DEPS = a\nt: $(DEPS)\n\t@:\na:\n\tpsql -c x\n", "runs psql"},
		{"snapshot of :=", "t", "V := psql\nW := $(V)\nV := echo\nt:\n\t$(W) -c x\n", "runs psql"},
		{"docker in a recipe", "it", "it:\n\tdocker run x\n", "runs docker"},
		{"$(MAKE) recursion is followed", "t", "t:\n\t$(MAKE) hidden\nhidden:\n\tpsql -c x\n", "runs psql"},
		{"bare make recursion", "t", "t:\n\tmake hidden\nhidden:\n\tpsql -c x\n", "runs a bare `make`"},
		{"bare make after &&", "t", "t:\n\ttrue && make hidden\nhidden:\n\t@:\n", "runs a bare `make`"},
		{"pg_isready in a recipe", "it", "it:\n\tpg_isready -h x\n", "runs pg_isready"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantViolation(t, fixtureRepo(tc.goal, tc.mk, nil), tc.want) })
	}
	// A hint naming make in an echo is text, not recursion.
	wantClean(t, fixtureRepo("it", "it:\n\t@echo \"run 'make sqlc-install'\" >&2\n", nil))
}

// Claim 4.2: Make is dry-run in CI's context, so a recipe chosen by a
// checked-in file, by a step's declared env, by CI's own variables or by a
// file an earlier step creates is the one scanned; what the guard cannot
// reproduce fails closed.
func TestDryRunKeepsCIsMakeContext(t *testing.T) {
	envRepo := func(env, mk string, files map[string]string) []string {
		wf := fixtureHeader + "    steps:\n      - run: make it\n" + env
		cfg := fixtureConfig()
		cfg.uses = nil
		return checkRepo(fixtureFS(wf, mk, files), cfg)
	}
	for _, tc := range []struct {
		name, env, mk string
		files         map[string]string
		want          string
	}{
		{"a checked-in file read by $(file)", "", "TOOL := $(file <ci/tool)\nit:\n\t$(TOOL) -c x\n",
			map[string]string{"ci/tool": "psql"}, "runs psql (psql -c x)"},
		{"a checked-in file's presence", "", "ifeq ($(wildcard ci/use-docker),ci/use-docker)\nRUN := docker run x\nelse\nRUN := true\nendif\nit:\n\t$(RUN)\n",
			map[string]string{"ci/use-docker": ""}, "runs docker"},
		{"a declared step variable", "        env:\n          DB_CLIENT: psql\n", "it:\n\t$(DB_CLIENT) -c x\n",
			nil, "runs psql (psql -c x)"},
		{"a step variable in a conditional", "        env:\n          MODE: ci\n", "ifeq ($(MODE),ci)\nRUN := docker run x\nelse\nRUN := true\nendif\nit:\n\t$(RUN)\n",
			nil, "runs docker"},
		{"CI=true on GitHub's runner", "", "ifeq ($(CI),true)\nRUN := psql -c x\nelse\nRUN := true\nendif\nit:\n\t$(RUN)\n",
			nil, "runs psql"},
		{"a file an earlier step installs", "", "TOOL = $(if $(wildcard .local/bin/tool),psql,true)\nit:\n\t$(TOOL) -c x\n",
			nil, "runs psql"},
		// CI's real state: the tool installed, an optional marker absent.
		// Neither the clean tree nor the all-present one selects psql.
		{"an installed tool with an optional marker absent", "", "TOOL = $(if $(wildcard .local/bin/tool),$(if $(wildcard .local/marker),true,psql),true)\nit:\n\t$(TOOL) -c x\n",
			nil, "runs psql"},
		{"a marker present with the tool absent", "", "TOOL = $(if $(wildcard .local/bin/tool),true,$(if $(wildcard ci/marker),docker run x,true))\nit:\n\t$(TOOL)\n",
			nil, "runs docker"},
		{"more wildcard paths than the bound", "", "X := $(wildcard a b c d e f g)\nit:\n\t@:\n", nil, "presence combination of at most 6"},
		{"ifdef", "", "ifdef FOO\nX := a\nendif\nit:\n\t@:\n", nil, `"ifdef FOO" depends on whether CI's runner defines a variable`},
		{"ifndef", "", "ifndef FOO\nX := a\nendif\nit:\n\t@:\n", nil, `"ifndef FOO" depends on whether`},
		{"$(origin)", "", "X := $(origin FOO)\nit:\n\t@:\n", nil, "uses $(origin...), whose answer"},
		{"an undefined variable", "", "it:\n\t$(DB_CLIENT) -c x\n", nil, "undefined variable 'DB_CLIENT'"},
		{"a step env setting PATH", "        env:\n          PATH: /opt/bin\n", "it:\n\t@:\n", nil, "the step's env sets PATH"},
		{"a wildcard outside the checkout", "", "X := $(wildcard /opt/tool)\nit:\n\t@:\n", nil, "looks outside the checkout"},
		{"a wildcard pattern matching nothing", "", "X := $(wildcard bin/*)\nit:\n\t@:\n", nil, "matches no tracked file"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantViolation(t, envRepo(tc.env, tc.mk, tc.files), tc.want) })
	}
	// The same Makefiles with the selecting input absent stay clean.
	wantClean(t, envRepo("", "TOOL := $(file <ci/tool)\nit:\n\t$(TOOL) -c x\n", map[string]string{"ci/tool": "true"}))
	wantClean(t, envRepo("        env:\n          DB_CLIENT: \"true\"\n", "it:\n\t$(DB_CLIENT) -c x\n", nil))
	wantClean(t, envRepo("", "TOOL = $(if $(wildcard .local/bin/tool),.local/bin/tool,true)\nit:\n\t$(TOOL) -c x\n", nil))
	// Six absent paths, every combination of them clean, is within the bound;
	// a path under another present path is enumerated as that directory.
	wantClean(t, envRepo("", "X := $(wildcard a b c d e/f e)\nit:\n\t@:\n", nil))
}

// Claim 4.2: the Makefile's includes are a closed set.
func TestCheckIncludesAllowsOnlyTheEnvFile(t *testing.T) {
	for _, line := range []string{"-include ci.mk", "include other.mk", "sinclude x.mk", "-include .env ci.mk", "$(eval include x)", "X := $(eval y)",
		// Continued directives are read as Make joins them.
		"-include \\\n  ci.mk", "-include .env \\\n  ci.mk", "X := \\\n  $(eval y)", "ifdef \\\n  FOO\nendif"} {
		t.Run(line, func(t *testing.T) {
			src := "a := 1\n" + line + "\nb:\n\t@:\n"
			if vs := append(checkIncludes(src), checkMakeInputs(src)...); len(vs) == 0 {
				t.Fatalf("%q: want a violation", line)
			}
		})
	}
	wantViolation(t, checkIncludes("a := 1\n-include \\\n  ci.mk\n"), `Makefile:2 "-include ci.mk"`)
	wantViolation(t, checkMakeInputs("ifndef \\\n  FOO\nendif\n"), "Makefile:1 ")
	wantClean(t, checkIncludes("a := 1\n-include .env\nexport\nb:\n\t@echo include x\n"))
	wantViolation(t, fixtureRepo("build", "-include ci.mk\n"+fixtureMakefile, nil), `"-include ci.mk"`)
}

const (
	itBegin = "# repocheck: docker-mode begin\n"
	itEnd   = "# repocheck: docker-mode end\n"
)

// scriptsRepo runs the guard over a repo with a clean Makefile and the given
// scripts: every *.sh in the tree is scanned, named by a recipe or not.
func scriptsRepo(files map[string]string) []string {
	return fixtureRepo("build", fixtureMakefile, files)
}

// Claim 4.2: psql never, docker only inside marked blocks, in any *.sh.
func TestScanToolsRefusesPsqlAndDockerOutsideMarkedBlocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string // "" = clean
	}{
		{"clean script", map[string]string{"scripts/it.sh": "go test ./...\n"}, ""},
		{"psql in a script", map[string]string{"scripts/it.sh": "x=1\npsql -c x\n"}, "scripts/it.sh:2 runs psql"},
		{"psql after env prefix", map[string]string{"scripts/it.sh": "PGPASSWORD=x psql -c x\n"}, "runs psql"},
		{"psql in a subshell", map[string]string{"scripts/it.sh": "echo $(psql -c x)\n"}, "runs psql"},
		{"docker behind a path", map[string]string{"scripts/it.sh": "/usr/bin/docker ps\n"}, "runs docker"},
		{"docker behind sudo", map[string]string{"scripts/it.sh": "sudo docker ps\n"}, "runs docker"},
		{"command -v docker", map[string]string{"scripts/it.sh": "command -v docker\n"}, "runs docker"},
		{"docker outside blocks", map[string]string{"scripts/it.sh": "x=1\ndocker info\n"}, "scripts/it.sh:2 runs docker outside a marked docker-mode block"},
		{"docker via run_bounded", map[string]string{"scripts/it.sh": "run_bounded 15 x docker info\n"}, "runs docker"},
		{"docker in a subshell assignment", map[string]string{"scripts/it.sh": "out=\"$(docker ps)\"\n"}, "runs docker"},
		{"docker inside a block", map[string]string{"scripts/it.sh": itBegin + "docker info\n" + itEnd}, ""},
		{"docker exec pg_isready inside a block", map[string]string{"scripts/it.sh": itBegin + "run_bounded 5 probe docker exec c pg_isready -h x\n" + itEnd}, ""},
		{"docker exec psql inside a block", map[string]string{"scripts/it.sh": itBegin + "docker exec -i c psql -c x\n" + itEnd}, "runs psql"},
		{"psql inside a block", map[string]string{"scripts/it.sh": itBegin + "psql -c x\n" + itEnd}, "runs psql (never allowed"},
		{"host pg_isready inside a block", map[string]string{"scripts/it.sh": itBegin + "pg_isready\n" + itEnd}, "runs pg_isready (never allowed"},
		{"docker after a block", map[string]string{"scripts/it.sh": itBegin + itEnd + "docker info\n"}, "runs docker outside"},
		{"docker before a block", map[string]string{"scripts/it.sh": "docker info\n" + itBegin + itEnd}, "runs docker outside"},
		{"unclosed block", map[string]string{"scripts/it.sh": itBegin + "docker info\n"}, "never closed"},
		{"end with no begin", map[string]string{"scripts/it.sh": itEnd}, "end with no begin"},
		{"nested block", map[string]string{"scripts/it.sh": itBegin + itBegin + itEnd + itEnd}, "nested"},
		{"misspelled marker", map[string]string{"scripts/it.sh": "# repocheck: docker-mode start\ndocker info\n"}, "is not a docker-mode marker"},
		{"bare make in a script", map[string]string{"scripts/it.sh": "if true; then make hidden; fi\n"}, "scripts/it.sh:1 runs a bare `make`"},
		{"make hint in a script", map[string]string{"scripts/it.sh": "echo \"run make sqlc-install\" >&2\n"}, ""},
		// Reach outside scripts/: every *.sh in the tree is scanned.
		{"tools/db.sh runs docker", map[string]string{"tools/db.sh": "docker run x\n"}, "tools/db.sh:1 runs docker outside"},
		{"marked script outside scripts/", map[string]string{"tools/db.sh": itBegin + "docker run x\n" + itEnd}, ""},
		// No directory is skipped by its name: a checked-in script under
		// node_modules, vendor, third_party or .local is scanned too.
		{"node_modules is scanned", map[string]string{"node_modules/x/y.sh": "psql -c x\n"}, "node_modules/x/y.sh:1 runs psql"},
		{"vendor is scanned", map[string]string{"vendor/y.sh": "docker run x\n"}, "vendor/y.sh:1 runs docker outside"},
		{"nested vendor is scanned", map[string]string{"sub/vendor/y.sh": "psql -c x\n"}, "sub/vendor/y.sh:1 runs psql"},
		{"third_party is scanned", map[string]string{"third_party/t/y.sh": "pg_isready\n"}, "third_party/t/y.sh:1 runs pg_isready"},
		{".local is scanned", map[string]string{".local/y.sh": "psql -c x\n"}, ".local/y.sh:1 runs psql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := scriptsRepo(tc.files)
			if tc.want == "" {
				wantClean(t, vs)
				return
			}
			wantViolation(t, vs, tc.want)
		})
	}
}

// Claim 4.2: a recipe running a script outside scripts/ cannot hide psql.
func TestScanReachesAScriptARecipeRunsAnywhere(t *testing.T) {
	vs := fixtureRepo("ci", "ci: ; ./ci/x.sh\n", map[string]string{"ci/x.sh": "psql x\n"})
	wantViolation(t, vs, "ci/x.sh:1 runs psql")
}

// Words that merely mention a tool are not uses of it.
func TestScanToolsIgnoresMentionsThatAreNotUses(t *testing.T) {
	script := "# docker and psql are named here only in a comment\n" +
		"echo \"needs docker or psql\" >&2\n" +
		"if [ \"$IT_SERVICES\" = docker ]; then :; fi\n" +
		"case \"$IT_SERVICES\" in\n  docker | local) ;;\nesac\n" +
		"start_docker_services() { :; }\n" +
		"start_docker_services\n"
	wantClean(t, scriptsRepo(map[string]string{"scripts/it.sh": script}))
}

// Claim 4.2: only the deny wrapper, at its exact path, is exempt.
func TestScanToolsExemptsOnlyTheDenyWrapperPath(t *testing.T) {
	wrapper := "DENIED_TOOLS=(docker psql timeout gtimeout)\ndocker ps\npsql -c x\n"
	wantClean(t, scriptsRepo(map[string]string{denyWrapper: wrapper}))
	for _, p := range []string{"scripts/other.sh", "sub/scripts/without-docker.sh"} {
		t.Run(p, func(t *testing.T) {
			wantViolation(t, scriptsRepo(map[string]string{p: wrapper}), p+":3 runs psql")
		})
	}
	// The wrapper is still checked for a bare make.
	wantViolation(t, scriptsRepo(map[string]string{denyWrapper: "make x\n"}), denyWrapper+":1 runs a bare `make`")
}

// shellFiles prunes no directory by its name: the tree it walks is the
// checkout's tracked files (trackedTree), so every *.sh in it is scanned.
func TestShellFilesWalksEveryDirectory(t *testing.T) {
	fsys := fixtureFS("", "", map[string]string{
		"a.sh": "", "tools/b.sh": "", "x/y/c.sh": "", "scripts/d.txt": "",
		"node_modules/f.sh": "", "vendor/g.sh": "", "third_party/h.sh": "", ".local/i.sh": "",
		"sub/vendor/j.sh": "", "sub/node_modules/k.sh": "",
	})
	got, err := shellFiles(fsys)
	if err != nil {
		t.Fatal(err)
	}
	want := ".local/i.sh,a.sh,node_modules/f.sh,sub/node_modules/k.sh,sub/vendor/j.sh,third_party/h.sh,tools/b.sh,vendor/g.sh,x/y/c.sh"
	if strings.Join(got, ",") != want {
		t.Fatalf("shellFiles = %v, want %s", got, want)
	}
}

// Claims 4.2 and 4.3: a CI recipe calling a checked-in script under a
// directory once pruned by name: the guard names the script and what it
// needs.
func TestScanReachesScriptsUnderVendoredDirectories(t *testing.T) {
	for _, dir := range []string{"vendor", "third_party", "node_modules", ".local", "sub/vendor"} {
		t.Run(dir, func(t *testing.T) {
			p := dir + "/tool/x.sh"
			vs := fixtureRepo("ci", "ci: ; ./"+p+"\n", map[string]string{p: "psql -c x\ncurl -o y https://example.com/y\n"})
			wantViolation(t, vs, p+":1 runs psql")
			wantViolation(t, vs, p+":2 downloads outside scripts/fetch-verified.sh: runs curl")
		})
	}
}

// serviceFixture is a job with the given services and one integration step.
func serviceFixture(services, env string, files map[string]string, mutate func(*config)) []string {
	wf := fixtureHeader + services + "    steps:\n      - run: make it\n" + env
	mk := ".PHONY: it\nit:\n\t./scripts/it.sh\n"
	m := map[string]string{"scripts/it.sh": "x=1\n", "scripts/provider.sh": "x=1\n"}
	for k, v := range files {
		m[k] = v
	}
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.providers = map[string]provider{
		"db":    {script: "scripts/provider.sh", vars: []string{"DB_URL"}},
		"cache": {script: "scripts/provider.sh", vars: []string{"CACHE_ADDR"}},
	}
	cfg.integrationScript = "scripts/it.sh"
	cfg.integrationVars = []string{"DB_URL", "CACHE_ADDR"}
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

// Claim 4.5: the integration step's endpoint variables are required by the
// script, not by the declared services, so removing a service together with
// its endpoint (or providing it externally and forgetting the env entry)
// still fails.
func TestCheckServicesRequiresEndpointsWithoutServices(t *testing.T) {
	svcDB := "    services:\n      db:\n        image: x\n"
	wantViolation(t, serviceFixture(svcDB, "        env:\n          DB_URL: a\n", nil, nil), "does not set CACHE_ADDR, which scripts/it.sh needs in env mode")
	wantViolation(t, serviceFixture("", "        env:\n          DB_URL: a\n", nil, nil), "does not set CACHE_ADDR")
	wantViolation(t, serviceFixture("", "", nil, nil), "does not set DB_URL")
	// External services with both endpoints set pass.
	wantClean(t, serviceFixture("", envBoth, nil, nil))
}

func TestCheckServicesFindsTheIntegrationStepByItsDryRun(t *testing.T) {
	// No step's dry-run runs the integration script.
	wantViolation(t, serviceFixture(svcBoth, envBoth, nil, func(c *config) { c.integrationScript = "scripts/nothere.sh" }),
		"found 0")
	// Reached through a prerequisite, the step is still found.
	wf := fixtureHeader + svcBoth + "    steps:\n      - run: make ci\n" + envBoth
	mk := "ci: it\nit:\n\tIT=env ./scripts/it.sh\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.providers = map[string]provider{"db": {script: "scripts/p.sh"}, "cache": {script: "scripts/p.sh"}}
	cfg.integrationScript = "scripts/it.sh"
	cfg.integrationVars = nil
	files := map[string]string{"scripts/it.sh": "x=1\n", "scripts/p.sh": "x=1\n"}
	wantClean(t, checkRepo(fixtureFS(wf, mk, files), cfg))
	// Two steps reach it.
	wf = fixtureHeader + svcBoth + "    steps:\n      - run: make it\n" + envBoth + "      - run: make it2\n" + envBoth
	mk = ".PHONY: it it2\nit:\n\t./scripts/it.sh\nit2:\n\t./scripts/it.sh\n"
	wantViolation(t, checkRepo(fixtureFS(wf, mk, files), cfg), "found 2")
	// A job with no services and no step reaching the script asks nothing.
	wantClean(t, fixtureRepo("build", ".PHONY: build\nbuild:\n\t@:\n", nil))
}
