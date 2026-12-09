// Package repocheck holds the guard for the class "the runner lacks what a CI
// step needs": it reads .github/workflows/ci.yml and the Makefile and scripts
// the CI steps reach, and fails go test when a step cannot be run by the same
// make target in a runner that has no Docker, no psql and no package manager.
// It is test-only: there is no non-test code here.
package repocheck

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// config is everything the guard decides from, so a fixture can change one
// part and keep the rest. realConfig is the repository's own.
type config struct {
	workflow, makefile, jobID string
	jobKeys, stepKeys         map[string]bool
	goCommands                map[string]bool
}

func set(words ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range words {
		m[w] = true
	}
	return m
}

func realConfig() config {
	return config{
		workflow: ".github/workflows/ci.yml",
		makefile: "Makefile",
		jobID:    "ci",
		// Anything else on the job (container:, needs:, an env: that
		// redirects tools, ...) changes what the steps run in, so it is
		// refused until this list and the guard learn about it.
		jobKeys:  set("runs-on", "permissions", "services", "steps"),
		stepKeys: set("name", "uses", "with", "run", "env"),
		// The only go commands a step may run: they need no Makefile target
		// and no service.
		goCommands: set("go test ./..."),
	}
}

var makeTargetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// classifyRun decides what one step's `run:` is. It returns the make target
// when the step is `make <target>`, "" for an allowlisted go command, and a
// violation otherwise.
func classifyRun(run string, block bool, mk *makefile, cfg config) (target, violation string) {
	switch {
	case block:
		return "", "run is a multi-line or folded block; a step must be one `make <target>`"
	case strings.TrimSpace(run) == "":
		return "", "run is empty"
	case strings.ContainsAny(run, "&|;<>$`\"'\\(){}*?!~#\r\n"):
		return "", fmt.Sprintf("run %q uses shell syntax; a step must be one `make <target>`", run)
	}
	f := strings.Fields(run)
	if cfg.goCommands[strings.Join(f, " ")] {
		return "", ""
	}
	if len(f) != 2 || f[0] != "make" || !makeTargetName.MatchString(f[1]) {
		return "", fmt.Sprintf("run %q is neither `make <target>` nor an allowlisted go command", run)
	}
	if _, ok := mk.targets[f[1]]; !ok {
		return "", fmt.Sprintf("run %q: the Makefile has no target %q", run, f[1])
	}
	return f[1], ""
}

// checkSteps checks the shape of the job and of every step, and returns the
// make target of each step that runs one (by step index).
func checkSteps(j *job, mk *makefile, cfg config) (targets map[int]string, violations []string) {
	targets = map[int]string{}
	for _, k := range j.keys {
		if !cfg.jobKeys[k] {
			violations = append(violations, fmt.Sprintf("job %q has the key %q, which the guard does not know", cfg.jobID, k))
		}
	}
	for _, s := range j.steps {
		where := fmt.Sprintf("step %d (%s)", s.index, s.name)
		for _, k := range s.keys {
			if !cfg.stepKeys[k] {
				violations = append(violations, fmt.Sprintf("%s has the key %q, which the guard does not know", where, k))
			}
		}
		hasUses, hasRun := containsKey(s.keys, "uses"), containsKey(s.keys, "run")
		switch {
		case hasUses == hasRun:
			violations = append(violations, fmt.Sprintf("%s must have exactly one of uses and run", where))
		case hasRun:
			target, v := classifyRun(s.run, s.runBlock, mk, cfg)
			if v != "" {
				violations = append(violations, where+": "+v)
			} else if target != "" {
				targets[s.index] = target
			}
		}
	}
	return targets, violations
}

func containsKey(keys []string, k string) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

// checkRepo is the whole guard: every violation found in the workflow and in
// what its steps reach, sorted.
func checkRepo(fsys fs.FS, cfg config) []string {
	var out []string
	wf, err := fs.ReadFile(fsys, cfg.workflow)
	if err != nil {
		return []string{"cannot read the workflow: " + err.Error()}
	}
	mfSrc, err := fs.ReadFile(fsys, cfg.makefile)
	if err != nil {
		return []string{"cannot read the Makefile: " + err.Error()}
	}
	mk := parseMakefile(string(mfSrc))
	j, err := parseWorkflow(string(wf), cfg.jobID)
	if err != nil {
		return []string{"cannot parse the workflow: " + err.Error()}
	}
	_, v := checkSteps(j, mk, cfg)
	out = append(out, v...)
	sort.Strings(out)
	return out
}

func TestCIStepsAreRunnableLocally(t *testing.T) {
	for _, v := range checkRepo(os.DirFS("../.."), realConfig()) {
		t.Error(v)
	}
}
