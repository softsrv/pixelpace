package repocheck

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Claim 4.2: which tools a reached recipe or script runs. A tool counts only
// where it is run: as a command word, or as the word a wrapper (command -v,
// timeout, run_bounded, sudo, ...) runs or looks up. The word inside an echo,
// a test (`[ "$X" = docker ]`), a case pattern or a comment is text, not a
// use, and is not flagged.

// Markers delimit the Docker-mode block of a script. They are comment lines.
const (
	dockerBegin = "# repocheck: docker-mode begin"
	dockerEnd   = "# repocheck: docker-mode end"
	markerWord  = "repocheck:"
)

// block is a 1-based, inclusive line range.
type block struct{ from, to int }

// parseDockerBlocks finds the marked Docker-mode blocks of a script, and every
// malformed marker: a nested begin, an end with no begin, a begin never
// closed, or a marker comment that is neither of the two exact forms.
func parseDockerBlocks(src string) (blocks []block, problems []string) {
	open := 0
	for i, l := range strings.Split(src, "\n") {
		no := i + 1
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "#") || !strings.Contains(t, markerWord) {
			continue
		}
		switch {
		case t == dockerBegin && open != 0:
			problems = append(problems, fmt.Sprintf("line %d: a docker-mode block begins inside the one opened at line %d (nested blocks are not allowed)", no, open))
		case t == dockerBegin:
			open = no
		case t == dockerEnd && open == 0:
			problems = append(problems, fmt.Sprintf("line %d: a docker-mode end with no begin", no))
		case t == dockerEnd:
			blocks = append(blocks, block{open, no})
			open = 0
		default:
			problems = append(problems, fmt.Sprintf("line %d: %q is not a docker-mode marker (use exactly %q and %q)", no, t, dockerBegin, dockerEnd))
		}
	}
	if open != 0 {
		problems = append(problems, fmt.Sprintf("line %d: a docker-mode block is never closed", open))
	}
	return blocks, problems
}

func inBlocks(bs []block, line int) bool {
	for _, b := range bs {
		if line >= b.from && line <= b.to {
			return true
		}
	}
	return false
}

// ---- finding a tool used as a command ----

var (
	assignWordRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	casePatternRe = regexp.MustCompile(`^\s*[A-Za-z0-9_*"' |-]+\)(\s|$)`)
	leadWords     = set("if", "then", "else", "elif", "while", "until", "do", "time", "!", "{")
	// wrappers run, or look up, a command given as a later word.
	wrappers = set("command", "which", "type", "exec", "sudo", "env", "nohup", "xargs", "timeout",
		"gtimeout", "run_bounded", "nice", "watch", "setsid", "stdbuf", "strace", "unbuffer")
	shellRunners = set("sh", "bash", "zsh", "dash", "eval")
)

// shellTokens splits one line into statements of words. Quotes group a word
// and are kept in it; ; & | ( ) and backticks outside quotes end a statement.
func shellTokens(line string) [][]string {
	var stmts [][]string
	var cur []string
	var word strings.Builder
	var quote byte
	flushWord := func() {
		if word.Len() > 0 {
			cur = append(cur, word.String())
			word.Reset()
		}
	}
	flushStmt := func() {
		flushWord()
		if len(cur) > 0 {
			stmts = append(stmts, cur)
		}
		cur = nil
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			word.WriteByte(c)
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(line) {
				i++
				word.WriteByte(line[i])
			}
		case c == '\'' || c == '"':
			quote = c
			word.WriteByte(c)
		case c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
		case c == ' ' || c == '\t':
			flushWord()
		case strings.IndexByte(";&|()`<>", c) >= 0:
			flushStmt()
		default:
			word.WriteByte(c)
		}
	}
	flushStmt()
	return stmts
}

func unquote(w string) string {
	return strings.NewReplacer(`"`, "", `'`, "", `\`, "").Replace(w)
}

// subshells lists the text of every $(...) and `...` in line, quoted or not.
func subshells(line string) []string {
	var out []string
	for i := 0; i+1 < len(line); i++ {
		if line[i] == '$' && line[i+1] == '(' {
			if end := matchClose(line, i+1); end > 0 {
				out = append(out, line[i+2:end])
			}
		}
	}
	if parts := strings.Split(line, "`"); len(parts) >= 3 {
		for k := 1; k < len(parts); k += 2 {
			out = append(out, parts[k])
		}
	}
	return out
}

// toolsRun returns each tool of `tools` that the shell line runs.
func toolsRun(line string, tools map[string]bool) []string {
	found := map[string]bool{}
	var scan func(line string, depth int)
	scan = func(line string, depth int) {
		if depth > 4 {
			return
		}
		// A case arm's pattern is text; the command after it on the same
		// line (`docker) pg_isready ;;`) still runs, so only the pattern is
		// dropped.
		if m := casePatternRe.FindString(line); m != "" {
			line = line[len(m):]
		}
		for _, sub := range subshells(line) {
			scan(sub, depth+1)
		}
		for _, st := range shellTokens(line) {
			i := 0
			for i < len(st) && (leadWords[st[i]] || assignWordRe.MatchString(st[i])) {
				i++
			}
			if i >= len(st) {
				continue
			}
			cmd := path.Base(unquote(st[i]))
			if tools[cmd] {
				found[cmd] = true
			}
			if cmd == dockerTool {
				psqlAfterDocker(st[i+1:], tools, found)
			}
			switch {
			case shellRunners[cmd]:
				for _, w := range st[i+1:] {
					if strings.HasPrefix(w, `"`) || strings.HasPrefix(w, `'`) {
						scan(unquote(w), depth+1)
					}
				}
			case wrappers[cmd] || strings.HasPrefix(st[i], `"$`) || strings.HasPrefix(st[i], "$"):
				for _, w := range st[i+1:] {
					w2 := path.Base(w)
					if tools[w2] {
						found[w2] = true
					}
					if w2 == dockerTool {
						// What follows runs inside the container, not on the
						// host: only psql stays refused there.
						psqlAfterDocker(st[i+1:], tools, found)
						break
					}
				}
			}
		}
	}
	scan(line, 0)
	var out []string
	for t := range found {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// runsBareMake reports whether a shell line runs `make` itself at command
// position: first in a statement (after `;`, `&&`, `||`, `|`, `(`, `{`,
// `then`, `do`, `else` or a VAR=value prefix), inside a $(...) or backtick
// substitution, or as the command a wrapper (env, exec, nohup, ...) runs. A
// word `make` anywhere else (an echo hint such as "run 'make sqlc-install'")
// is text. $(MAKE) expands to Make's absolute path, so it never matches.
func runsBareMake(line string) bool {
	var scan func(line string, depth int) bool
	scan = func(line string, depth int) bool {
		if depth > 4 {
			return false
		}
		for _, sub := range subshells(line) {
			if scan(sub, depth+1) {
				return true
			}
		}
		for _, st := range shellTokens(line) {
			i := 0
			for i < len(st) && (leadWords[st[i]] || assignWordRe.MatchString(st[i])) {
				i++
			}
			if i >= len(st) {
				continue
			}
			cmd := unquote(st[i])
			if cmd == "make" {
				return true
			}
			if wrappers[cmd] && !lookups[cmd] {
				for _, w := range st[i+1:] {
					if unquote(w) == "make" {
						return true
					}
				}
			}
		}
		return false
	}
	return scan(line, 0)
}

// lookups are wrappers that only look a command up; they do not run it.
var lookups = set("command", "which", "type")

// shellCommand is one logical command of a shell text: its text, with
// comments removed and backslash-newline continuations joined, and the
// 1-based number of the physical line it starts on.
type shellCommand struct {
	text string
	line int
}

// shellMeta are the bytes that end a shell word; a `#` right after one (or at
// the start of a command) begins a comment.
const shellMeta = " \t\n;&|()<>"

// shellCommands is the one splitter every scan of shell text uses (the
// psql/pg_isready/docker scan, the bare-make check, the fetch scan, and the
// recognition of the integration step), for a script and for what Make's
// dry-run prints alike. It follows the shell's own rules:
//   - a `#` at the start of a word, outside quotes, begins a comment that ends
//     at the physical newline, whatever the comment ends with: a trailing
//     backslash in a comment continues nothing, so the next line is its own
//     command (`echo ready # check\` / `psql -c x` runs psql);
//   - outside quotes, and inside double quotes, a backslash-newline pair is
//     removed, joining the two lines into one word or command; inside single
//     quotes it is literal;
//   - a newline inside quotes stays inside the command, and a newline outside
//     quotes ends it;
//   - the body of a here-document (`<<WORD`, `<<-WORD`, `<<'WORD'`) is read
//     line by line up to its delimiter, each non-blank, non-comment body line
//     returned as its own command, so text a heredoc writes is still scanned
//     and an apostrophe in it never opens a quote. A `<<<` here-string is not
//     a heredoc.
//
// A quote never closed is returned as a problem: the scan cannot know where
// the command ends, and fails closed rather than read the rest as one word.
// Statement separators (; && || |) inside a command are left to shellTokens.
func shellCommands(src string) (cmds []shellCommand, problem string) {
	type heredoc struct {
		delim string
		strip bool
	}
	var (
		cur       strings.Builder
		first     int
		line      = 1
		quote     byte
		quoteLine int
		last      byte = '\n'
		pending   []heredoc
	)
	write := func(c byte) {
		if first == 0 && c != ' ' && c != '\t' {
			first = line
		}
		cur.WriteByte(c)
		last = c
	}
	emit := func() {
		if t := cur.String(); strings.TrimSpace(t) != "" {
			cmds = append(cmds, shellCommand{text: t, line: first})
		}
		cur.Reset()
		first = 0
		last = '\n'
	}
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case quote == '\'':
			write(c)
			if c == '\'' {
				quote = 0
			} else if c == '\n' {
				line++
			}
		case quote == '"':
			if c == '\\' && i+1 < len(src) {
				i++
				if src[i] == '\n' {
					line++
					continue
				}
				write(c)
				write(src[i])
				continue
			}
			write(c)
			if c == '"' {
				quote = 0
			} else if c == '\n' {
				line++
			}
		case c == '\\':
			if i+1 < len(src) && src[i+1] == '\n' {
				i++
				line++
				continue
			}
			write(c)
			if i+1 < len(src) {
				i++
				write(src[i])
			}
		case c == '\'' || c == '"':
			quote, quoteLine = c, line
			write(c)
		case c == '#' && strings.IndexByte(shellMeta, last) >= 0:
			if j := strings.IndexByte(src[i:], '\n'); j < 0 {
				i = len(src)
			} else {
				i += j - 1
			}
		case c == '<' && strings.HasPrefix(src[i:], "<<<"):
			write('<')
			write('<')
			write('<')
			i += 2
		case c == '<' && strings.HasPrefix(src[i:], "<<"):
			k := i + 2
			strip := k < len(src) && src[k] == '-'
			if strip {
				k++
			}
			for k < len(src) && (src[k] == ' ' || src[k] == '\t') {
				k++
			}
			var delim strings.Builder
			for k < len(src) && strings.IndexByte(shellMeta, src[k]) < 0 {
				if src[k] != '\'' && src[k] != '"' && src[k] != '\\' {
					delim.WriteByte(src[k])
				}
				k++
			}
			for _, b := range []byte(src[i:k]) {
				write(b)
			}
			i = k - 1
			if delim.Len() > 0 {
				pending = append(pending, heredoc{delim.String(), strip})
			}
		case c == '\n':
			emit()
			line++
			for _, h := range pending {
				for i+1 < len(src) {
					rest := src[i+1:]
					l := rest
					if j := strings.IndexByte(rest, '\n'); j >= 0 {
						l = rest[:j]
					}
					i += len(l) + 1
					no := line
					line++
					check := l
					if h.strip {
						check = strings.TrimLeft(l, "\t")
					}
					if check == h.delim {
						break
					}
					if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
						cmds = append(cmds, shellCommand{text: l, line: no})
					}
				}
			}
			pending = nil
		default:
			write(c)
		}
	}
	if quote != 0 {
		problem = fmt.Sprintf("line %d: a %c quote is never closed, so where its command ends cannot be read", quoteLine, quote)
	}
	emit()
	return cmds, problem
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

// psqlAfterDocker marks psql found when it is any word of a docker command:
// psql is never exempt, not even inside a container a marked block starts.
func psqlAfterDocker(words []string, tools, found map[string]bool) {
	if !tools["psql"] {
		return
	}
	for _, w := range words {
		if path.Base(unquote(w)) == "psql" {
			found["psql"] = true
		}
	}
}

// ---- the scan of what CI reaches ----

const dockerTool = "docker"

// denyWrapper is the one file exempt from the docker and psql scan, by its
// exact repo-relative path: it names those tools only to put stand-ins for
// them first on PATH (its DENIED_TOOLS array is data). A file of the same
// content or the same name anywhere else is scanned like any other.
const denyWrapper = "scripts/without-docker.sh"

var (
	hostPgTools = set("psql", "pg_isready")
	allTools    = set("psql", "pg_isready", dockerTool)
)

// scanTools reports, over the dry-run text of every make step and every
// `*.sh` file in the tree (shellFiles):
//   - psql or pg_isready run anywhere, a marked Docker-mode block included
//     (pg_isready passes only as the command a `docker exec` inside a block
//     runs, which is in the container, not on the host);
//   - docker run anywhere in Make's dry-run text, or in a script outside its
//     marked Docker-mode blocks;
//   - a malformed marker;
//   - a bare `make` at command position in a script (the dry-run text is
//     checked for it by dryRun), a recursion no dry-run follows.
//
// Only denyWrapper is exempt from the tool scan.
func scanTools(fsys fs.FS, j *job, texts map[int]string) []string {
	var out []string
	idx := make([]int, 0, len(texts))
	for i := range texts {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		cmds, problem := shellCommands(texts[i])
		if problem != "" {
			out = append(out, fmt.Sprintf("%s: Make's dry-run text: %s", stepName(j.steps[i-1]), problem))
		}
		for _, c := range cmds {
			for _, t := range toolsRun(c.text, allTools) {
				out = append(out, fmt.Sprintf("%s: Make's dry-run line %d runs %s (%s): CI's make steps must not need it in the runner", stepName(j.steps[i-1]), c.line, t, strings.TrimSpace(c.text)))
			}
		}
	}
	files, err := shellFiles(fsys)
	if err != nil {
		out = append(out, "cannot walk the tree for shell scripts: "+err.Error())
	}
	for _, p := range files {
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot read: %v", p, err))
			continue
		}
		src := string(b)
		blocks, problems := parseDockerBlocks(src)
		for _, pr := range problems {
			out = append(out, p+": "+pr)
		}
		cmds, problem := shellCommands(src)
		if problem != "" {
			out = append(out, p+": "+problem)
		}
		for _, c := range cmds {
			if runsBareMake(c.text) {
				out = append(out, fmt.Sprintf("%s:%d runs a bare `make`, a recursion the guard's dry-run does not follow", p, c.line))
			}
			if p == denyWrapper {
				continue
			}
			tools := allTools
			if inBlocks(blocks, c.line) {
				tools = hostPgTools
			}
			for _, t := range toolsRun(c.text, tools) {
				where := "outside a marked docker-mode block"
				if hostPgTools[t] {
					where = "(never allowed, in a docker-mode block or not)"
				}
				out = append(out, fmt.Sprintf("%s:%d runs %s %s", p, c.line, t, where))
			}
		}
	}
	return out
}
