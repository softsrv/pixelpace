package repocheck

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Claim 4.3: nothing a CI step reaches downloads outside the one
// verified-fetch helper. The scan reads what Make prints for the CI targets
// (dryRunSteps) and every `*.sh` in the tree (shellFiles, the same walk as
// the tool scan, pruning no directory) except the helper itself, by its exact path. On
// every code line (comment lines are skipped):
//   - no denyWords word appears, wherever it sits on the line (after env,
//     sh -c, command or a path: a word is any run of letters, digits, `_`
//     and `-`, so /usr/bin/curl, 'curl x' and python3.11 all hold one);
//   - a /dev/tcp or /dev/udp path names only a loopback host (devNetHostOK);
//   - `go install` and `go get` never appear;
//   - no word is a module path (a dotted first element then `/`, not a URL);
//   - a URL literal appears only where urlShapeOK allows it.
// The helper, run as a command or sourced as fetch_verified, is the one place
// a download can happen, and it leaves a file only when its digest matches
// (claim 4.8).

// fetchHelper is the one file exempt from the fetch scan, by its exact
// repo-relative path; a copy of it anywhere else is scanned.
const fetchHelper = "scripts/fetch-verified.sh"

// fetchHelperNames are the words that call the helper: its file name (run by
// any path) and the function it defines when sourced.
var fetchHelperNames = set(path.Base(fetchHelper), "fetch_verified")

// denyWords are the network clients, interpreters and package managers that
// could download something unverified. None may appear outside the helper.
var denyWords = set("curl", "wget", "aria2c", "nc", "ncat", "socat", "telnet", "ftp", "scp", "rsync",
	"python", "python3", "perl", "ruby", "node", "php",
	"apt", "apt-get", "apt-cache", "dnf", "yum", "apk", "snap",
	"pip", "pip3", "npm", "npx", "yarn", "gem", "cargo", "brew")

// pinPrefixes may precede the assignments of a pin statement.
var pinPrefixes = set("export", "local", "readonly", "declare")

var (
	fetchWordRe  = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_-]*`)
	urlRe        = regexp.MustCompile("[A-Za-z][A-Za-z0-9+.-]*://[^\\s\"'<>|;&()`]*")
	devNetRe     = regexp.MustCompile("/dev/(tcp|udp)/([^/\\s\"'`)]*)")
	goFetchRe    = regexp.MustCompile(`\bgo\s+(install|get)\b`)
	modulePathRe = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+/`)
	optionKeyRe  = regexp.MustCompile(`^[^=/]*=`)
)

// devNetHostOK reports whether a /dev/tcp or /dev/udp host is the literal
// loopback address or name; any other host, a variable one included, is not.
func devNetHostOK(host string) bool { return host == "127.0.0.1" || host == "localhost" }

// urls lists the URL literals in s. A unix:// socket path names a local file,
// not a host, so it is not a URL here.
func urls(s string) []string {
	var out []string
	for _, u := range urlRe.FindAllString(s, -1) {
		if !strings.HasPrefix(strings.ToLower(u), "unix://") {
			out = append(out, u)
		}
	}
	return out
}

// urlShapeOK reports whether the URL literal in words[i] is allowed: words[i]
// holds exactly one URL, and either the statement is a pin (only assignments,
// after an optional export/local/readonly/declare) with words[i] one of its
// assignments, or words[i] is the token directly after the helper.
func urlShapeOK(words []string, i int) bool {
	if len(urls(unquote(words[i]))) != 1 {
		return false
	}
	if i > 0 && fetchHelperNames[path.Base(unquote(words[i-1]))] {
		return true
	}
	if !assignWordRe.MatchString(words[i]) {
		return false
	}
	k := 0
	if pinPrefixes[words[0]] {
		k = 1
	}
	for ; k < len(words); k++ {
		if !assignWordRe.MatchString(words[k]) {
			return false
		}
	}
	return true
}

// scanFetchText returns every fetch violation of one shell text, each named
// where:LINE.
func scanFetchText(where, src string) []string {
	var out []string
	cmds, problem := shellCommands(src)
	if problem != "" {
		out = append(out, fmt.Sprintf("%s: %s; the fetch scan cannot read it", where, problem))
	}
	for _, c := range cmds {
		line := c.text
		at := fmt.Sprintf("%s:%d", where, c.line)
		bad := func(format string, a ...any) {
			out = append(out, fmt.Sprintf("%s downloads outside %s: %s (%s)", at, fetchHelper, fmt.Sprintf(format, a...), strings.TrimSpace(line)))
		}
		seen := map[string]bool{}
		for _, w := range fetchWordRe.FindAllString(urlRe.ReplaceAllString(line, " "), -1) {
			if denyWords[w] && !seen[w] {
				seen[w] = true
				bad("runs %s", w)
			}
		}
		for _, m := range devNetRe.FindAllStringSubmatch(line, -1) {
			if !devNetHostOK(m[2]) {
				bad("opens /dev/%s to the host %q, which is not 127.0.0.1 or localhost", m[1], m[2])
			}
		}
		if m := goFetchRe.FindStringSubmatch(line); m != nil {
			bad("runs go %s", m[1])
		}
		for _, st := range shellTokens(line) {
			for i, w := range st {
				u := unquote(w)
				for _, part := range strings.Fields(u) {
					part = optionKeyRe.ReplaceAllString(part, "")
					if !strings.Contains(part, "://") && modulePathRe.MatchString(part) {
						bad("names the module path %s", part)
					}
				}
				if len(urls(u)) > 0 && !urlShapeOK(st, i) {
					bad("the URL %s is neither a pin assignment nor the one token after the helper", strings.Join(urls(u), " "))
				}
			}
		}
	}
	return out
}

// scanFetch runs scanFetchText over Make's dry-run text of every make step
// and every `*.sh` in the tree but fetchHelper.
func scanFetch(fsys fs.FS, j *job, texts map[int]string) []string {
	var out []string
	idx := make([]int, 0, len(texts))
	for i := range texts {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		out = append(out, scanFetchText(stepName(j.steps[i-1])+": Make's dry-run line", texts[i])...)
	}
	files, err := shellFiles(fsys)
	if err != nil {
		out = append(out, "cannot walk the tree for shell scripts: "+err.Error())
	}
	for _, p := range files {
		if p == fetchHelper {
			continue
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot read: %v", p, err))
			continue
		}
		out = append(out, scanFetchText(p, string(b))...)
	}
	return out
}
