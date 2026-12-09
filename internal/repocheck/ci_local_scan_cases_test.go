package repocheck

import (
	"reflect"
	"testing"
)

// A case arm's pattern is text, but a command on the same line after it runs.
func TestToolsRunSeesACommandAfterACasePattern(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{`  docker | local) ;;`, nil},
		{`  docker) pg_isready -h x ;;`, []string{"pg_isready"}},
		{`  local) psql -c x ;;`, []string{"psql"}},
		{`  "docker") docker info ;;`, []string{"docker"}},
		{`  *) run_bounded 15 x docker ps ;;`, []string{"docker"}},
		{`  env|ci) out="$(pg_isready)" ;;`, []string{"pg_isready"}},
		{`  docker) echo docker ;;`, nil},
	} {
		if got := toolsRun(tc.line, allTools); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("toolsRun(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// Through the whole guard: a readiness check on a case arm's line is caught.
func TestScanToolsRefusesAToolOnACaseArmLine(t *testing.T) {
	script := "source scripts/provider.sh\n" +
		"case \"$IT_SERVICES\" in\n  local) pg_isready -h x ;;\nesac\n"
	wantViolation(t, toolFixture("./scripts/it.sh", map[string]string{"scripts/it.sh": script, "scripts/provider.sh": "x\n"}),
		"scripts/it.sh:3 runs pg_isready")
}

// The marked script must reach its provider itself: another CI step reaching
// the provider does not stand in for it.
func TestCheckProviderNeedsTheProviderReachedFromTheScript(t *testing.T) {
	wf := fixtureHeader + "    steps:\n      - run: make it\n      - run: make warm\n"
	mk := ".PHONY: it warm\nit:\n\t./scripts/it.sh\nwarm:\n\t./scripts/provider.sh\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.dockerScripts = map[string]string{"scripts/it.sh": "scripts/provider.sh"}
	files := map[string]string{
		"scripts/it.sh":       "echo hi\n" + itBegin + itEnd,
		"scripts/provider.sh": "x\n",
	}
	wantViolation(t, checkRepo(fixtureFS(wf, mk, files), cfg), "is not reached from it")

	// Reached through a script the marked script names still counts.
	files["scripts/it.sh"] = "./scripts/inner.sh\n" + itBegin + itEnd
	files["scripts/inner.sh"] = "source scripts/provider.sh\n"
	if vs := checkRepo(fixtureFS(wf, mk, files), cfg); violationsContain(vs, "is not reached from it") {
		t.Fatalf("provider reached through inner.sh, got %q", vs)
	}
}
