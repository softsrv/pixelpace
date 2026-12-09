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
	for i, line := range strings.Split(text, "\n") {
		if runsBareMake(line) {
			problems = append(problems, fmt.Sprintf("%s: dry-run line %d runs a bare `make` (%s); recursion must use $(MAKE), which the dry-run follows", what, i+1, strings.TrimSpace(line)))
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

// skipDirs is the closed set of directories shellFiles does not enter, and
// the only skip: vendored or third-party code, git's own store and the
// repo-local tool state. The fetch scan reuses this same walk. A gitignored
// folder such as tmp/ is walked, so a stray script there fails the guard on
// a developer's checkout; CI and the runner check out clean trees.
var skipDirs = set(".git", "node_modules", "vendor", "third_party", ".local")

// shellFiles is every `*.sh` file in the tree, wherever it lives and whether
// or not a CI recipe names it, as slash-separated paths, sorted.
func shellFiles(fsys fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && skipDirs[d.Name()] {
				return fs.SkipDir
			}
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
