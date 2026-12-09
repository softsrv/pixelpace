package repocheck

import (
	"strings"
	"testing"
)

// A rule's targets and prerequisites are expanded as GNU Make expands them
// when it reads the line, so a target named through a variable is followed.
func TestParseMakefileExpandsVariablesInRuleLines(t *testing.T) {
	for _, tc := range []struct{ name, src, target, want string }{
		{"recursive var", "DEPS = b c\na: $(DEPS)\nb:\nc:\n", "a", "b,c"},
		{"simple var, braces", "DEPS := b\na: ${DEPS} c\nb:\nc:\n", "a", "b,c"},
		{"appended var", "DEPS := b\nDEPS += c\na: $(DEPS)\nb:\nc:\n", "a", "b,c"},
		{"nested var", "X = b\nDEPS = $(X) c\na: $(DEPS)\nb:\nc:\n", "a", "b,c"},
		{"substitution ref", "DEPS = b.x c.x\na: $(DEPS:.x=)\nb:\nc:\n", "a", "b,c"},
		{"target named by a var", "T = a\n$(T): b\nb:\n", "a", "b"},
		{"colon inside a reference", "DEPS = b c\na: $(DEPS:%=%)\nb:\nc:\n", "a", "b,c"},
		{"run-time word not followed", "a: $(shell echo b) c\nb:\nc:\n", "a", "c"},
		{"literal still read", "a: b c\nb:\nc:\n", "a", "b,c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mk := parseMakefile(tc.src)
			tg, ok := mk.targets[tc.target]
			if !ok {
				t.Fatalf("no target %q in %v", tc.target, mk.targets)
			}
			if got := strings.Join(tg.deps, ","); got != tc.want {
				t.Fatalf("deps = %q, want %q", got, tc.want)
			}
		})
	}
}

// An assignment line stays an assignment, never a target.
func TestParseMakefileVariableLinesAreNotTargets(t *testing.T) {
	mk := parseMakefile("DEPS := b\nb:\n")
	if _, ok := mk.targets["DEPS"]; ok {
		t.Fatalf("DEPS read as a target")
	}
	if mk.vars["DEPS"] != "b" {
		t.Fatalf("vars = %v", mk.vars)
	}
}

// varDepFixture is a CI step `make it` where `it` reaches `db` only through a
// variable prerequisite.
func varDepFixture(makefile string, files map[string]string) []string {
	wf := fixtureHeader + "    steps:\n      - run: make it\n"
	cfg := fixtureConfig()
	cfg.uses = nil
	cfg.dockerScripts = map[string]string{"scripts/it.sh": "scripts/provider.sh"}
	cfg.denyScripts = set("scripts/deny.sh")
	return checkRepo(fixtureFS(wf, makefile, files), cfg)
}

// Claim 4.2 through a variable prerequisite: the guard scans the recipe and
// scripts of a target Make runs because a variable names it.
func TestScanToolsFollowsVariablePrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, mk string
		files    map[string]string
		want     string
	}{
		{"psql in a recipe", ".PHONY: it db\nDEPS = db\nit: $(DEPS)\ndb:\n\tpsql -c x\n", nil, "runs psql"},
		{"docker in a recipe", ".PHONY: it db\nDEPS := db\nit: ${DEPS}\ndb:\n\tdocker run x\n", nil, "runs docker"},
		{"psql in a script", ".PHONY: it db\nDEPS = db\nit: $(DEPS)\ndb:\n\t./scripts/db.sh\n", map[string]string{"scripts/db.sh": "psql -c x\n"}, "scripts/db.sh:1 runs psql"},
		{"target named by a variable", ".PHONY: it db\nT = db\nit: db\n$(T):\n\tdocker ps\n", nil, "runs docker"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantViolation(t, varDepFixture(tc.mk, tc.files), tc.want) })
	}
	wantClean(t, varDepFixture(".PHONY: it db\nDEPS = db\nit: $(DEPS)\ndb:\n\tgo build ./...\n", nil))
}

func TestClosureFollowsVariablePrerequisites(t *testing.T) {
	mk := parseMakefile("MORE = c\nDEPS = b $(MORE)\na: $(DEPS)\nb:\n\t./scripts/b.sh\nc:\n\t@:\n")
	r := closure(fixtureFS("", "", map[string]string{"scripts/b.sh": "x\n"}), mk, []string{"a"})
	if got := strings.Join(r.targets, ","); got != "a,b,c" {
		t.Fatalf("targets = %s", got)
	}
	if got := strings.Join(r.scriptPaths(), ","); got != "scripts/b.sh" {
		t.Fatalf("scripts = %s", got)
	}
}

// Fail closed: a reached rule whose prerequisite only make can resolve at run
// time is a violation; the same rule unreached is not.
func TestUnsupportedPrerequisiteOnAReachedRuleFails(t *testing.T) {
	for name, mk := range map[string]string{
		"shell":    ".PHONY: it db\nit: $(shell echo db)\ndb:\n\tpsql -c x\n",
		"wildcard": ".PHONY: it\nit: $(wildcard *.x)\n\t@:\n",
	} {
		t.Run(name, func(t *testing.T) {
			wantViolation(t, varDepFixture(mk, nil), "the guard cannot follow it")
		})
	}
	wantClean(t, varDepFixture(".PHONY: it other\nit:\n\tgo build ./...\nother: $(shell echo db)\n\t@:\n", nil))
}
