// Package repocheck holds the guard for the class "the runner lacks what a CI
// step needs": it reads .github/workflows/ci.yml and the Makefile and scripts
// the CI steps reach, and fails go test when a step cannot be run by the same
// make target in a runner that has no Docker, no psql and no package manager.
// It is test-only: there is no non-test code here.
package repocheck

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
)

// config is everything the guard decides from, so a fixture can change one
// part and keep the rest. realConfig is the repository's own.
type config struct {
	workflow, makefile, jobID string
	jobKeys, stepKeys         map[string]bool
	goCommands                map[string]bool
	// uses is the closed allowlist of actions (claim 4.4).
	uses map[string]useEntry
	// dockerScripts: scripts that may hold marked Docker-mode blocks, each
	// with the script that provides the same service without Docker (claim 4.2).
	dockerScripts map[string]string
	// denyScripts: scripts whose purpose is to refuse docker and psql; they
	// name those tools only to deny them and are not scanned.
	denyScripts map[string]bool
	// providers: each service container of the job, with the no-Docker
	// provider that fills the same role (claim 4.5).
	providers map[string]provider
	// integrationScript is the script whose closure marks the integration step.
	integrationScript string
}

// provider is how a service is supplied without Docker: the script that starts
// it, and the variables the integration step must pass for it.
type provider struct {
	script string
	vars   []string
}

// useEntry is one allowed action: the make target that is its local form
// ("" when the runner needs none), and why a drift between the two is
// accepted ("" when there is none to accept).
type useEntry struct {
	local, exclusion string
}

// usesAllowlist is the closed set of actions job `ci` may use. checkout and
// setup-go need no local form: the runner already has the source tree and Go.
// golangci-lint-action runs as `make lint`; the two are deliberately not
// version-locked (CI pins v2.14.0, `make lint` runs whichever golangci-lint
// is installed), an accepted drift, written here so it is a decision.
var usesAllowlist = map[string]useEntry{
	"actions/checkout": {},
	"actions/setup-go": {},
	"golangci/golangci-lint-action": {
		local:     "lint",
		exclusion: "CI pins golangci-lint v2.14.0 while `make lint` is unpinned; the drift is accepted and tracked as its own finding",
	},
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
		uses:       usesAllowlist,
		dockerScripts: map[string]string{
			"scripts/test-integration.sh": "scripts/local-services.sh",
		},
		denyScripts: set("scripts/without-docker.sh"),
		providers: map[string]provider{
			"postgres": {script: "scripts/local-services.sh", vars: []string{"TEST_DATABASE_URL"}},
			"valkey":   {script: "scripts/local-services.sh", vars: []string{"VALKEY_ADDR"}},
		},
		integrationScript: "scripts/test-integration.sh",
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
	if r, ok := firstNonShellChar(run); ok {
		return "", fmt.Sprintf("run %q holds %U, which the CI shell does not split words on; a step must be one `make <target>` in printable ASCII", run, r)
	}
	f := shellFields(run)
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

// firstNonShellChar returns the first rune of run that is neither printable
// ASCII nor a blank (space, tab). The CI shell splits words only on blanks,
// so a Unicode space (a nonbreaking space, an ideographic space, ...) would
// join `make` and its target into one command name there; anything outside
// this set is refused rather than read the way the shell would not.
func firstNonShellChar(run string) (rune, bool) {
	for _, r := range run {
		if r != ' ' && r != '\t' && (r < 0x21 || r > 0x7e) {
			return r, true
		}
	}
	return 0, false
}

// shellFields splits run into words the way the CI shell does for a command
// with no shell syntax: on runs of spaces and tabs only.
func shellFields(run string) []string {
	return strings.FieldsFunc(run, func(r rune) bool { return r == ' ' || r == '\t' })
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

// checkUses checks every `uses:` action of the job against the closed
// allowlist: an action outside it is a violation, so is an entry whose local
// make target is missing from the Makefile, and so is an entry no step uses
// (a stale allowance would otherwise stay as a silent exception).
func checkUses(j *job, mk *makefile, cfg config) []string {
	var out []string
	used := map[string]bool{}
	for _, s := range j.steps {
		if s.uses == "" {
			continue
		}
		name, _, _ := strings.Cut(s.uses, "@")
		if _, ok := cfg.uses[name]; !ok {
			out = append(out, fmt.Sprintf("step %d (%s) uses %q, which is not in the allowlist of actions that have a local form", s.index, s.name, s.uses))
			continue
		}
		used[name] = true
	}
	for name, e := range cfg.uses {
		if e.local != "" {
			if _, ok := mk.targets[e.local]; !ok {
				out = append(out, fmt.Sprintf("allowlisted action %q has the local form `make %s`, but the Makefile has no target %q", name, e.local, e.local))
			}
		}
		if !used[name] {
			out = append(out, fmt.Sprintf("allowlist entry %q is used by no step of job %q; remove it", name, cfg.jobID))
		}
	}
	return out
}

// integrationStep returns the index of every step whose closure reaches the
// integration script.
func integrationStep(fsys fs.FS, mk *makefile, targets map[int]string, cfg config) []int {
	var idx []int
	for i, t := range targets {
		if closure(fsys, mk, []string{t}).hasScript(cfg.integrationScript) {
			idx = append(idx, i)
		}
	}
	sort.Ints(idx)
	return idx
}

// checkServices: every service container has a declared no-Docker provider
// whose script exists, and the integration step passes the variables the
// providers of the job's services fill (a service the job does not declare
// asks nothing of the step).
func checkServices(fsys fs.FS, j *job, mk *makefile, targets map[int]string, cfg config) []string {
	var out []string
	need := map[string]bool{}
	for _, name := range j.services {
		p, ok := cfg.providers[name]
		if !ok {
			out = append(out, fmt.Sprintf("service %q has no declared no-Docker provider; add one to the provider table or remove the service", name))
			continue
		}
		if _, err := fs.Stat(fsys, p.script); err != nil {
			out = append(out, fmt.Sprintf("service %q: its provider script %s does not exist", name, p.script))
		}
		for _, v := range p.vars {
			need[v] = true
		}
	}
	if len(j.services) == 0 {
		return out
	}
	steps := integrationStep(fsys, mk, targets, cfg)
	if len(steps) != 1 {
		return append(out, fmt.Sprintf("the job declares services, so exactly one step must run %s through a make target; found %d", cfg.integrationScript, len(steps)))
	}
	env := j.steps[steps[0]-1].env
	var vars []string
	for v := range need {
		vars = append(vars, v)
	}
	sort.Strings(vars)
	for _, v := range vars {
		if strings.TrimSpace(env[v]) == "" {
			out = append(out, fmt.Sprintf("step %d runs the integration tests but its env does not set %s, which a provider of the job's services fills", steps[0], v))
		}
	}
	return out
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
	targets, v := checkSteps(j, mk, cfg)
	out = append(out, v...)
	var roots []string
	for _, t := range targets {
		roots = append(roots, t)
	}
	r := closure(fsys, mk, roots)
	out = append(out, checkUnsupportedDeps(mk, r)...)
	out = append(out, scanTools(fsys, mk, r, cfg)...)
	out = append(out, scanFetch(fsys, mk, r, cfg)...)
	out = append(out, checkServices(fsys, j, mk, targets, cfg)...)
	out = append(out, checkUses(j, mk, cfg)...)
	sort.Strings(out)
	return out
}
