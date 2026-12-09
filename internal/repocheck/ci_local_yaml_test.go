package repocheck

import (
	"fmt"
	"regexp"
	"strings"
)

// A minimal parser for the YAML subset a GitHub workflow uses: block mappings,
// block lists, plain scalars and block scalars (| and >). Anything outside the
// subset is an error, never silently skipped, so the guard cannot be blinded by
// syntax it does not understand.

type yNode struct {
	text   string // a scalar's text (a block scalar's lines joined by \n)
	block  bool   // a | or > scalar
	flow   bool   // a flow collection ({...} or [...]), kept as its source text
	null   bool   // no value, ~ or null (a quoted "" is an empty string, not null)
	isMap  bool
	isList bool
	keys   []string
	m      map[string]*yNode
	items  []*yNode
	line   int
}

var (
	yKeyRe   = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]*)[ \t]*:(?:[ \t]+(.*))?$`)
	yBlockRe = regexp.MustCompile(`^[|>][+-]?[0-9]?[+-]?$`)
)

type yLine struct {
	no, indent int
	text, raw  string
	skip       bool // blank or comment
}

type yParser struct {
	lines []yLine
	pos   int
}

func parseYAML(src string) (*yNode, error) {
	var lines []yLine
	for i, raw := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimLeft(raw, " ")
		text := strings.TrimRight(trimmed, " \t")
		if strings.HasPrefix(trimmed, "\t") && text != "" {
			return nil, fmt.Errorf("line %d: a tab in the indentation", i+1)
		}
		lines = append(lines, yLine{no: i + 1, indent: len(raw) - len(trimmed), text: text, raw: raw,
			skip: text == "" || strings.HasPrefix(text, "#")})
	}
	p := &yParser{lines: lines}
	root, err := p.block()
	if err != nil {
		return nil, err
	}
	if l, ok := p.peek(); ok {
		return nil, fmt.Errorf("line %d: unexpected content %q", l.no, l.text)
	}
	return root, nil
}

func (p *yParser) peek() (yLine, bool) {
	for p.pos < len(p.lines) && p.lines[p.pos].skip {
		p.pos++
	}
	if p.pos >= len(p.lines) {
		return yLine{}, false
	}
	return p.lines[p.pos], true
}

func isDash(t string) bool { return t == "-" || strings.HasPrefix(t, "- ") }

func stripComment(s string) string {
	if strings.ContainsAny(s, `"'`) {
		return s
	}
	if i := strings.Index(s, " #"); i >= 0 {
		return strings.TrimRight(s[:i], " \t")
	}
	return s
}

func (p *yParser) block() (*yNode, error) {
	l, ok := p.peek()
	if !ok {
		return &yNode{}, nil
	}
	if isDash(l.text) {
		return p.list(l.indent)
	}
	return p.mapping(l.indent)
}

func (p *yParser) mapping(indent int) (*yNode, error) {
	n := &yNode{isMap: true, m: map[string]*yNode{}}
	for {
		l, ok := p.peek()
		if !ok || l.indent < indent {
			return n, nil
		}
		if l.indent > indent {
			return nil, fmt.Errorf("line %d: unexpected indentation", l.no)
		}
		if isDash(l.text) {
			return n, nil
		}
		mt := yKeyRe.FindStringSubmatch(l.text)
		if mt == nil {
			return nil, fmt.Errorf("line %d: not a key: %q", l.no, l.text)
		}
		if n.line == 0 {
			n.line = l.no
		}
		p.pos++
		if _, dup := n.m[mt[1]]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", l.no, mt[1])
		}
		v, err := p.value(indent, mt[2], l.no)
		if err != nil {
			return nil, err
		}
		n.keys = append(n.keys, mt[1])
		n.m[mt[1]] = v
	}
}

func (p *yParser) value(indent int, rest string, no int) (*yNode, error) {
	rest = stripComment(rest)
	switch {
	case rest == "":
		if l, ok := p.peek(); ok && (l.indent > indent || (l.indent == indent && isDash(l.text))) {
			return p.block()
		}
		return &yNode{null: true, line: no}, nil
	case yBlockRe.MatchString(rest):
		var body []string
		for p.pos < len(p.lines) {
			l := p.lines[p.pos]
			if l.text != "" && l.indent <= indent {
				break
			}
			body = append(body, strings.TrimSpace(l.raw))
			p.pos++
		}
		for len(body) > 0 && body[len(body)-1] == "" {
			body = body[:len(body)-1]
		}
		return &yNode{text: strings.Join(body, "\n"), block: true, line: no}, nil
	}
	return scalar(rest, no)
}

// scalar decodes an inline value the way YAML reads it: a quoted scalar is
// unquoted (so `""` is empty, not two quote characters), a plain null is
// empty, and a flow collection ({...} or [...]) is marked as one, never taken
// for text the guard would trust.
func scalar(rest string, no int) (*yNode, error) {
	switch {
	case rest == "~" || rest == "null" || rest == "Null" || rest == "NULL":
		return &yNode{null: true, line: no}, nil
	case strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "["):
		return &yNode{text: rest, flow: true, line: no}, nil
	case strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, "'"):
		text, err := yUnquote(rest)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", no, err)
		}
		return &yNode{text: text, line: no}, nil
	}
	return &yNode{text: rest, line: no}, nil
}

// yUnquote reads one quoted YAML scalar and refuses anything but a comment after it.
func yUnquote(s string) (string, error) {
	q := s[0]
	var b strings.Builder
	i := 1
	for ; i < len(s); i++ {
		c := s[i]
		if q == '\'' && c == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			break
		}
		if q == '"' && c == '\\' {
			if i+1 >= len(s) {
				return "", fmt.Errorf("unterminated quoted scalar %s", s)
			}
			i++
			switch s[i] {
			case '"', '\\', '/':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case '0':
				b.WriteByte(0)
			default:
				return "", fmt.Errorf("unsupported escape \\%c in %s", s[i], s)
			}
			continue
		}
		if q == '"' && c == '"' {
			break
		}
		b.WriteByte(c)
	}
	if i >= len(s) {
		return "", fmt.Errorf("unterminated quoted scalar %s", s)
	}
	if tail := strings.TrimLeft(s[i+1:], " \t"); tail != "" && (!strings.HasPrefix(tail, "#") || len(tail) >= len(s[i+1:])) {
		return "", fmt.Errorf("content after a quoted scalar: %s", s)
	}
	return b.String(), nil
}

func (p *yParser) list(indent int) (*yNode, error) {
	n := &yNode{isList: true}
	for {
		l, ok := p.peek()
		if !ok || l.indent < indent {
			return n, nil
		}
		if l.indent > indent {
			return nil, fmt.Errorf("line %d: unexpected indentation", l.no)
		}
		if !isDash(l.text) {
			return n, nil
		}
		content := strings.TrimLeft(l.text[1:], " ")
		off := l.indent + 1 + (len(l.text) - 1 - len(content))
		var child *yNode
		var err error
		switch {
		case content == "":
			p.pos++
			if next, ok := p.peek(); ok && next.indent > indent {
				child, err = p.block()
			} else {
				child = &yNode{null: true, line: l.no}
			}
		case yKeyRe.MatchString(stripComment(content)):
			p.lines[p.pos] = yLine{no: l.no, indent: off, text: content, raw: l.raw}
			child, err = p.mapping(off)
		default:
			p.pos++
			child, err = scalar(stripComment(content), l.no)
		}
		if err != nil {
			return nil, err
		}
		n.items = append(n.items, child)
	}
}

func (n *yNode) child(key string) *yNode {
	if n == nil || !n.isMap {
		return nil
	}
	return n.m[key]
}

// isNull: a key with no value (or ~ / null), which YAML reads as null, unlike
// a quoted empty string.
func isNull(n *yNode) bool { return n != nil && n.null }

// ---- the workflow's job, as the guard sees it ----

type step struct {
	index    int
	keys     []string
	name     string
	uses     string
	run      string
	runBlock bool
	env      map[string]string
}

type job struct {
	keys     []string
	services []string
	steps    []step
}

func parseWorkflow(src, jobID string) (*job, error) {
	root, err := parseYAML(src)
	if err != nil {
		return nil, err
	}
	jobs := root.child("jobs")
	if jobs == nil || !jobs.isMap {
		return nil, fmt.Errorf("no jobs mapping")
	}
	jn := jobs.child(jobID)
	if jn == nil || !jn.isMap {
		return nil, fmt.Errorf("no job %q", jobID)
	}
	j := &job{keys: jn.keys}
	if sv := jn.child("services"); sv != nil && !isNull(sv) {
		if !sv.isMap {
			return nil, fmt.Errorf("line %d: job %q services is not a block mapping (the guard reads no flow or scalar form)", sv.line, jobID)
		}
		j.services = sv.keys
	}
	stepsNode := jn.child("steps")
	if stepsNode == nil || !stepsNode.isList {
		return nil, fmt.Errorf("job %q has no steps list", jobID)
	}
	for i, it := range stepsNode.items {
		if !it.isMap {
			return nil, fmt.Errorf("step %d is not a mapping", i+1)
		}
		s := step{index: i + 1, keys: it.keys, env: map[string]string{}}
		if v := it.child("name"); v != nil {
			s.name = v.text
		}
		if v := it.child("uses"); v != nil {
			s.uses = v.text
		}
		if v := it.child("run"); v != nil {
			s.run, s.runBlock = v.text, v.block
		}
		if e := it.child("env"); e != nil && !isNull(e) {
			if !e.isMap {
				return nil, fmt.Errorf("line %d: step %d env is not a block mapping (the guard reads no flow or scalar form)", e.line, i+1)
			}
			for _, k := range e.keys {
				v := e.m[k]
				if v.isMap || v.isList || v.flow {
					return nil, fmt.Errorf("line %d: step %d env %s is not a scalar", v.line, i+1, k)
				}
				s.env[k] = v.text
			}
		}
		j.steps = append(j.steps, s)
	}
	return j, nil
}
