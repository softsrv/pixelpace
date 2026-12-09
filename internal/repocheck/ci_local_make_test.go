package repocheck

import (
	"regexp"
	"strings"
)

// A reader for the parts of a Makefile the guard needs: which targets exist,
// their prerequisites and recipes, and the variable assignments.

type makeTarget struct {
	deps   []string
	recipe []string // logical lines: continuations joined, the @-+ prefix removed
}

type makefile struct {
	targets map[string]*makeTarget
	vars    map[string]string
}

var (
	makeVarRe    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)[ \t]*(:{1,3}=|\?=|\+=|=)[ \t]*(.*)$`)
	makeTargetRe = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_. -]*?)[ \t]*:(?:[ \t]*([^=].*))?$`)
)

func parseMakefile(src string) *makefile {
	mk := &makefile{targets: map[string]*makeTarget{}, vars: map[string]string{}}
	var logical []string
	var pending string
	for _, phys := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		if pending != "" {
			phys = pending + " " + strings.TrimSpace(phys)
			pending = ""
		}
		if strings.HasSuffix(phys, "\\") {
			pending = strings.TrimRight(strings.TrimSuffix(phys, "\\"), " \t")
			continue
		}
		logical = append(logical, phys)
	}
	if pending != "" {
		logical = append(logical, pending)
	}
	var current []*makeTarget
	for _, line := range logical {
		switch {
		case strings.HasPrefix(line, "\t"):
			cmd := strings.TrimLeft(line, "\t @-+")
			if cmd == "" || strings.HasPrefix(cmd, "#") {
				continue
			}
			for _, t := range current {
				t.recipe = append(t.recipe, cmd)
			}
			continue
		case strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#"):
			continue
		}
		current = nil
		if m := makeVarRe.FindStringSubmatch(line); m != nil {
			name, op, val := m[1], m[2], strings.TrimSpace(m[3])
			switch op {
			case "?=":
				if _, set := mk.vars[name]; !set {
					mk.vars[name] = val
				}
			case "+=":
				mk.vars[name] = strings.TrimSpace(mk.vars[name] + " " + val)
			default:
				mk.vars[name] = val
			}
			continue
		}
		names, deps, ok := ruleLine(line, mk.vars)
		if !ok {
			continue
		}
		for _, name := range names {
			if strings.HasPrefix(name, ".") || strings.ContainsAny(name, "%$") {
				continue
			}
			t := mk.targets[name]
			if t == nil {
				t = &makeTarget{}
				mk.targets[name] = t
			}
			t.deps = append(t.deps, deps...)
			current = append(current, t)
		}
	}
	return mk
}

// ruleLine reads a rule line `targets: prerequisites`. GNU Make expands both
// sides when it reads the line, with the variables assigned above it, so a
// target or prerequisite named through a variable is the target Make runs.
// A word only known at run time (a $(shell ...) or $(wildcard ...) result)
// names no target the guard can follow and is dropped.
func ruleLine(line string, vars map[string]string) (names, deps []string, ok bool) {
	head, tail := line, ""
	if strings.Contains(line, "$") {
		// Split at the first ':' outside a $(...) reference, then expand.
		colon := ruleColon(line)
		if colon < 0 {
			return nil, nil, false
		}
		head, tail = line[:colon], line[colon:]
		head = expandMake(head, vars).text
		tail = expandMake(tail, vars).text
	}
	m := makeTargetRe.FindStringSubmatch(head + tail)
	if m == nil {
		return nil, nil, false
	}
	return knownWords(m[1]), knownWords(m[2]), true
}

// ruleColon returns the index of the first ':' in line that is not inside a
// $(...) or ${...} reference, or -1.
func ruleColon(line string) int {
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '$' && i+1 < len(line) && (line[i+1] == '(' || line[i+1] == '{'):
			end := matchClose(line, i+1)
			if end < 0 {
				return -1
			}
			i = end
		case line[i] == '$':
			i++
		case line[i] == ':':
			return i
		}
	}
	return -1
}

// knownWords splits s into words, dropping any only known at run time.
func knownWords(s string) []string {
	var out []string
	for _, w := range strings.Fields(s) {
		if !strings.Contains(w, dyn) {
			out = append(out, w)
		}
	}
	return out
}
