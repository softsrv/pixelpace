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
