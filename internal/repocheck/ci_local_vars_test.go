package repocheck

import (
	"regexp"
	"strings"
)

// dyn stands for a value only known when the recipe or script runs (a
// $(shell ...) result, a make function, an automatic variable, a shell
// parameter with a default). It is never a version.
const dyn = "\x00"

// expansion is a string with its Make variables expanded.
type expansion struct {
	text       string
	unresolved []string // names a $(NAME) referred to that no assignment defines
}

var makeFuncs = set("shell", "wildcard", "if", "or", "and", "foreach", "subst", "patsubst", "strip",
	"findstring", "filter", "filter-out", "sort", "word", "words", "firstword", "lastword", "dir",
	"notdir", "basename", "suffix", "addprefix", "addsuffix", "join", "realpath", "abspath", "call",
	"eval", "value", "origin", "flavor", "error", "warning", "info", "file")

var makeDynamicVars = set("CURDIR", "MAKEFLAGS", "MAKECMDGOALS", "MAKEFILE_LIST", "MAKELEVEL", "MFLAGS", ".SHELLSTATUS")

var substRefRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+):([^=]*)=(.*)$`)

// expandMake expands $(NAME), ${NAME}, $(NAME:a%=b%), $$ and single-letter
// references in s with the Makefile's own assignments. A name defined by a
// $(shell ...) (or built from one) expands to dyn; a name defined nowhere is
// reported in unresolved and expands to nothing.
func expandMake(s string, vars map[string]string) expansion {
	var e expansion
	e.text = expandMakeDepth(s, vars, 0, &e.unresolved)
	return e
}

func expandMakeDepth(s string, vars map[string]string, depth int, unres *[]string) string {
	if depth > 16 {
		*unres = append(*unres, "(recursive definition)")
		return dyn
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		n := s[i+1]
		switch {
		case n == '$':
			b.WriteByte('$')
			i++
		case n == '(' || n == '{':
			end := matchClose(s, i+1)
			if end < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			b.WriteString(expandRef(s[i+2:end], vars, depth, unres))
			i = end
		case strings.IndexByte("@<^?*%+|", n) >= 0:
			b.WriteString(dyn)
			i++
		default:
			b.WriteString(expandRef(string(n), vars, depth, unres))
			i++
		}
	}
	return b.String()
}

// matchClose returns the index of the bracket closing the one at s[open].
func matchClose(s string, open int) int {
	o, c := s[open], byte(')')
	if o == '{' {
		c = '}'
	}
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case o:
			depth++
		case c:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func expandRef(inner string, vars map[string]string, depth int, unres *[]string) string {
	if fn, _, ok := strings.Cut(inner, " "); ok && makeFuncs[fn] {
		return dyn
	}
	if inner == "MAKE" {
		return "make"
	}
	if makeDynamicVars[inner] {
		return dyn
	}
	if m := substRefRe.FindStringSubmatch(inner); m != nil {
		val := expandRef(m[1], vars, depth, unres)
		if strings.Contains(val, dyn) {
			return dyn
		}
		return substRef(val, m[2], m[3])
	}
	name := expandMakeDepth(inner, vars, depth+1, unres)
	if strings.Contains(name, dyn) {
		return dyn
	}
	v, ok := vars[name]
	if !ok {
		*unres = append(*unres, name)
		return ""
	}
	return expandMakeDepth(v, vars, depth+1, unres)
}

// substRef applies $(VAR:from=to) to each word of val: with a % in from the
// match is a pattern whose stem replaces % in to, otherwise from is a suffix.
func substRef(val, from, to string) string {
	words := strings.Fields(val)
	for i, w := range words {
		if pre, suf, ok := strings.Cut(from, "%"); ok {
			if strings.HasPrefix(w, pre) && strings.HasSuffix(w, suf) && len(w) >= len(pre)+len(suf) {
				stem := w[len(pre) : len(w)-len(suf)]
				words[i] = strings.ReplaceAll(to, "%", stem)
			}
		} else if strings.HasSuffix(w, from) {
			words[i] = strings.TrimSuffix(w, from) + to
		}
	}
	return strings.Join(words, " ")
}
