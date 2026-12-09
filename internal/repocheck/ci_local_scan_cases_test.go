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
	script := "case \"$IT_SERVICES\" in\n  local) pg_isready -h x ;;\nesac\n"
	wantViolation(t, scriptsRepo(map[string]string{"scripts/it.sh": script}), "scripts/it.sh:2 runs pg_isready")
}
