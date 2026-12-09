// Package repocheck holds the guard for the class "the runner lacks what a CI
// step needs": it reads .github/workflows/ci.yml, asks GNU Make's own dry-run
// what each CI make step runs, scans every shell script in the tree, and fails
// go test when a step cannot be run by the same make target in a runner that
// has no Docker, no psql and no package manager. It is test-only: there is no
// non-test code here.
package repocheck

import (
	"fmt"
	"io/fs"
	"path"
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
	// providers: each service container of the job, with the no-Docker
	// provider that fills the same role (claim 4.5).
	providers map[string]provider
	// integrationScript is the script whose name in a step's dry-run text
	// marks the integration step.
	integrationScript string
	// integrationVars are the endpoint variables integrationScript requires
	// in env mode; the integration step must set each, services or not.
	integrationVars []string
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
		providers: map[string]provider{
			"postgres": {script: "scripts/local-services.sh", vars: []string{"TEST_DATABASE_URL"}},
			"valkey":   {script: "scripts/local-services.sh", vars: []string{"VALKEY_ADDR"}},
		},
		integrationScript: "scripts/test-integration.sh",
		// As scripts/test-integration.sh's env mode reads them (its
		// `for var in ...` check; TestRepoCI pins the two lists together).
		integrationVars: []string{"TEST_DATABASE_URL", "VALKEY_ADDR"},
	}
}

// makeTargetName is one target of a `make <targets>` step: it starts with a
// letter or digit, so a flag (-i, -f, -j4, --) is never taken for one, and it
// holds no `=`, so no VAR=value override passes.
var makeTargetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// classifyRun decides what one step's `run:` is. It returns the make targets
// when the step is `make <targets>`, none for an allowlisted go command, and a
// violation otherwise. Whether Make can resolve the targets is dryRun's
// answer, not this function's.
func classifyRun(run string, block bool, cfg config) (targets []string, violation string) {
	switch {
	case block:
		return nil, "run is a multi-line or folded block; a step must be one `make <targets>`"
	case strings.TrimSpace(run) == "":
		return nil, "run is empty"
	case strings.ContainsAny(run, "&|;<>$`\"'\\(){}*?!~#\r\n"):
		return nil, fmt.Sprintf("run %q uses shell syntax; a step must be one `make <targets>`", run)
	}
	if r, ok := firstNonShellChar(run); ok {
		return nil, fmt.Sprintf("run %q holds %U, which the CI shell does not split words on; a step must be one `make <targets>` in printable ASCII", run, r)
	}
	f := shellFields(run)
	if cfg.goCommands[strings.Join(f, " ")] {
		return nil, ""
	}
	if len(f) < 2 || f[0] != "make" {
		return nil, fmt.Sprintf("run %q is neither `make <targets>` nor an allowlisted go command", run)
	}
	for _, t := range f[1:] {
		if !makeTargetName.MatchString(t) {
			return nil, fmt.Sprintf("run %q: %q is not a plain make target (no flags, no VAR=value); a step must be `make <targets>`", run, t)
		}
	}
	return f[1:], ""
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
// make targets of each step that runs make (by step index).
func checkSteps(j *job, cfg config) (targets map[int][]string, violations []string) {
	targets = map[int][]string{}
	for _, k := range j.keys {
		if !cfg.jobKeys[k] {
			violations = append(violations, fmt.Sprintf("job %q has the key %q, which the guard does not know", cfg.jobID, k))
		}
	}
	for _, s := range j.steps {
		where := stepName(s)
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
			ts, v := classifyRun(s.run, s.runBlock, cfg)
			if v != "" {
				violations = append(violations, where+": "+v)
			} else if len(ts) > 0 {
				targets[s.index] = ts
			}
		}
	}
	return targets, violations
}

func stepName(s step) string { return fmt.Sprintf("step %d (%s)", s.index, s.name) }

// checkUses checks every `uses:` action of the job against the closed
// allowlist: a present but empty or null `uses` is a violation (it must not
// skip the allowlist), so is an action outside it, an entry whose local make
// target Make cannot resolve, and an entry no step uses (a stale allowance
// would otherwise stay as a silent exception).
func checkUses(fsys fs.FS, j *job, cfg config) []string {
	var out []string
	used := map[string]bool{}
	for _, s := range j.steps {
		if !containsKey(s.keys, "uses") {
			continue
		}
		if strings.TrimSpace(s.uses) == "" {
			out = append(out, fmt.Sprintf("%s has a uses key with an empty or null value; name an allowlisted action", stepName(s)))
			continue
		}
		name, _, _ := strings.Cut(s.uses, "@")
		if _, ok := cfg.uses[name]; !ok {
			out = append(out, fmt.Sprintf("%s uses %q, which is not in the allowlist of actions that have a local form", stepName(s), s.uses))
			continue
		}
		used[name] = true
	}
	names := make([]string, 0, len(cfg.uses))
	for name := range cfg.uses {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if e := cfg.uses[name]; e.local != "" {
			if _, problems := dryRun(fsys, []string{e.local}, nil); len(problems) > 0 {
				out = append(out, fmt.Sprintf("allowlisted action %q has the local form `make %s`, which Make cannot resolve: %s", name, e.local, strings.Join(problems, "; ")))
			}
		}
		if !used[name] {
			out = append(out, fmt.Sprintf("allowlist entry %q is used by no step of job %q; remove it", name, cfg.jobID))
		}
	}
	return out
}

// integrationStep returns the index of every step whose dry-run text runs the
// integration script (a command word whose base name is the script's).
func integrationStep(texts map[int]string, cfg config) []int {
	var idx []int
	for i, text := range texts {
		if namesScript(text, path.Base(cfg.integrationScript)) {
			idx = append(idx, i)
		}
	}
	sort.Ints(idx)
	return idx
}

// namesScript reports whether any word of the shell text, split into
// commands by shellCommands (so a path wrapped by a backslash-newline is one
// word, as the shell reads it), has the base name base.
func namesScript(text, base string) bool {
	cmds, _ := shellCommands(text) // an unclosed quote is reported by scanTools
	for _, c := range cmds {
		for _, st := range shellTokens(c.text) {
			for _, w := range st {
				if path.Base(unquote(w)) == base {
					return true
				}
			}
		}
	}
	return false
}

// checkServices: every service container has a declared no-Docker provider
// whose script exists; and whenever a step reaches the integration script it
// is exactly one step, and its env sets every endpoint variable the script
// needs in env mode (cfg.integrationVars, whatever services the job declares)
// plus every variable the providers of the job's services fill. A job with
// services but no integration step is a violation; a job with neither asks
// nothing.
func checkServices(fsys fs.FS, j *job, texts map[int]string, cfg config) []string {
	var out []string
	need := map[string]bool{}
	for _, v := range cfg.integrationVars {
		need[v] = true
	}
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
	steps := integrationStep(texts, cfg)
	switch {
	case len(steps) == 0 && len(j.services) == 0:
		return out
	case len(steps) != 1:
		return append(out, fmt.Sprintf("exactly one step must run %s through a make target (the job declares %d services); found %d", cfg.integrationScript, len(j.services), len(steps)))
	}
	env := j.steps[steps[0]-1].env
	var vars []string
	for v := range need {
		vars = append(vars, v)
	}
	sort.Strings(vars)
	for _, v := range vars {
		if strings.TrimSpace(env[v]) == "" {
			out = append(out, fmt.Sprintf("step %d runs the integration tests but its env does not set %s, which %s needs in env mode", steps[0], v, cfg.integrationScript))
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

// dryRunSteps asks Make what each make step runs, in CI's context (the tree
// and the step's own env), and returns that text by step index with every
// problem Make reported, named by its step.
func dryRunSteps(fsys fs.FS, j *job, targets map[int][]string) (texts map[int]string, problems []string) {
	texts = map[int]string{}
	idx := make([]int, 0, len(targets))
	for i := range targets {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		text, ps := dryRun(fsys, targets[i], j.steps[i-1].env)
		for _, p := range ps {
			problems = append(problems, stepName(j.steps[i-1])+": "+p)
		}
		texts[i] = text
	}
	return texts, problems
}

// checkRepo is the whole guard: every violation found in the workflow, in
// what Make prints for its make steps and in every shell script, sorted.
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
	out = append(out, checkIncludes(string(mfSrc))...)
	out = append(out, checkMakeInputs(string(mfSrc))...)
	j, err := parseWorkflow(string(wf), cfg.jobID)
	if err != nil {
		return append(out, "cannot parse the workflow: "+err.Error())
	}
	targets, v := checkSteps(j, cfg)
	out = append(out, v...)
	texts, v := dryRunSteps(fsys, j, targets)
	out = append(out, v...)
	out = append(out, scanTools(fsys, j, texts)...)
	out = append(out, scanFetch(fsys, j, texts)...)
	out = append(out, checkServices(fsys, j, texts, cfg)...)
	out = append(out, checkUses(fsys, j, cfg)...)
	sort.Strings(out)
	return out
}
