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
// run. Only the Makefile is copied into a fresh directory, and Make runs with
// an environment holding nothing but a PATH of sandboxTools, so neither the
// caller's MAKEFLAGS, GOFLAGS or SQLC_* settings nor any other file of the
// tree can change the answer. Make is called by its absolute path, so
// $(MAKE) expands to that path and Make follows the recursion under -n; a
// bare `make` at command position is not followed and is a problem. A
// non-zero exit, any stderr output or a timeout is a problem naming the
// targets. (A `+`-prefixed recipe line runs even under -n; in the sandbox it
// finds none of the tools a real recipe needs, so it fails the same way.)
func dryRun(fsys fs.FS, targets []string) (text string, problems []string) {
	what := "make " + strings.Join(targets, " ")
	fail := func(format string, a ...any) (string, []string) {
		return "", []string{fmt.Sprintf("%s: the dry-run could not run: %s", what, fmt.Sprintf(format, a...))}
	}
	src, err := fs.ReadFile(fsys, "Makefile")
	if err != nil {
		return fail("%v", err)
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
	bin := filepath.Join(dir, ".bin")
	work := filepath.Join(dir, "work")
	for _, d := range []string{bin, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return fail("%v", err)
		}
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
	if err := os.WriteFile(filepath.Join(work, "Makefile"), src, 0o644); err != nil {
		return fail("%v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), dryRunTimeout)
	defer cancel()
	args := append([]string{"-n", "--no-print-directory", "-f", "Makefile"}, targets...)
	cmd := exec.CommandContext(ctx, makeBin, args...)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + bin}
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		problems = append(problems, fmt.Sprintf("%s: GNU Make's dry-run did not finish within %s", what, dryRunTimeout))
	case runErr != nil:
		problems = append(problems, fmt.Sprintf("%s: GNU Make's dry-run failed (%v): %s", what, runErr, strings.TrimSpace(stderr.String())))
	case stderr.Len() > 0:
		problems = append(problems, fmt.Sprintf("%s: GNU Make's dry-run wrote to stderr: %s", what, strings.TrimSpace(stderr.String())))
	}
	text = stdout.String()
	lines, numbers := codeLines(text)
	for k, line := range lines {
		if runsBareMake(line) {
			problems = append(problems, fmt.Sprintf("%s: dry-run line %d runs a bare `make` (%s); recursion must use $(MAKE), which the dry-run follows", what, numbers[k], strings.TrimSpace(line)))
		}
	}
	return text, problems
}

// allowedInclude is the one include directive the Makefile may hold.
const allowedInclude = "-include .env"

// checkIncludes keeps the Makefile's includes a closed set, so no recipe can
// live in a file the dry-run does not see: a directive line (one not starting
// with a tab) whose first word is include, -include or sinclude is a
// violation unless it is exactly allowedInclude, and any $(eval anywhere is
// one (it can include, or define rules from text). Known limit: the dry-run
// sandbox holds only the Makefile, so a recipe in an untracked local .env is
// invisible to it; CI's checkout has no .env.
func checkIncludes(makefileText string) []string {
	var out []string
	for i, line := range strings.Split(makefileText, "\n") {
		if strings.Contains(line, "$(eval") || strings.Contains(line, "${eval") {
			out = append(out, fmt.Sprintf("Makefile:%d uses $(eval, which can define rules the guard cannot see", i+1))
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
			if strings.TrimSpace(line) != allowedInclude {
				out = append(out, fmt.Sprintf("Makefile:%d %q: the only include allowed is %q, so no recipe hides in a file the dry-run does not see", i+1, strings.TrimSpace(line), allowedInclude))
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
