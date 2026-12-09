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
						// What follows runs inside the container, not on the host.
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

// ---- the scan of a closure ----

const dockerTool = "docker"

var (
	hostPgTools = set("psql", "pg_isready")
	allTools    = set("psql", "pg_isready", dockerTool)
)

// scanTools reports, over everything the closure reaches:
//   - psql or pg_isready run anywhere, a marked Docker-mode block included;
//   - docker run in a Makefile recipe, or in a script with no markers, or in
//     a marked script outside its blocks;
//   - a malformed marker, a marker in a script not in cfg.dockerScripts, and
//     a marked script whose declared no-Docker provider is missing or not
//     reached from it.
//
// A script in cfg.denyScripts names the tools only to refuse them, and is not
// scanned.
func scanTools(fsys fs.FS, mk *makefile, r reach, cfg config) []string {
	var out []string
	for _, name := range r.targets {
		for _, line := range mk.targets[name].recipe {
			text := expandMake(line, mk.vars).text
			for _, t := range toolsRun(text, allTools) {
				out = append(out, fmt.Sprintf("Makefile target %q runs %s (%s): CI's make steps must not need it in the runner", name, t, strings.TrimSpace(line)))
			}
		}
	}
	for _, p := range r.scriptPaths() {
		if cfg.denyScripts[p] {
			continue
		}
		src := r.scripts[p]
		blocks, problems := parseDockerBlocks(src)
		for _, pr := range problems {
			out = append(out, p+": "+pr)
		}
		if provider, ok := cfg.dockerScripts[p]; ok {
			out = append(out, checkProvider(fsys, p, provider, r)...)
		} else if len(blocks) > 0 {
			out = append(out, fmt.Sprintf("%s: has docker-mode blocks but is not in the table of scripts with a declared no-Docker provider", p))
			blocks = nil
		}
		lines, numbers := codeLines(src)
		for i, l := range lines {
			tools := allTools
			if inBlocks(blocks, numbers[i]) {
				tools = hostPgTools
			}
			for _, t := range toolsRun(l, tools) {
				where := "outside a marked docker-mode block"
				if hostPgTools[t] {
					where = "anywhere in a script CI reaches"
				}
				out = append(out, fmt.Sprintf("%s:%d runs %s %s", p, numbers[i], t, where))
			}
		}
	}
	return out
}

// checkProvider: a script with a docker-mode block must have its no-Docker
// provider on disk and reached from the script itself (it, or a script it
// names), so the block is never the only way. A provider some other CI root
// reaches does not count: run alone, the script would have no services.
func checkProvider(fsys fs.FS, script, provider string, r reach) []string {
	if _, err := fs.Stat(fsys, provider); err != nil {
		return []string{fmt.Sprintf("%s: its declared no-Docker provider %s does not exist", script, provider)}
	}
	if !scriptsReachedFrom(fsys, script, r)[provider] {
		return []string{fmt.Sprintf("%s: its declared no-Docker provider %s is not reached from it", script, provider)}
	}
	return nil
}

// scriptsReachedFrom is the set of scripts `start` names, directly or through
// the scripts it names, within the closure r already read (start included).
func scriptsReachedFrom(fsys fs.FS, start string, r reach) map[string]bool {
	seen := map[string]bool{}
	queue := []string{start}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		src, ok := r.scripts[p]
		if seen[p] || !ok {
			continue
		}
		seen[p] = true
		code, _ := codeLines(src)
		for _, l := range code {
			for _, ref := range scriptRefRe.FindAllString(l, -1) {
				if q, ok := resolveScript(fsys, p, ref); ok {
					queue = append(queue, q)
				}
			}
		}
	}
	return seen
}
