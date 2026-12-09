package repocheck

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// Claim 4.3: whatever a reached recipe or script fetches or installs is pinned
// and verified. The shapes the guard decides are:
//   - a URL literal: its version must resolve to v?<digit>..., and the URL
//     itself must be fetched by a curl or wget (directly, through a variable
//     only such downloads are given, or through a function of the unit holding
//     one) that writes a file whose sha256 the same recipe or script checks
//     and enforces: a mismatch exits non-zero (or a `sha256sum -c` fails a
//     unit that stops on failure). A digest that is only computed, or whose
//     mismatch only warns, does not count; nor does a verified download of
//     another URL;
//   - go install, go run or go get of module@version: the version must resolve
//     to v?<digit>...;
//   - go install, run, get or build of a module in sourceBuildRefused: refused
//     even when pinned (sqlc comes only from its verified release);
//   - a package-manager command word: refused (nothing here pins them).
//
// A fetch through a tool with no URL, no go module and no listed package
// manager is outside the claim.

var (
	urlRe          = regexp.MustCompile(`https?://[^\s"'<>)\\]+`)
	versionRe      = regexp.MustCompile(`(^|[/_@=-])v?[0-9]+(\.[0-9]+)+`)
	moduleVersion  = regexp.MustCompile(`^v?[0-9]`)
	downloadTools  = set("curl", "wget")
	packageManager = set("apt", "apt-get", "aptitude", "apk", "yum", "dnf", "zypper", "pacman", "brew",
		"pip", "pip3", "pipx", "npm", "npx", "yarn", "pnpm", "gem", "conda", "snap", "nix-env")
	goFetchVerbs = set("install", "run", "get")
	// goBuildVerbs are the go commands that build a module's command.
	goBuildVerbs = set("install", "run", "get", "build")
	// sourceBuildRefused are modules no reached recipe or script may build
	// from source, pinned or not: linking sqlc writes a ~56MB binary, which
	// fails under the runner's file-size limit (ulimit -f), so sqlc comes
	// only from the pinned, sha256-verified release (`make sqlc-install`).
	sourceBuildRefused = []string{"github.com/sqlc-dev/sqlc"}

	nonZeroRe      = regexp.MustCompile(`^[1-9][0-9]*$`)
	digestAssignRe = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)="?\$\(`)
	testExprRe     = regexp.MustCompile(`\[\[?\s([^\]]*)\]\]?`)
	equalsRe       = regexp.MustCompile(`\s(=|==)\s`)
	ifBeforeRe     = regexp.MustCompile(`\b(if|elif)\s+$`)
	errexitRe      = regexp.MustCompile(`^\s*set\s+(-[A-Za-z]*e[A-Za-z]*\b|-o\s+errexit\b)`)
	funcDefRe      = regexp.MustCompile(`^\s*(?:function\s+([A-Za-z_][A-Za-z0-9_]*)|([A-Za-z_][A-Za-z0-9_]*)\s*\(\))\s*\{?\s*$`)
	funcEndRe      = regexp.MustCompile(`^\}`)
)

// makeUnit starts the name of a Makefile recipe unit: make stops at the first
// recipe line that exits non-zero, as a script does under set -e.
const makeUnit = "Makefile target "

// resolveVars expands one recipe or script line with the variables its unit
// defines. A Makefile line expands Make variables (what a name defined nowhere
// is reported in unresolved); a script line expands its own NAME=value
// assignments, and parameters with a runtime value become dyn.
func resolveVars(line string, mk *makefile, shellVars map[string]string) (text string, unresolved []string) {
	if mk != nil {
		e := expandMake(line, mk.vars)
		return e.text, e.unresolved
	}
	t, _ := expandShell(line, shellVars)
	return t, nil
}

// allStatements returns every statement of line, those of $(...) and `...`
// included, with leading keywords and NAME=value words removed.
func allStatements(line string) [][]string {
	var out [][]string
	var walk func(line string, depth int)
	walk = func(line string, depth int) {
		if depth > 4 {
			return
		}
		for _, sub := range subshells(line) {
			walk(sub, depth+1)
		}
		for _, st := range shellTokens(line) {
			i := 0
			for i < len(st) && (leadWords[st[i]] || assignWordRe.MatchString(st[i])) {
				i++
			}
			if i < len(st) {
				out = append(out, st[i:])
			}
		}
	}
	walk(line, 0)
	return out
}

func command(st []string) string { return path.Base(unquote(st[0])) }

// downloadOutput is the file word a curl or wget statement writes to, "" when
// it writes elsewhere (stdout, a pipe).
func downloadOutput(st []string) string {
	args := st[1:]
	for i, a := range args {
		a = unquote(a)
		next := ""
		if i+1 < len(args) {
			next = unquote(args[i+1])
		}
		switch {
		case a == "-o" || a == "-O" || a == "--output" || a == "--output-document":
			return next
		case strings.HasPrefix(a, "--output="):
			return strings.TrimPrefix(a, "--output=")
		case strings.HasPrefix(a, "--output-document="):
			return strings.TrimPrefix(a, "--output-document=")
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && (a[len(a)-1] == 'o' || a[len(a)-1] == 'O'):
			// combined short flags that end in the output flag: -sLo FILE
			return next
		}
	}
	return ""
}

func isSha256Command(st []string) bool {
	switch command(st) {
	case "sha256sum", "sha256":
		return true
	case "shasum":
		for i, a := range st[1:] {
			if unquote(a) == "-a" && i+2 < len(st) && unquote(st[i+2]) == "256" {
				return true
			}
			if unquote(a) == "-a256" {
				return true
			}
		}
	case "openssl":
		for _, a := range st[1:] {
			if unquote(a) == "-sha256" {
				return true
			}
		}
	}
	return false
}

// fails reports whether text runs `exit N` or `return N` with N non-zero as
// one of its own statements (one inside a $(...) does not end the unit).
func fails(text string) bool {
	for _, st := range shellTokens(text) {
		if exits(st) {
			return true
		}
	}
	return false
}

// clauseAfter is the command an && or || runs: a { ... } group whole, else
// the text up to the next separator.
func clauseAfter(rest string) string {
	rest = strings.TrimLeft(rest, " \t\n")
	if strings.HasPrefix(rest, "{") {
		if end := matchClose(rest, 0); end > 0 {
			return rest[1:end]
		}
		return ""
	}
	if i := strings.IndexAny(rest, ";\n&|"); i >= 0 {
		return rest[:i]
	}
	return rest
}

// exits reports whether one statement is `exit N` or `return N`, N non-zero.
func exits(st []string) bool {
	i := 0
	for i < len(st) && leadWords[st[i]] {
		i++
	}
	return i+1 < len(st) && (st[i] == "exit" || st[i] == "return") && nonZeroRe.MatchString(st[i+1])
}

// branchFails reports whether the `then` branch (or, with elseBranch, the
// `else` branch) of the if whose condition ends where rest starts runs an
// exit or return non-zero before anything else can branch. A nested if or an
// elif is not followed: the branch then counts as not failing.
func branchFails(rest string, elseBranch bool) bool {
	stmts := shellTokens(rest)
	if len(stmts) == 0 || stmts[0][0] != "then" {
		return false
	}
	inElse := false
	for _, st := range stmts {
		switch st[0] {
		case "fi", "elif", "if":
			return false
		case "else":
			if !elseBranch {
				return false
			}
			inElse = true
		}
		if inElse == elseBranch && exits(st) {
			return true
		}
	}
	return false
}

// digestVars are the variables text assigns a sha256 of target to
// (NAME=$(sha256sum TARGET ...)).
func digestVars(text, target string) []string {
	var out []string
	for _, m := range digestAssignRe.FindAllStringSubmatchIndex(text, -1) {
		open := m[1] - 1
		end := matchClose(text, open)
		if end < 0 {
			continue
		}
		for _, st := range allStatements(text[open+1 : end]) {
			if !isSha256Command(st) {
				continue
			}
			for _, a := range st[1:] {
				if unquote(a) == target {
					out = append(out, text[m[2]:m[3]])
				}
			}
		}
	}
	return out
}

// enforcesDigest reports whether text compares the variable v and stops the
// unit (exit or return non-zero) when the comparison says the digest differs:
//
//	if [ "$v" != want ]; then ...; exit 1; fi
//	if [ "$v" = want ]; then ...; else ...; exit 1; fi
//	[ "$v" != want ] && exit 1
//	[ "$v" = want ] || { ...; exit 1; }
//
// A comparison whose mismatch only warns and goes on does not count.
func enforcesDigest(text, v string) bool {
	ref := regexp.MustCompile(`\$\{?` + regexp.QuoteMeta(v) + `\b`)
	for _, m := range testExprRe.FindAllStringSubmatchIndex(text, -1) {
		inner := text[m[2]:m[3]]
		if !ref.MatchString(inner) {
			continue
		}
		neg := strings.Contains(inner, "!=")
		eq := !neg && equalsRe.MatchString(inner)
		before, rest := text[:m[0]], text[m[1]:]
		inIf := ifBeforeRe.MatchString(before)
		switch {
		case neg && inIf && branchFails(rest, false),
			eq && inIf && branchFails(rest, true),
			neg && strings.HasPrefix(strings.TrimLeft(rest, " \t"), "&&") && fails(clauseAfter(strings.TrimLeft(rest, " \t")[2:])),
			eq && strings.HasPrefix(strings.TrimLeft(rest, " \t"), "||") && fails(clauseAfter(strings.TrimLeft(rest, " \t")[2:])):
			return true
		}
	}
	return false
}

// checkLineEnforces reports whether a line holding `sha256sum -c` stops the
// unit when the check fails: the line runs under no if/while/until, nothing
// after the check but `&& ...` (a `;`, `||`, `|` or `&` would go on or hide
// its status), in a unit where a failing line stops it (a Makefile recipe, or
// a script that runs set -e).
func checkLineEnforces(line string, errexit bool) bool {
	if !errexit {
		return false
	}
	for _, st := range shellTokens(line) {
		switch st[0] {
		case "if", "elif", "while", "until":
			return false
		}
	}
	i := strings.LastIndex(line, "-c")
	if j := strings.LastIndex(line, "--check"); j > i {
		i = j
	}
	if i < 0 {
		return false
	}
	tail := strings.ReplaceAll(line[i:], "&&", "")
	return !strings.ContainsAny(tail, ";|&\n")
}

func hasCheckFlag(st []string) bool {
	for _, a := range st[1:] {
		if unquote(a) == "-c" || unquote(a) == "--check" {
			return true
		}
	}
	return false
}

// hasChecksumCheck: the unit computes a sha256 of `target` and stops when it
// does not match, either through a `sha256sum -c` given target whose failure
// ends the unit, or a variable holding target's sha256 whose mismatch branch
// exits non-zero (enforcesDigest). A sha256 of any other file, a digest that
// is never compared, and a comparison that only warns do not count.
func hasChecksumCheck(lines []string, target string, errexit bool) bool {
	if target == "" {
		return false
	}
	norm := strings.ReplaceAll(target, "$$", "$")
	for _, l := range lines {
		stmts := allStatements(l)
		for _, st := range stmts {
			if !isSha256Command(st) || !hasCheckFlag(st) || !checkLineEnforces(l, errexit) {
				continue
			}
			// echo "<digest>  FILE" | sha256sum -c -
			for _, o := range stmts {
				if downloadTools[command(o)] {
					continue
				}
				for _, w := range o {
					for _, f := range strings.Fields(unquote(w)) {
						if f == target {
							return true
						}
					}
				}
			}
		}
	}
	// Lines are joined with "; " so the statement walk sees each line end.
	text := strings.ReplaceAll(strings.Join(lines, "; "), "$$", "$")
	for _, v := range digestVars(text, norm) {
		if enforcesDigest(text, v) {
			return true
		}
	}
	return false
}

// shellFunction is one function a script defines: its name and the indexes
// of its first and last line.
type shellFunction struct {
	name       string
	from, to   int
}

// shellFunctions lists the functions defined in lines (NAME() { ... } or
// function NAME { ... }, closed by a `}` at the start of a line).
func shellFunctions(lines []string) []shellFunction {
	var out []shellFunction
	for i := 0; i < len(lines); i++ {
		m := funcDefRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := m[1]
		if name == "" {
			name = m[2]
		}
		for j := i + 1; j < len(lines); j++ {
			if funcEndRe.MatchString(lines[j]) {
				out = append(out, shellFunction{name, i, j})
				i = j
				break
			}
		}
	}
	return out
}

func enclosing(fns []shellFunction, line int) *shellFunction {
	for k := range fns {
		if line > fns[k].from && line < fns[k].to {
			return &fns[k]
		}
	}
	return nil
}

// buildsFromSource names the module of a refused source build, "" when mod
// is none of them.
func buildsFromSource(mod string) string {
	for _, p := range sourceBuildRefused {
		if mod == p || strings.HasPrefix(mod, p+"/") {
			return p
		}
	}
	return ""
}

// urlOccurrence is one URL a statement names: the URL, the command of its
// statement ("" when the statement is only assignments), and the variable
// the URL is assigned to ("" when it is not in a NAME=value word).
type urlOccurrence struct {
	url, cmd, assignedTo string
}

// urlOccurrences lists every URL of line by the statement that holds it,
// those in $(...) and `...` included. A statement may be seen twice (once in
// the line, once in its subshell); both are classified the same.
func urlOccurrences(line string) []urlOccurrence {
	var out []urlOccurrence
	var walk func(line string, depth int)
	walk = func(line string, depth int) {
		if depth > 4 {
			return
		}
		for _, sub := range subshells(line) {
			walk(sub, depth+1)
		}
		for _, st := range shellTokens(line) {
			i := 0
			for i < len(st) && (leadWords[st[i]] || assignWordRe.MatchString(st[i])) {
				if assignWordRe.MatchString(st[i]) {
					name, value, _ := strings.Cut(st[i], "=")
					for _, u := range urlRe.FindAllString(value, -1) {
						out = append(out, urlOccurrence{url: u, assignedTo: name})
					}
				}
				i++
			}
			if i >= len(st) {
				continue
			}
			cmd := command(st[i:])
			for _, w := range st[i:] {
				for _, u := range urlRe.FindAllString(w, -1) {
					out = append(out, urlOccurrence{url: u, cmd: cmd})
				}
			}
		}
	}
	walk(line, 0)
	return out
}

// printers only print their words: a URL they name is text, not a fetch.
var printers = set("echo", "printf")

// scanUnit decides every fetch shape in one recipe or script. name says where
// it is; raw are its code lines as written (a download's output file and its
// checksum are matched by the words the unit wrote), lines the same with their
// variables resolved (a URL or version is judged by its value). A failing line
// stops the unit (errexit) in a Makefile recipe (name starts with makeUnit)
// and in a script that runs set -e.
//
// Every URL must be fetched by a verified download of its own: named by a
// curl or wget statement whose output file is sha256-checked, or assigned to
// a variable that only such a statement, or a function of the unit holding
// one, is given. One verified download does not vouch for another URL.
func scanUnit(name string, raw, lines []string, unresolved []string) []string {
	errexit := strings.HasPrefix(name, makeUnit)
	for _, l := range raw {
		if errexitRe.MatchString(l) {
			errexit = true
		}
	}
	var out []string
	fetching := false
	// verified[i]: raw line i holds a download, and every one is checked.
	verified := make([]bool, len(raw))
	for i, l := range raw {
		var ds [][]string
		for _, st := range allStatements(l) {
			if downloadTools[command(st)] {
				ds = append(ds, st)
			}
		}
		verified[i] = len(ds) > 0
		for _, d := range ds {
			fetching = true
			if !hasChecksumCheck(raw, downloadOutput(d), errexit) {
				verified[i] = false
				out = append(out, fmt.Sprintf("%s: %s %s is not written to a file whose sha256 is checked here", name, command(d), strings.ReplaceAll(strings.Join(d[1:], " "), dyn, "$(...)")))
			}
		}
	}
	fns := shellFunctions(raw)
	fnVerified := map[string]bool{}
	for i := range raw {
		if f := enclosing(fns, i); f != nil && verified[i] {
			fnVerified[f.name] = true
		}
	}
	// fetchedOnlyVerified: every statement that runs a command on $v (or
	// ${v}) is a verified download, or a call of a function of the unit that
	// holds one; printing it is not a fetch.
	fetchedOnlyVerified := func(v string) bool {
		ref := regexp.MustCompile(`\$\{?` + regexp.QuoteMeta(v) + `\b`)
		for j, l := range raw {
			l = strings.ReplaceAll(l, "$$", "$")
			for _, st := range allStatements(l) {
				hit := false
				for _, w := range st {
					if ref.MatchString(w) {
						hit = true
					}
				}
				c := command(st)
				switch {
				case !hit || printers[c]:
				case downloadTools[c] && verified[j], fnVerified[c]:
				default:
					return false
				}
			}
		}
		return true
	}
	unfetched := map[string]bool{}
	for _, l := range lines {
		for _, o := range urlOccurrences(l) {
			fetching = true
			switch {
			case printers[o.cmd]:
			case downloadTools[o.cmd]:
				// judged by its download above
			case fnVerified[o.cmd]:
				// given to a function of the unit that downloads and verifies
			case o.assignedTo != "" && o.cmd == "" && fetchedOnlyVerified(o.assignedTo):
			default:
				unfetched[o.url] = true
			}
		}
		for _, st := range allStatements(l) {
			if command(st) == "go" && len(st) > 2 && goBuildVerbs[unquote(st[1])] {
				for _, a := range st[2:] {
					mod, _, _ := strings.Cut(unquote(a), "@")
					if p := buildsFromSource(mod); p != "" {
						out = append(out, fmt.Sprintf("%s: go %s builds %s from source; it links a binary too large for the runner's file-size limit, so it comes only from its pinned, sha256-verified release", name, st[1], p))
					}
				}
			}
			if command(st) == "go" && len(st) > 2 && goFetchVerbs[unquote(st[1])] {
				for _, a := range st[2:] {
					a = unquote(a)
					if _, ver, ok := strings.Cut(a, "@"); ok && (!moduleVersion.MatchString(ver) || strings.Contains(ver, dyn)) {
						out = append(out, fmt.Sprintf("%s: go %s of %q is not pinned to a version (v?<digit>...)", name, st[1], strings.ReplaceAll(a, dyn, "$(...)")))
					}
				}
			}
		}
		for _, t := range toolsRun(l, packageManager) {
			out = append(out, fmt.Sprintf("%s: runs the package manager %s, which nothing here pins or verifies", name, t))
		}
	}
	if fetching {
		for _, u := range unresolved {
			out = append(out, fmt.Sprintf("%s: fetches something through %q, which resolves nowhere", name, u))
		}
	}
	seen := map[string]bool{}
	for _, l := range lines {
		for _, u := range urlRe.FindAllString(l, -1) {
			if seen[u] {
				continue
			}
			seen[u] = true
			if strings.Contains(strings.ToLower(u), "latest") || !versionRe.MatchString(u) {
				out = append(out, fmt.Sprintf("%s: the URL %s is not pinned to a version (v?<digit>...)", name, strings.ReplaceAll(u, dyn, "$(...)")))
			}
			if unfetched[u] {
				out = append(out, fmt.Sprintf("%s: names the URL %s but fetches it with no curl or wget whose output file is sha256-checked", name, strings.ReplaceAll(u, dyn, "$(...)")))
			}
		}
	}
	return out
}

// joinContinuations returns the non-comment lines of a script with each
// backslash-continued command joined into one line.
func joinContinuations(src string) []string {
	var out []string
	var pending string
	for _, l := range strings.Split(src, "\n") {
		if pending == "" && isCommentLine(l) {
			continue
		}
		if strings.HasSuffix(l, "\\") {
			pending += strings.TrimSuffix(l, "\\") + " "
			continue
		}
		out = append(out, pending+l)
		pending = ""
	}
	if pending != "" {
		out = append(out, pending)
	}
	return out
}

// scanFetch scans every Makefile recipe and script of the closure.
func scanFetch(fsys fs.FS, mk *makefile, r reach, cfg config) []string {
	var out []string
	for _, name := range r.targets {
		var lines []string
		var unresolved []string
		for _, l := range mk.targets[name].recipe {
			t, u := resolveVars(l, mk, nil)
			lines = append(lines, t)
			unresolved = append(unresolved, u...)
		}
		out = append(out, scanUnit(makeUnit+fmt.Sprintf("%q", name), mk.targets[name].recipe, lines, unresolved)...)
	}
	for _, p := range r.scriptPaths() {
		if cfg.denyScripts[p] {
			continue
		}
		code := joinContinuations(r.scripts[p])
		vars := shellAssignments(code)
		var lines []string
		for _, l := range code {
			t, _ := resolveVars(l, nil, vars)
			lines = append(lines, t)
		}
		out = append(out, scanUnit(p, code, lines, nil)...)
	}
	return out
}
