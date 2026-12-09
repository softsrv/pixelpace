package repocheck

import (
	"fmt"
	"regexp"
	"strings"
)

// A reader for the parts of a Makefile the guard needs: which targets exist,
// their prerequisites and recipes, and the variable assignments.

type makeTarget struct {
	deps   []string
	recipe []string
	// unsupported holds each prerequisite word whose value is only known at
	// run time ($(shell ...), $(wildcard ...)): the
	// guard cannot follow it, so a reached rule holding one is a violation.
	unsupported []string // logical lines: continuations joined, the @-+ prefix removed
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
		names, deps, dropped, ok := ruleLine(line, mk.vars)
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
			t.unsupported = append(t.unsupported, dropped...)
			current = append(current, t)
		}
	}
	return mk
}

// ruleLine reads a rule line `targets: prerequisites`. GNU Make expands both
// sides when it reads the line, with the variables assigned above it, so a
// target or prerequisite named through a variable is the target Make runs.
// A prerequisite only known at run time (a $(shell ...) or $(wildcard ...)
// result) names no target the guard can follow: it is returned in dropped so
// a reached rule holding one fails closed.
func ruleLine(line string, vars map[string]string) (names, deps, dropped []string, ok bool) {
	head, tail := line, ""
	if strings.Contains(line, "$") {
		// Split at the first ':' outside a $(...) reference, then expand.
		colon := ruleColon(line)
		if colon < 0 {
			return nil, nil, nil, false
		}
		head, tail = line[:colon], line[colon:]
		head = expandMake(head, vars).text
		tail = expandMake(tail, vars).text
	}
	m := makeTargetRe.FindStringSubmatch(head + tail)
	if m == nil {
		return nil, nil, nil, false
	}
	names, _ = knownWords(m[1])
	deps, dropped = knownWords(m[2])
	return names, deps, dropped, true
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

// knownWords splits s into words; any only known at run time goes to dropped.
func knownWords(s string) (out, dropped []string) {
	for _, w := range strings.Fields(s) {
		if strings.Contains(w, dyn) {
			dropped = append(dropped, strings.ReplaceAll(w, dyn, "$(...)"))
			continue
		}
		out = append(out, w)
	}
	return out, dropped
}

// checkUnsupportedDeps reports each reached target whose prerequisites hold
// a word the guard cannot resolve: it cannot see what Make would run there.
func checkUnsupportedDeps(mk *makefile, r reach) []string {
	var out []string
	for _, name := range r.targets {
		for _, w := range mk.targets[name].unsupported {
			out = append(out, fmt.Sprintf("Makefile: target %s has a prerequisite %s whose value is only known when make runs; the guard cannot follow it", name, w))
		}
	}
	return out
}
