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
//   - a URL literal: its version must resolve to v?<digit>..., and a curl or wget
//     in the same recipe or script must write it to a file whose sha256 the
//     same recipe or script checks;
//   - go install, go run or go get of module@version: the version must resolve
//     to v?<digit>...;
//   - a package-manager command word: refused (nothing here pins them).
//
// A fetch through a tool with no URL, no go module and no listed package
// manager is outside the claim.

var (
	urlRe          = regexp.MustCompile(`https?://[^\s"'<>)\\]+`)
	versionRe      = regexp.MustCompile(`(^|[/_@=-])v?[0-9]+(\.[0-9]+)+`)
	moduleVersion  = regexp.MustCompile(`^v?[0-9]`)
	comparisonRe   = regexp.MustCompile(`\[\[? .*(!=|==| = )`)
	downloadTools  = set("curl", "wget")
	packageManager = set("apt", "apt-get", "aptitude", "apk", "yum", "dnf", "zypper", "pacman", "brew",
		"pip", "pip3", "pipx", "npm", "npx", "yarn", "pnpm", "gem", "conda", "snap", "nix-env")
	goFetchVerbs = set("install", "run", "get")
)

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

// hasChecksumCheck: the unit computes a sha256 of `target` (a sha256 command
// that is given it) and enforces the result, either through sha256sum -c or a
// comparison in the same unit. A sha256 of any other file does not count.
func hasChecksumCheck(lines []string, target string) bool {
	if target == "" {
		return false
	}
	compared := false
	for _, l := range lines {
		if comparisonRe.MatchString(l) {
			compared = true
		}
	}
	for _, l := range lines {
		stmts := allStatements(l)
		for _, st := range stmts {
			if !isSha256Command(st) {
				continue
			}
			check := false
			for _, a := range st[1:] {
				if unquote(a) == "-c" || unquote(a) == "--check" {
					check = true
				}
			}
			if check {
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
				continue
			}
			if !compared {
				continue
			}
			for _, a := range st[1:] {
				if unquote(a) == target {
					return true
				}
			}
		}
	}
	return false
}

// scanUnit decides every fetch shape in one recipe or script. name says where
// it is; raw are its code lines as written (a download's output file and its
// checksum are matched by the words the unit wrote), lines the same with their
// variables resolved (a URL or version is judged by its value).
func scanUnit(name string, raw, lines []string, unresolved []string) []string {
	var out []string
	var downloads [][]string
	var urls []string
	for _, l := range raw {
		for _, st := range allStatements(l) {
			if downloadTools[command(st)] {
				downloads = append(downloads, st)
			}
		}
	}
	for _, l := range lines {
		urls = append(urls, urlRe.FindAllString(l, -1)...)
		for _, st := range allStatements(l) {
			switch c := command(st); {
			case c == "go" && len(st) > 2 && goFetchVerbs[unquote(st[1])]:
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
	fetching := len(downloads) > 0 || len(urls) > 0
	if fetching {
		for _, u := range unresolved {
			out = append(out, fmt.Sprintf("%s: fetches something through %q, which resolves nowhere", name, u))
		}
	}
	for _, u := range urls {
		if strings.Contains(strings.ToLower(u), "latest") || !versionRe.MatchString(u) {
			out = append(out, fmt.Sprintf("%s: the URL %s is not pinned to a version (v?<digit>...)", name, strings.ReplaceAll(u, dyn, "$(...)")))
		}
	}
	if len(urls) > 0 && len(downloads) == 0 {
		out = append(out, fmt.Sprintf("%s: names the URL %s but fetches it with no curl or wget whose output file is sha256-checked", name, strings.ReplaceAll(urls[0], dyn, "$(...)")))
	}
	for _, d := range downloads {
		target := downloadOutput(d)
		if !hasChecksumCheck(raw, target) {
			out = append(out, fmt.Sprintf("%s: %s %s is not written to a file whose sha256 is checked here", name, command(d), strings.ReplaceAll(strings.Join(d[1:], " "), dyn, "$(...)")))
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
		out = append(out, scanUnit(fmt.Sprintf("Makefile target %q", name), mk.targets[name].recipe, lines, unresolved)...)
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
