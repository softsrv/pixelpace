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
		m := makeTargetRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, name := range strings.Fields(m[1]) {
			if strings.HasPrefix(name, ".") || strings.ContainsAny(name, "%$") {
				continue
			}
			t := mk.targets[name]
			if t == nil {
				t = &makeTarget{}
				mk.targets[name] = t
			}
			t.deps = append(t.deps, strings.Fields(m[2])...)
			current = append(current, t)
		}
	}
	return mk
}
