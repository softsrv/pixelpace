package repocheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"
	"time"
)

// What a CI step reaches is asked of GNU Make itself, never re-implemented:
// dryRun runs the real `make -n` for the step's targets, and the recipe text
// Make prints (prerequisites, `:=` values, inline `t: ; cmd` recipes and
// $(MAKE) recursion included) is what claims 4.2 and 4.5 read. Every shell
// script in the tree is scanned on its own (shellFiles), so a script a recipe
// runs needs no following.

// dryRunTimeout bounds one dry-run; a Makefile that does not finish in it is a
// violation, never a wait.
const dryRunTimeout = 60 * time.Second

// sandboxTools are the only commands on PATH during a dry-run: the Makefile's
// own $(shell ...) calls need them to work out SQLC_OS and SQLC_ARCH. Any
// other $(shell ...) command is not found, writes to stderr, and so fails the
// dry-run loudly.
var sandboxTools = []string{"uname", "tr", "sed"}

// dryRun prints, with GNU Make's own -n, every command `make <targets>` would
// run in CI's context: in a fresh copy of the whole tree fsys holds (the
// checkout's tracked files, trackedTree, so a recipe chosen by a checked-in
// file is the one CI gets; never the real tree, since a $(shell ...) runs
// even under -n), with the step's declared env plus the CI=true and
// GITHUB_ACTIONS=true every GitHub-hosted step has, and a PATH of
// sandboxTools only, so the caller's MAKEFLAGS, GOFLAGS or SQLC_* cannot
// change the answer. A file a $(wildcard ...) names that the tree lacks may be
// created by an earlier step (sqlc-install makes the sqlc that sqlc-check
// selects), so Make is asked once for every presence combination of those
// paths (the tree as it is, each path alone, ..., all of them; at most
// maxPresencePaths paths, more fails closed) and every distinct text is
// returned. What the guard cannot reproduce fails
// closed: a wildcard path outside the copy or a pattern matching nothing, an
// undefined variable (--warn-undefined-variables writes to stderr), a step
// env that sets PATH. Make is called by its absolute path, so $(MAKE)
// expands to that path and Make follows the recursion under -n; a bare
// `make` at command position is not followed and is a problem. A non-zero
// exit, any stderr output or a timeout is a problem naming the targets. (A
// `+`-prefixed recipe line runs even under -n; in the sandbox it finds none
// of the tools a real recipe needs, so it fails the same way.)
func dryRun(fsys fs.FS, targets []string, env map[string]string) (text string, problems []string) {
	what := "make " + strings.Join(targets, " ")
	fail := func(format string, a ...any) (string, []string) {
		return "", []string{fmt.Sprintf("%s: the dry-run could not run: %s", what, fmt.Sprintf(format, a...))}
	}
	src, err := fs.ReadFile(fsys, "Makefile")
	if err != nil {
		return fail("%v", err)
	}
	if _, ok := env["PATH"]; ok {
		return fail("the step's env sets PATH, which the guard cannot reproduce")
	}
	makeBin, err := exec.LookPath("make")
	if err != nil {
		return fail("GNU Make is not on PATH: %v", err)
	}
	if makeBin, err = filepath.Abs(makeBin); err != nil {
		return fail("%v", err)
	}
	dir, err := os.MkdirTemp("", "repocheck-dryrun-")
	if err != nil {
		return fail("%v", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			problems = append(problems, fmt.Sprintf("%s: removing the dry-run sandbox failed: %v", what, err))
		}
	}()
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return fail("%v", err)
	}
	bin := filepath.Join(dir, ".bin")
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(bin, 0o755); err != nil {
		return fail("%v", err)
	}
	for _, tool := range sandboxTools {
		p, err := exec.LookPath(tool)
		if err != nil {
			return fail("%s is not on PATH: %v", tool, err)
		}
		if p, err = filepath.Abs(p); err != nil {
			return fail("%v", err)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			return fail("%v", err)
		}
	}
	if err := copyTree(fsys, work); err != nil {
		return fail("copying the tree: %v", err)
	}
	cmdEnv := []string{"PATH=" + bin, "CI=true", "GITHUB_ACTIONS=true"}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmdEnv = append(cmdEnv, k+"="+env[k])
	}

	// make runs Make -n in the copy and returns what it printed, or a
	// problem.
	mk := func(label string, args ...string) (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), dryRunTimeout)
		defer cancel()
		args = append([]string{"-n", "--no-print-directory", "--warn-undefined-variables", "-f", "Makefile"}, args...)
		cmd := exec.CommandContext(ctx, makeBin, args...)
		cmd.Dir = work
		cmd.Env = cmdEnv
		cmd.WaitDelay = 5 * time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return stdout.String(), fmt.Sprintf("%s: GNU Make's dry-run%s did not finish within %s", what, label, dryRunTimeout)
		case runErr != nil:
			return stdout.String(), fmt.Sprintf("%s: GNU Make's dry-run%s failed (%v): %s", what, label, runErr, strings.TrimSpace(stderr.String()))
		case stderr.Len() > 0:
			return stdout.String(), fmt.Sprintf("%s: GNU Make's dry-run%s wrote to stderr: %s", what, label, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), ""
	}

	absent, problem := wildcardPaths(string(src), work, dir, mk)
	if problem != "" {
		return "", []string{problem}
	}
	if len(absent) > maxPresencePaths {
		return fail("the Makefile's $(wildcard) calls name %d paths the checkout lacks (%s); the guard dry-runs every presence combination of at most %d, so it cannot cover them all", len(absent), strings.Join(absent, ", "), maxPresencePaths)
	}
	// Every combination of the absent paths, the empty one (the tree as it
	// is) first: CI's real state between steps can be any of them (sqlc
	// installed but an optional marker absent), and each may select its own
	// recipe. Identical texts are kept once.
	var texts []string
	seenText := map[string]bool{}
	var created []string // directories the combinations created, deepest last
	for mask := 0; mask < 1<<len(absent); mask++ {
		var present []string
		for k, p := range absent {
			if mask&(1<<k) != 0 {
				present = append(present, p)
			}
		}
		ok, err := setPresence(absent, present, &created)
		if err != nil {
			return fail("%v", err)
		}
		if !ok {
			continue // a state no checkout can be in (a path absent under one present)
		}
		label := ""
		if len(present) > 0 {
			label = " with " + strings.Join(present, ", ") + " present"
		}
		out, problem := mk(label, targets...)
		if problem != "" {
			problems = append(problems, problem)
		}
		if !seenText[out] {
			seenText[out] = true
			texts = append(texts, out)
		}
	}
	text = strings.Join(texts, "\n")
	cmds, problem := shellCommands(text)
	if problem != "" {
		problems = append(problems, fmt.Sprintf("%s: the dry-run text: %s", what, problem))
	}
	for _, c := range cmds {
		if runsBareMake(c.text) {
			problems = append(problems, fmt.Sprintf("%s: dry-run line %d runs a bare `make` (%s); recursion must use $(MAKE), which the dry-run follows", what, c.line, strings.TrimSpace(c.text)))
		}
	}
	return text, problems
}

// wildcardMarker prefixes each wildcard argument the expansion pass prints.
const wildcardMarker = "REPOCHECK_WILDCARD:"

// maxPresencePaths bounds the presence enumeration: dryRun runs Make once for
// every combination of the paths a $(wildcard) names that the checkout lacks,
// 2^n runs for n paths, so at most 2^6 = 64 runs a step. A Makefile naming
// more such paths fails closed with a message naming them, never sampled.
const maxPresencePaths = 6

// setPresence makes exactly the paths of present exist (each an empty
// executable file, deepest first, so a path that is another's directory is
// that directory) and the rest of absent not exist, first removing what an
// earlier combination created (created holds the top-most path each creation
// added). It reports false for a combination no checkout can be in: an
// absent path that exists because a present path lies under it.
func setPresence(absent, present []string, created *[]string) (bool, error) {
	for _, p := range *created {
		if err := os.RemoveAll(p); err != nil {
			return false, err
		}
	}
	*created = nil
	order := append([]string(nil), present...)
	sort.Slice(order, func(a, b int) bool { return len(order[a]) > len(order[b]) })
	for _, p := range order {
		if _, err := os.Lstat(p); err == nil {
			continue // already there, as the directory of a deeper present path
		}
		top := p
		for d := filepath.Dir(p); ; d = filepath.Dir(d) {
			if _, err := os.Lstat(d); err == nil {
				break
			}
			top = d
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return false, err
		}
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			return false, err
		}
		*created = append(*created, top)
	}
	want := map[string]bool{}
	for _, p := range present {
		want[p] = true
	}
	for _, p := range absent {
		if _, err := os.Lstat(p); err == nil && !want[p] {
			return false, nil
		}
	}
	return true, nil
}

// wildcardPaths asks Make (through mk, in the copy at work) what each
// $(wildcard ...) of the Makefile names, and returns the paths the copy lacks,
// which an earlier step may create. A path outside work, or a pattern that
// matches nothing in the copy, cannot be reproduced and is a problem.
func wildcardPaths(makefile, work, dir string, mk func(string, ...string) (string, string)) (absent []string, problem string) {
	args := wildcardArgs(makefile)
	if len(args) == 0 {
		return nil, ""
	}
	var probe strings.Builder
	for _, a := range args {
		fmt.Fprintf(&probe, "$(info %s%s)\n", wildcardMarker, a)
	}
	probe.WriteString("repocheck-wildcards: ; @:\n")
	probeFile := filepath.Join(dir, "wildcards.mk")
	if err := os.WriteFile(probeFile, []byte(probe.String()), 0o644); err != nil {
		return nil, err.Error()
	}
	out, problem := mk(" (expanding $(wildcard) arguments)", "-f", probeFile, "repocheck-wildcards")
	if problem != "" {
		return nil, problem
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, wildcardMarker)
		if !ok {
			continue
		}
		for _, w := range strings.Fields(rest) {
			p := w
			if !filepath.IsAbs(p) {
				p = filepath.Join(work, p)
			}
			p = filepath.Clean(p)
			if !strings.HasPrefix(p, work+string(filepath.Separator)) {
				return nil, fmt.Sprintf("the Makefile's $(wildcard %s) looks outside the checkout; the guard cannot reproduce what CI's runner has there", w)
			}
			if strings.ContainsAny(w, "*?[") {
				if m, _ := filepath.Glob(p); len(m) == 0 {
					return nil, fmt.Sprintf("the Makefile's $(wildcard %s) matches no tracked file; the guard cannot reproduce what an earlier step may create", w)
				}
				continue
			}
			if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) && !seen[p] {
				seen[p] = true
				absent = append(absent, p)
			}
		}
	}
	sort.Strings(absent)
	return absent, ""
}

// wildcardArgs is the argument text of every $(wildcard ...) or
// ${wildcard ...} in the Makefile, in order.
func wildcardArgs(makefile string) []string {
	var out []string
	for _, open := range []string{"$(wildcard ", "${wildcard "} {
		for i := 0; ; {
			k := strings.Index(makefile[i:], open)
			if k < 0 {
				break
			}
			start := i + k
			end := matchClose(makefile, start+1)
			if end < 0 {
				break
			}
			out = append(out, strings.TrimSpace(makefile[start+len(open):end]))
			i = end
		}
	}
	return out
}

// copyTree writes every file of fsys under dst, keeping its permission bits
// (a file with none recorded is written 0644).
func copyTree(fsys fs.FS, dst string) error {
	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, b, mode)
	})
}

// unreproducible are Make constructs whose answer depends on where a variable
// came from or whether the runner defines it, which the guard cannot
// reproduce from the step's declared env; each fails closed.
var unreproducible = []string{"$(origin ", "${origin ", "$(flavor ", "${flavor ", "$(value ", "${value "}

// continues reports whether a physical Makefile line ends in an unescaped
// backslash, which Make joins to the next line. (Make's rule, used only for
// the Makefile's own directives; shell text is split by shellCommands.)
func continues(l string) bool {
	n := 0
	for n < len(l) && l[len(l)-1-n] == '\\' {
		n++
	}
	return n%2 == 1
}

// makeLines returns the Makefile's logical lines with the 1-based number of
// each one's first physical line: Make joins a line ending in a backslash with
// the next (outside a recipe, too), so a directive wrapped over lines
// (`-include \` / `ci.mk`) is read whole.
func makeLines(makefileText string) (lines []string, numbers []int) {
	var cur strings.Builder
	first := 0
	for i, l := range strings.Split(makefileText, "\n") {
		if first == 0 {
			first = i + 1
		}
		if continues(l) {
			cur.WriteString(l[:len(l)-1] + " ")
			continue
		}
		cur.WriteString(l)
		lines = append(lines, cur.String())
		numbers = append(numbers, first)
		cur.Reset()
		first = 0
	}
	if first != 0 {
		lines = append(lines, cur.String())
		numbers = append(numbers, first)
	}
	return lines, numbers
}

// checkMakeInputs refuses an ifdef/ifndef directive or an unreproducible
// function in the Makefile: the dry-run cannot know whether CI's runner
// defines the variable, so it could print a recipe CI never runs.
func checkMakeInputs(makefileText string) []string {
	var out []string
	lines, numbers := makeLines(makefileText)
	for k, line := range lines {
		no := numbers[k]
		if !strings.HasPrefix(line, "\t") {
			if f := strings.Fields(line); len(f) > 0 && (f[0] == "ifdef" || f[0] == "ifndef") {
				out = append(out, fmt.Sprintf("Makefile:%d %q depends on whether CI's runner defines a variable, which the guard's dry-run cannot reproduce; compare its value with ifeq instead", no, strings.TrimSpace(line)))
			}
		}
		for _, u := range unreproducible {
			if strings.Contains(line, u) {
				out = append(out, fmt.Sprintf("Makefile:%d uses %s...), whose answer the guard's dry-run cannot reproduce", no, strings.TrimSpace(u)))
			}
		}
	}
	return out
}

// allowedInclude is the one include directive the Makefile may hold.
const allowedInclude = "-include .env"

// checkIncludes keeps the Makefile's includes a closed set, so no recipe can
// live in a file the dry-run does not see: a directive line (one not starting
// with a tab) whose first word is include, -include or sinclude is a
// violation unless it is exactly allowedInclude, and any $(eval anywhere is
// one (it can include, or define rules from text). Known limit: the dry-run
// copies only the checkout's tracked files, so a recipe in an untracked local
// .env is invisible to it; CI's checkout has no .env.
func checkIncludes(makefileText string) []string {
	var out []string
	lines, numbers := makeLines(makefileText)
	for k, line := range lines {
		no := numbers[k]
		if strings.Contains(line, "$(eval") || strings.Contains(line, "${eval") {
			out = append(out, fmt.Sprintf("Makefile:%d uses $(eval, which can define rules the guard cannot see", no))
		}
		if strings.HasPrefix(line, "\t") {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "include", "-include", "sinclude":
			if strings.Join(f, " ") != allowedInclude {
				out = append(out, fmt.Sprintf("Makefile:%d %q: the only include allowed is %q, so no recipe hides in a file the dry-run does not see", no, strings.Join(f, " "), allowedInclude))
			}
		}
	}
	return out
}

// shellFiles is every `*.sh` file in the tree, wherever it lives and whether
// or not a CI recipe names it, as slash-separated paths, sorted. No directory
// is pruned by its name (vendor, third_party, node_modules, .local are all
// walked): the guard runs over the checkout's tracked files (trackedTree), so
// the tree holds only what git tracks, and every script in it is scanned.
func shellFiles(fsys fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if path.Ext(p) == ".sh" {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// trackedTree is the checkout at root as git tracks it: every file of
// `git ls-files` with its content and mode, so the guard sees what CI's
// checkout holds and nothing a developer's tree adds (.git, untracked tool
// state). A tracked file deleted from the working tree is left out, as a
// checkout of the working tree would leave it out.
func trackedTree(root string) (fstest.MapFS, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dryRunTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "-z")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %v: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	m := fstest.MapFS{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is tracked but is not a regular file (%s); the guard cannot copy it", p, info.Mode().Type())
		}
		b, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		m[p] = &fstest.MapFile{Data: b, Mode: info.Mode().Perm()}
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("git ls-files in %s listed no file", root)
	}
	return m, nil
}
