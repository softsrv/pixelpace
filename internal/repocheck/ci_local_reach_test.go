package repocheck

import (
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

// What a CI step reaches: the Makefile targets it runs (through prerequisites
// and $(MAKE) calls) and the scripts those recipes and scripts name. Claims
// 4.2 and 4.3 scan exactly this closure; 4.5 finds the integration step in it.

// reach is the closure of one or more make targets.
type reach struct {
	targets []string          // sorted
	scripts map[string]string // path -> text, for every script reached
}

var scriptRefRe = regexp.MustCompile(`[A-Za-z0-9_./-]+\.sh\b`)

// isCommentLine reports a shell or Makefile comment line.
func isCommentLine(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "#") }

// codeLines returns the lines of a script that are not comments, with their
// 1-based numbers.
func codeLines(src string) (lines []string, numbers []int) {
	for i, l := range strings.Split(src, "\n") {
		if !isCommentLine(l) {
			lines = append(lines, l)
			numbers = append(numbers, i+1)
		}
	}
	return lines, numbers
}

// resolveScript finds the file a `*.sh` reference in `from` names: relative to
// the repository root, with a leading slash dropped (the tail of a
// $(dirname ...)/x.sh expression), or beside the referring script.
func resolveScript(fsys fs.FS, from, ref string) (string, bool) {
	cands := []string{path.Clean(ref), path.Clean(strings.TrimLeft(ref, "/"))}
	if from != "" {
		cands = append(cands, path.Join(path.Dir(from), path.Base(ref)))
	}
	for _, c := range cands {
		if !fs.ValidPath(c) {
			continue
		}
		if st, err := fs.Stat(fsys, c); err == nil && !st.IsDir() {
			return c, true
		}
	}
	return "", false
}

// makeCallRe finds the words after $(MAKE) or make in a recipe line.
var makeCallRe = regexp.MustCompile(`(?:\$\(MAKE\)|\bmake)((?:[ \t]+[^ \t;&|)]+)*)`)

// closure walks the make targets from `roots`: prerequisites, targets called
// by `$(MAKE) t` or `make t` inside a recipe, and every script a reached
// recipe or reached script names (sourced scripts included).
func closure(fsys fs.FS, mk *makefile, roots []string) reach {
	r := reach{scripts: map[string]string{}}
	seen := map[string]bool{}
	var scriptQueue []string
	var walkTarget func(name string)
	walkTarget = func(name string) {
		if seen[name] {
			return
		}
		t, ok := mk.targets[name]
		if !ok {
			return
		}
		seen[name] = true
		r.targets = append(r.targets, name)
		for _, d := range t.deps {
			walkTarget(d)
		}
		for _, line := range t.recipe {
			line = expandMake(line, mk.vars).text
			for _, m := range makeCallRe.FindAllStringSubmatch(line, -1) {
				for _, w := range strings.Fields(m[1]) {
					if _, isTarget := mk.targets[w]; isTarget {
						walkTarget(w)
					}
				}
			}
			for _, ref := range scriptRefRe.FindAllString(line, -1) {
				if p, ok := resolveScript(fsys, "", ref); ok {
					scriptQueue = append(scriptQueue, p)
				}
			}
		}
	}
	for _, name := range roots {
		walkTarget(name)
	}
	for len(scriptQueue) > 0 {
		p := scriptQueue[0]
		scriptQueue = scriptQueue[1:]
		if _, done := r.scripts[p]; done {
			continue
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			continue
		}
		r.scripts[p] = string(b)
		code, _ := codeLines(string(b))
		for _, l := range code {
			for _, ref := range scriptRefRe.FindAllString(l, -1) {
				if q, ok := resolveScript(fsys, p, ref); ok {
					scriptQueue = append(scriptQueue, q)
				}
			}
		}
	}
	sort.Strings(r.targets)
	return r
}

func (r reach) scriptPaths() []string {
	var out []string
	for p := range r.scripts {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (r reach) hasScript(p string) bool { _, ok := r.scripts[p]; return ok }
