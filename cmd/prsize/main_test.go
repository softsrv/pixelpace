package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const lowConfig = `{"max_files": 3, "max_lines": 10, "exclude": ["gen/"]}`

// repoConfig reads the real committed config.
func repoConfig(t *testing.T) Config {
	t.Helper()
	data, err := os.ReadFile("../../.github/pr-size.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig(data)
	if err != nil {
		t.Fatalf("committed config is invalid: %v", err)
	}
	return cfg
}

func TestCommittedConfig(t *testing.T) {
	cfg := repoConfig(t)
	if cfg.MaxFiles != 50 || cfg.MaxLines != 1500 {
		t.Fatalf("bound = %d files / %d lines, want 50 / 1500", cfg.MaxFiles, cfg.MaxLines)
	}
}

// .github/pr-size.json is the one owner of the bound: the guides and the
// workflow comments that describe the guard must refer to it, never restate a
// number that can drift from it.
func TestDocsDoNotRestateTheBound(t *testing.T) {
	stated := regexp.MustCompile(`\b\d+\s+(counted\s+)?(changed\s+)?(files|lines)\b|max_(files|lines)\W{0,4}\d`)
	section := func(doc, start string) string {
		i := strings.Index(doc, start)
		if i < 0 {
			t.Fatalf("section %q not found", start)
		}
		rest := doc[i+len(start):]
		if j := strings.Index(rest, "\n## "); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	sizeLines := func(doc string) string {
		var keep []string
		for _, l := range strings.Split(doc, "\n") {
			if strings.Contains(l, "prsize") || strings.Contains(l, "pr-size") || strings.Contains(strings.ToLower(l), "pr size") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	ci := read(".github/workflows/ci.yml")
	var ciComments []string
	for _, l := range strings.Split(ci, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			ciComments = append(ciComments, l)
		}
	}
	copies := map[string]string{
		"CLAUDE.md":                  sizeLines(read("CLAUDE.md")),
		"docs/merge-gate.md":         section(read("docs/merge-gate.md"), "## Pull request size guard") + "\n" + sizeLines(read("docs/merge-gate.md")),
		".github/workflows/ci.yml #": strings.Join(ciComments, "\n"),
	}
	for name, text := range copies {
		if text == "" && name != ".github/workflows/ci.yml #" {
			t.Errorf("%s: no text about the size guard found", name)
		}
		if m := stated.FindAllString(text, -1); len(m) > 0 {
			t.Errorf("%s restates the bound (%q); refer to .github/pr-size.json instead", name, m)
		}
	}
	// the matcher itself catches the shapes a restated bound takes
	for _, s := range []string{"50 counted files", "1500 counted lines", "1500 changed lines", "max_files 50", "max_lines: 1500", "50 files"} {
		if !stated.MatchString(s) {
			t.Errorf("matcher misses %q", s)
		}
	}
}

func TestExcludedByConfigPathOnly(t *testing.T) {
	cfg := repoConfig(t)
	cases := []struct {
		path string
		want bool
	}{
		{"go.sum", true},
		{"internal/db/db.go", true},
		{"internal/db/models.go", true},
		{"internal/db/querier.go", true},
		{"internal/db/users.sql.go", true},
		{"internal/db/concept2.sql.go", true},
		{"web/static/js/vendor/pixi/pixi.min.js", true},
		{"web/static/js/vendor/pixi/LICENSE", true},
		{"web/static/js/htmx.min.js", true},
		{"web/static/css/daisyui.mjs", true},
		{"web/static/css/daisyui-theme.mjs", true},
		// counted: hand-written, or outside the list
		{"internal/db/storage_names_test.go", false},
		{"internal/db/sub/users.sql.go", false},
		{"internal/db/users.sql", false},
		{"web/static/js/race.mjs", false},
		{"web/static/js/vendors/x.js", false},
		{"web/static/css/other.mjs", false},
		{"cmd/prsize/main.go", false},
		{"sub/go.sum", false},
		{"docs/merge-gate.md", false},
	}
	for _, c := range cases {
		if got := excluded(cfg, c.path); got != c.want {
			t.Errorf("excluded(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestParseConfigRejects(t *testing.T) {
	for name, in := range map[string]string{
		"empty":        ``,
		"not json":     `max_files: 3`,
		"zero files":   `{"max_files": 0, "max_lines": 5}`,
		"missing":      `{"max_files": 5}`,
		"unknown key":  `{"max_files": 5, "max_lines": 5, "skip": true}`,
		"empty entry":  `{"max_files": 5, "max_lines": 5, "exclude": [""]}`,
		"bad glob":     `{"max_files": 5, "max_lines": 5, "exclude": ["[a"]}`,
		"trailing":     `{"max_files": 5, "max_lines": 5} {}`,
		"negative max": `{"max_files": 5, "max_lines": -1}`,
	} {
		if _, err := parseConfig([]byte(in)); err == nil {
			t.Errorf("%s: parseConfig accepted %q", name, in)
		}
	}
}

func TestParseNumstat(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []FileStat
	}{
		{"empty", "", nil},
		{"plain", "3\t1\ta.go\x002\t0\tb/c.go\x00", []FileStat{{"a.go", 4}, {"b/c.go", 2}}},
		{"rename once under new path", "5\t2\t\x00old/a.go\x00new/a.go\x001\t1\tb.go\x00", []FileStat{{"new/a.go", 7}, {"b.go", 2}}},
		{"pure rename", "0\t0\t\x00a\x00b\x00", []FileStat{{"b", 0}}},
		{"tab in path", "1\t1\ta\tb.go\x00", []FileStat{{"a\tb.go", 2}}},
	}
	for _, c := range cases {
		got, err := ParseNumstat([]byte(c.in))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseNumstatMalformedIsError(t *testing.T) {
	for name, in := range map[string]string{
		"no tabs":          "garbage\x00",
		"one tab":          "1\ta.go\x00",
		"non-numeric":      "x\t1\ta.go\x00",
		"half binary":      "-\t1\ta.go\x00",
		"withheld binary":  "-\t-\timg.png\x00",
		"withheld rename":  "-\t-\t\x00a\x00b\x00",
		"negative":         "-3\t1\ta.go\x00",
		"truncated rename": "1\t1\t\x00old\x00",
		"rename no paths":  "1\t1\t\x00",
		"empty record":     "\x00\x00",
	} {
		if got, err := ParseNumstat([]byte(in)); err == nil {
			t.Errorf("%s: accepted, got %v", name, got)
		}
	}
}

func TestMeasureAndViolations(t *testing.T) {
	cfg := Config{MaxFiles: 2, MaxLines: 10, Exclude: []string{"gen/"}}
	cases := []struct {
		name      string
		stats     []FileStat
		files     int
		lines     int
		excluded  int
		violation []string
	}{
		{"at both bounds", []FileStat{{"a", 6}, {"b", 4}}, 2, 10, 0, nil},
		{"one file over", []FileStat{{"a", 1}, {"b", 1}, {"c", 1}}, 3, 3, 0, []string{"counted files 3 exceed max_files 2 by 1"}},
		{"one line over", []FileStat{{"a", 6}, {"b", 5}}, 2, 11, 0, []string{"counted changed lines 11 exceed max_lines 10 by 1"}},
		{"both over", []FileStat{{"a", 20}, {"b", 1}, {"c", 1}}, 3, 22, 0, []string{"max_files 2 by 1", "max_lines 10 by 12"}},
		{"only excluded passes", []FileStat{{"gen/a", 9999}, {"gen/b", 0}, {"gen/c", 5}}, 0, 0, 3, nil},
		{"under", nil, 0, 0, 0, nil},
	}
	for _, c := range cases {
		r := Measure(c.stats, cfg)
		if r.Files != c.files || r.Lines != c.lines || len(r.Excluded) != c.excluded {
			t.Errorf("%s: got %d files %d lines %d excluded, want %d/%d/%d", c.name, r.Files, r.Lines, len(r.Excluded), c.files, c.lines, c.excluded)
		}
		v := Violations(r, cfg)
		if len(v) != len(c.violation) {
			t.Errorf("%s: violations %v, want %v", c.name, v, c.violation)
			continue
		}
		for i := range v {
			if !strings.Contains(v[i], c.violation[i]) {
				t.Errorf("%s: violation %q does not contain %q", c.name, v[i], c.violation[i])
			}
		}
	}
}

// ---- real git repositories ------------------------------------------------

func gitIn(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, errb.String())
	}
	return out.String()
}

// newRepo makes an empty repo and changes into it for the test.
func newRepo(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	dir := t.TempDir()
	t.Chdir(dir)
	gitIn(t, "init", "-q", "-b", "main")
}

// commit writes files (an empty string value deletes the file) and commits.
func commit(t *testing.T, files map[string]string) {
	t.Helper()
	for p, content := range files {
		if content == "\x00delete" {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, "add", "-A")
	gitIn(t, "commit", "-q", "-m", "c", "--allow-empty")
}

func lines(n int) string { return strings.Repeat("x\n", n) }

// manyFiles returns n distinct files each of the given line count.
func manyFiles(prefix string, n, linesEach int) map[string]string {
	m := map[string]string{}
	for i := 0; i < n; i++ {
		m[fmt.Sprintf("%s/f%03d.txt", prefix, i)] = lines(linesEach)
	}
	return m
}

func runTool(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunBoundsOnRealRepo(t *testing.T) {
	realCfg, err := os.ReadFile("../../.github/pr-size.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		files    int
		each     int
		wantCode int
		wantErr  string
	}{
		{"exactly 50 files and 1500 lines", 50, 30, 0, ""},
		{"51 files", 51, 1, 1, "counted files 51 exceed max_files 50 by 1"},
		{"1501 lines", 1, 1501, 1, "counted changed lines 1501 exceed max_lines 1500 by 1"},
		{"both", 60, 30, 1, "max_lines 1500 by 300"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newRepo(t)
			commit(t, map[string]string{".github/pr-size.json": string(realCfg), "README": "r\n"})
			commit(t, manyFiles("src", c.files, c.each))
			code, out, errs := runTool()
			if code != c.wantCode {
				t.Fatalf("exit %d, want %d\nout: %s\nerr: %s", code, c.wantCode, out, errs)
			}
			if c.wantCode == 0 {
				for _, w := range []string{"counted: 50 files (max 50), 1500 changed lines (max 1500)", "excluded: 0 files", "PR size OK"} {
					if !strings.Contains(out, w) {
						t.Errorf("stdout lacks %q: %s", w, out)
					}
				}
				return
			}
			if !strings.Contains(errs, c.wantErr) {
				t.Errorf("stderr lacks %q: %s", c.wantErr, errs)
			}
			if strings.Contains(out, "PR size OK") {
				t.Errorf("printed OK on a failing diff: %s", out)
			}
		})
	}
}

func TestRunCountsAllPathsRenameBinaryExcluded(t *testing.T) {
	newRepo(t)
	commit(t, map[string]string{
		".github/pr-size.json": `{"max_files": 3, "max_lines": 100, "exclude": ["gen/", "go.sum"]}`,
		"old/a.txt":            lines(40),
	})
	// one rename (content unchanged), two binaries, plus excluded paths with many lines
	if err := os.MkdirAll("new", 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, "mv", "old/a.txt", "new/a.txt")
	commit(t, map[string]string{
		"bin1.dat":  "a\x00b\x00",
		"bin2.dat":  "c\x00d\x00",
		"gen/big":   lines(5000),
		"go.sum":    lines(700),
		"go.sum.go": "package x\n",
	})
	code, out, errs := runTool()
	// counted: new/a.txt (rename, 0 lines), bin1 and bin2 (git calls them
	// binary, but each counts its one real line), go.sum.go = 4 files > 3
	if code != 1 || !strings.Contains(errs, "counted files 4 exceed max_files 3 by 1") {
		t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	for _, w := range []string{"counted: 4 files (max 3), 3 changed lines", "excluded: 2 files, 5700 changed lines", "excluded gen/big (5000 lines)", "excluded go.sum (700 lines)"} {
		if !strings.Contains(out, w) {
			t.Errorf("stdout lacks %q: %s", w, out)
		}
	}
	if strings.Contains(out, "old/a.txt") {
		t.Errorf("rename counted under its old path: %s", out)
	}
}

func TestRunExcludedOnlyDiffPasses(t *testing.T) {
	newRepo(t)
	commit(t, map[string]string{".github/pr-size.json": lowConfig})
	commit(t, manyFiles("gen", 20, 100))
	code, out, errs := runTool()
	if code != 0 {
		t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	if !strings.Contains(out, "counted: 0 files (max 3), 0 changed lines") || !strings.Contains(out, "excluded: 20 files, 2000 changed lines") {
		t.Errorf("unexpected report: %s", out)
	}
}

func TestRunExcludesByPathNeverByContent(t *testing.T) {
	marker := "// Code generated by sqlc. DO NOT EDIT.\n"
	newRepo(t)
	commit(t, map[string]string{".github/pr-size.json": `{"max_files": 100, "max_lines": 1000000, "exclude": ["internal/db/db.go"]}`})
	commit(t, map[string]string{
		"internal/db/db.go":                 marker + "package db\n",
		"internal/db/storage_names_test.go": marker + "package db\n",
		"a/hand.go":                         marker + "package a\n",
		"web/static/css/x.mjs":              marker + "export {}\n",
		"docs/note.md":                      marker + "text\n",
		"db/q.sql":                          marker + "select 1;\n",
	})
	code, out, errs := runTool()
	if code != 0 {
		t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	// only the path-listed file is excluded; the five marker carriers count.
	if !strings.Contains(out, "counted: 5 files") || !strings.Contains(out, "excluded: 1 files") || !strings.Contains(out, "excluded internal/db/db.go") {
		t.Errorf("marker changed what counts: %s", out)
	}
}

func TestRunFailsLoudlyOnUnresolvableDiff(t *testing.T) {
	t.Run("one-commit repo with default base", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig, "a": "a\n"})
		code, out, errs := runTool()
		if code == 0 || !strings.Contains(errs, "base commit") || !strings.Contains(errs, "missing or unresolvable") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
		if strings.Contains(out, "PR size OK") || strings.Contains(out, "counted: 0") {
			t.Errorf("reported a pass: %s", out)
		}
	})
	t.Run("nonexistent base", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, map[string]string{"a": "a\n"})
		code, out, errs := runTool("-base", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
		if code == 0 || !strings.Contains(errs, "missing or unresolvable") || strings.Contains(out, "PR size OK") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("nonexistent head", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, map[string]string{"a": "a\n"})
		code, _, errs := runTool("-head", "nope")
		if code == 0 || !strings.Contains(errs, "head commit") {
			t.Fatalf("exit %d\nerr: %s", code, errs)
		}
	})
	t.Run("option-like revision", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, map[string]string{"a": "a\n"})
		if code, _, errs := runTool("-base", "--output=x"); code == 0 || !strings.Contains(errs, "not a revision") {
			t.Fatalf("exit %d\nerr: %s", code, errs)
		}
	})
	t.Run("not a git repository", func(t *testing.T) {
		newRepo(t)
		t.Chdir(t.TempDir())
		t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(mustGetwd(t)))
		if code, out, errs := runTool(); code == 0 || strings.Contains(out, "PR size OK") || errs == "" {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("git call timeout", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, map[string]string{"a": "a\n"})
		old := gitTimeout
		gitTimeout = time.Nanosecond
		defer func() { gitTimeout = old }()
		code, out, errs := runTool()
		if code == 0 || !strings.Contains(errs, "timed out") || strings.Contains(out, "PR size OK") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("malformed flag and extra args", func(t *testing.T) {
		if code, _, _ := runTool("-nope"); code == 0 {
			t.Error("unknown flag accepted")
		}
		if code, _, _ := runTool("extra"); code == 0 {
			t.Error("positional arg accepted")
		}
	})
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	d, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRunFailsOnBadBaseConfig(t *testing.T) {
	for name, cfg := range map[string]string{
		"invalid json":   `{not json`,
		"empty file":     ``,
		"zero bound":     `{"max_files": 0, "max_lines": 0}`,
		"unknown field":  `{"max_files": 5, "max_lines": 5, "ignore": ["a"]}`,
		"trailing data":  `{"max_files": 5, "max_lines": 5} x`,
		"malformed glob": `{"max_files": 5, "max_lines": 5, "exclude": ["[x"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			newRepo(t)
			commit(t, map[string]string{".github/pr-size.json": cfg})
			// the head carries a valid config; it must not rescue a broken base one
			commit(t, map[string]string{".github/pr-size.json": lowConfig, "a": "a\n"})
			code, out, errs := runTool()
			if code == 0 || !strings.Contains(errs, "in base commit is invalid") || strings.Contains(out, "PR size OK") {
				t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
			}
		})
	}
	t.Run("config path is a directory in base", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json/x": "x\n"})
		commit(t, map[string]string{"a": "a\n"})
		if code, _, errs := runTool(); code == 0 || !strings.Contains(errs, "not a regular file") {
			t.Fatalf("exit %d\nerr: %s", code, errs)
		}
	})
	t.Run("config path escapes the repository", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, map[string]string{"a": "a\n"})
		for _, p := range []string{"../x.json", "/etc/passwd", "-x", "a/../b.json", ""} {
			if code, _, errs := runTool("-config", p); code == 0 || !strings.Contains(errs, "clean path") {
				t.Errorf("-config %q: exit %d, err %s", p, code, errs)
			}
		}
	})
	t.Run("config in neither commit", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{"a": "a\n"})
		commit(t, map[string]string{"b": "b\n"})
		if code, out, errs := runTool(); code == 0 || !strings.Contains(errs, "neither") || strings.Contains(out, "PR size OK") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
}

// A PR that changes neither ci.yml nor cmd/prsize cannot loosen the guard:
// bound and exclusions come from the base commit only.
func TestRunPROwnEditsCannotLoosenTheGuard(t *testing.T) {
	loosened := `{"max_files": 1000, "max_lines": 1000000, "exclude": ["src/"]}`
	overBound := manyFiles("src", 6, 5) // 6 files > 3 and 30 lines > 10

	t.Run("raising the bound in the same diff", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		files := manyFiles("src", 6, 5)
		files[".github/pr-size.json"] = `{"max_files": 1000, "max_lines": 1000000, "exclude": []}`
		commit(t, files)
		code, out, errs := runTool()
		if code != 1 || !strings.Contains(errs, "max_files 3") || !strings.Contains(out, "from base commit") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("adding an exclusion in the same diff", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		files := manyFiles("src", 6, 5)
		files[".github/pr-size.json"] = loosened
		commit(t, files)
		code, out, errs := runTool()
		if code != 1 || !strings.Contains(out, "excluded: 0 files") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("deleting the config in the same diff", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		files := manyFiles("src", 6, 5)
		files[".github/pr-size.json"] = "\x00delete"
		commit(t, files)
		if code, out, errs := runTool(); code != 1 || !strings.Contains(out, "from base commit") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("override-like environment variables", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, overBound)
		for _, k := range []string{"PRSIZE_MAX_FILES", "PRSIZE_MAX_LINES", "PR_SIZE_OVERRIDE", "PRSIZE_SKIP", "SKIP_PR_SIZE", "MAX_FILES", "MAX_LINES", "PR_SIZE_CONFIG", "PRSIZE_BASE", "GITHUB_EVENT_NAME", "CI_SKIP", "PRSIZE_LABELS"} {
			t.Setenv(k, "99999")
		}
		t.Setenv("PRSIZE_SKIP", "true")
		t.Setenv("GITHUB_EVENT_PATH", filepath.Join(t.TempDir(), "event.json"))
		if code, out, errs := runTool(); code != 1 {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("flags cannot override the bound or exclusions", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		commit(t, overBound)
		for _, args := range [][]string{
			{"-max-files", "1000"}, {"-max-lines", "100000"}, {"-exclude", "src/"}, {"-skip"}, {"-override"}, {"-label", "size-ok"},
		} {
			if code, _, _ := runTool(args...); code == 0 {
				t.Errorf("flags %v accepted", args)
			}
		}
	})
	t.Run("marker-carrying counted files", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		files := map[string]string{}
		for i, ext := range []string{"go", "mjs", "md", "sql"} {
			files[fmt.Sprintf("src/f%d.%s", i, ext)] = "// Code generated by x. DO NOT EDIT.\n" + lines(5)
		}
		commit(t, files)
		if code, out, errs := runTool(); code != 1 || !strings.Contains(errs, "counted files 4 exceed max_files 3 by 1") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	// git calls a file binary when it holds a NUL byte; that content must not
	// zero its lines. Each case stays within max_files and is over max_lines.
	nulCases := []struct {
		name string
		base map[string]string
		head map[string]string
		want string
	}{
		{"added files each with one NUL byte",
			nil,
			map[string]string{"src/a.md": lines(300) + "\x00", "src/b.sql": "\x00" + lines(300), "src/c.go": lines(150) + "\x00" + lines(150)},
			"counted changed lines 901 exceed max_lines 10 by 891"},
		{"text file rewritten with a NUL byte hides no deleted lines",
			map[string]string{"src/a.md": lines(200)},
			map[string]string{"src/a.md": "\x00\n"},
			"counted changed lines 201 exceed max_lines 10 by 191"},
		{"deleted file holding a NUL byte",
			map[string]string{"src/a.dat": lines(50) + "\x00\n"},
			map[string]string{"src/a.dat": "\x00delete"},
			"counted changed lines 51 exceed max_lines 10 by 41"},
		{"renamed and edited file holding a NUL byte",
			map[string]string{"old/a.md": "\x00\n" + lines(100)},
			map[string]string{"old/a.md": "\x00delete", "new/a.md": "\x00\n" + lines(100) + strings.Repeat("y\n", 20)},
			"counted changed lines 20 exceed max_lines 10 by 10"},
	}
	for _, c := range nulCases {
		t.Run("NUL byte: "+c.name, func(t *testing.T) {
			newRepo(t)
			base := map[string]string{".github/pr-size.json": lowConfig}
			for p, v := range c.base {
				base[p] = v
			}
			commit(t, base)
			commit(t, c.head)
			code, out, errs := runTool()
			if code != 1 || !strings.Contains(errs, c.want) || strings.Contains(errs, "max_files") {
				t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
			}
		})
	}
}

// The line count must not follow measurement policy the pull request's tree or
// the checkout's git config supplies: each case marks ordinary text edits
// binary (or routes them through a diff driver) and is over max_lines while
// under max_files; the tool must still count the lines and exit 1.
func TestRunLineCountIgnoresPRAndLocalDiffPolicy(t *testing.T) {
	text := lines(20) // two such files: 40 lines > 10, 2-3 files <= 3
	cases := []struct {
		name  string
		files map[string]string
		setup func(t *testing.T)
	}{
		{"gitattributes binary", map[string]string{".gitattributes": "* binary\n"}, nil},
		{"gitattributes -diff", map[string]string{".gitattributes": "*.txt -diff\n"}, nil},
		{"gitattributes diff driver", map[string]string{".gitattributes": "*.txt diff=hide\n"}, func(t *testing.T) {
			gitIn(t, "config", "diff.hide.binary", "true")
			gitIn(t, "config", "diff.hide.textconv", "true")
		}},
		{"nested gitattributes", map[string]string{"src/.gitattributes": "* -text -diff\n"}, nil},
		{"info/attributes", nil, func(t *testing.T) {
			writeFile(t, filepath.Join(".git", "info", "attributes"), "* binary\n")
		}},
		{"local core.attributesFile", nil, func(t *testing.T) {
			attrs := filepath.Join(t.TempDir(), "attrs")
			writeFile(t, attrs, "* binary\n")
			gitIn(t, "config", "core.attributesFile", attrs)
		}},
		{"local core.bigFileThreshold", nil, func(t *testing.T) {
			gitIn(t, "config", "core.bigFileThreshold", "1")
		}},
		{"local diff.external", nil, func(t *testing.T) {
			gitIn(t, "config", "diff.external", "true")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newRepo(t)
			commit(t, map[string]string{".github/pr-size.json": lowConfig, "src/a.txt": "a\n"})
			head := map[string]string{"src/a.txt": "a\n" + text, "src/b.txt": text}
			for p, v := range c.files {
				head[p] = v
			}
			commit(t, head)
			if c.setup != nil {
				c.setup(t)
			}
			code, out, errs := runTool()
			if code != 1 || !strings.Contains(errs, "exceed max_lines 10") || strings.Contains(errs, "max_files") {
				t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
			}
			if !strings.Contains(out, " 40 changed lines") && !strings.Contains(out, " 41 changed lines") {
				t.Errorf("lines not counted as text: %s", out)
			}
		})
	}
	t.Run("genuine binary and rename still hold under hostile config", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig, "old/r.txt": lines(30)})
		if err := os.MkdirAll("new", 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, "mv", "old/r.txt", "new/r.txt")
		commit(t, map[string]string{"bin.dat": "a\x00b\x00"})
		gitIn(t, "config", "diff.renames", "false")
		gitIn(t, "config", "core.bigFileThreshold", "1")
		code, out, errs := runTool()
		// the rename counts once with 0 lines; bin.dat counts its 1 real line
		if code != 0 || !strings.Contains(out, "counted: 2 files (max 3), 1 changed lines") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
}

// Numstat -z is the one source of path identity and line counts: path forms
// a human-readable patch header would confuse, and type changes, measure as
// numstat lists them, each path once.
func TestRunPathIdentityAndTypeChangesFromNumstat(t *testing.T) {
	t.Run("two renames with spaces whose patch headers would coincide", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig, "x": "one\n", "x b/y": "two\n"})
		if err := os.MkdirAll("y b", 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, "mv", "x", "y b/z")
		gitIn(t, "mv", "x b/y", "z")
		commit(t, nil)
		code, out, errs := runTool()
		if code != 0 || !strings.Contains(out, "counted: 2 files (max 3), 0 changed lines") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	symlinkCases := []struct {
		name, cfg, want string
	}{
		{"regular file to symlink, same blob", lowConfig, "counted: 1 files (max 3), 0 changed lines"},
		{"regular file to symlink, excluded path", `{"max_files": 3, "max_lines": 10, "exclude": ["t"]}`, "  excluded t (0 lines)"},
	}
	for _, c := range symlinkCases {
		t.Run(c.name, func(t *testing.T) {
			newRepo(t)
			commit(t, map[string]string{".github/pr-size.json": c.cfg, "t": "target"})
			if err := os.Remove("t"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", "t"); err != nil {
				t.Fatal(err)
			}
			commit(t, nil)
			code, out, errs := runTool()
			if code != 0 || !strings.Contains(out, c.want) || !strings.Contains(out, "PR size OK") {
				t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
			}
		})
	}
	t.Run("symlink to regular file with new content counts once", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		if err := os.Symlink("target", "t"); err != nil {
			t.Fatal(err)
		}
		commit(t, nil)
		if err := os.Remove("t"); err != nil {
			t.Fatal(err)
		}
		commit(t, map[string]string{"t": lines(3)})
		code, out, errs := runTool()
		if code != 0 || !strings.Contains(out, "counted: 1 files (max 3), 4 changed lines") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
}

// A NUL byte makes git call a file binary; the sealed repository's "* diff"
// must still count its real lines, whatever .gitattributes the pull request
// commits (at the root or nested) to mark it binary again.
func TestRunNULFilesCountRealLinesDespiteCommittedAttributes(t *testing.T) {
	for _, attrs := range []map[string]string{
		nil,
		{".gitattributes": "* -diff\n"},
		{".gitattributes": "* binary\n"},
		{".gitattributes": "* -diff -text\n", "src/.gitattributes": "*.md binary\n"},
	} {
		t.Run(fmt.Sprint(attrs), func(t *testing.T) {
			newRepo(t)
			base := map[string]string{".github/pr-size.json": `{"max_files": 3, "max_lines": 1000, "exclude": [".gitattributes", "src/.gitattributes"]}`, "src/a.md": "a\x00\n" + lines(4)}
			commit(t, base)
			head := map[string]string{"src/a.md": "a\x00\n" + lines(2) + "y\ny\ny\n", "src/b.dat": "\x00" + lines(5)}
			for p, v := range attrs {
				head[p] = v
			}
			commit(t, head)
			code, out, errs := runTool()
			// a.md: 3 added + 2 deleted; b.dat: 5 added (first line holds the NUL)
			if code != 0 || !strings.Contains(out, "counted: 2 files (max 3), 10 changed lines") {
				t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
			}
		})
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunBootstrapUsesHeadConfigWithNotice(t *testing.T) {
	t.Run("head config applies and notice is printed", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{"README": "r\n"})
		files := manyFiles("src", 6, 5)
		files[".github/pr-size.json"] = lowConfig
		commit(t, files)
		code, out, errs := runTool()
		// 6 src files + the config itself = 7 > 3
		if code != 1 || !strings.Contains(out, "NOTICE: base commit has no .github/pr-size.json") || !strings.Contains(errs, "max_files 3 by 4") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("head config passes a small diff", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{"README": "r\n"})
		commit(t, map[string]string{".github/pr-size.json": lowConfig})
		code, out, errs := runTool()
		if code != 0 || !strings.Contains(out, "NOTICE") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
	t.Run("invalid head config in bootstrap fails", func(t *testing.T) {
		newRepo(t)
		commit(t, map[string]string{"README": "r\n"})
		commit(t, map[string]string{".github/pr-size.json": `{`})
		if code, out, errs := runTool(); code == 0 || !strings.Contains(errs, "in head commit is invalid") || strings.Contains(out, "PR size OK") {
			t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
		}
	})
}
