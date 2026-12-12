package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
		{"plain", "3\t1\ta.go\x002\t0\tb/c.go\x00", []FileStat{{"a.go", 4, false}, {"b/c.go", 2, false}}},
		{"binary", "-\t-\timg.png\x00", []FileStat{{"img.png", 0, true}}},
		{"rename once under new path", "5\t2\t\x00old/a.go\x00new/a.go\x001\t1\tb.go\x00", []FileStat{{"new/a.go", 7, false}, {"b.go", 2, false}}},
		{"pure rename", "0\t0\t\x00a\x00b\x00", []FileStat{{"b", 0, false}}},
		{"tab in path", "1\t1\ta\tb.go\x00", []FileStat{{"a\tb.go", 2, false}}},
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
		{"at both bounds", []FileStat{{"a", 6, false}, {"b", 4, false}}, 2, 10, 0, nil},
		{"one file over", []FileStat{{"a", 1, false}, {"b", 1, false}, {"c", 1, false}}, 3, 3, 0, []string{"counted files 3 exceed max_files 2 by 1"}},
		{"one line over", []FileStat{{"a", 6, false}, {"b", 5, false}}, 2, 11, 0, []string{"counted changed lines 11 exceed max_lines 10 by 1"}},
		{"both over", []FileStat{{"a", 20, false}, {"b", 1, false}, {"c", 1, false}}, 3, 22, 0, []string{"max_files 2 by 1", "max_lines 10 by 12"}},
		{"binary is a file with zero lines", []FileStat{{"a", 0, true}, {"b", 0, true}, {"c", 0, true}}, 3, 0, 0, []string{"max_files 2 by 1"}},
		{"only excluded passes", []FileStat{{"gen/a", 9999, false}, {"gen/b", 0, true}, {"gen/c", 5, false}}, 0, 0, 3, nil},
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
	// counted: new/a.txt (rename, 0 lines), bin1, bin2, go.sum.go = 4 files > 3
	if code != 1 || !strings.Contains(errs, "counted files 4 exceed max_files 3 by 1") {
		t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errs)
	}
	for _, w := range []string{"counted: 4 files (max 3), 1 changed lines", "excluded: 2 files, 5700 changed lines", "excluded gen/big (5000 lines)", "excluded go.sum (700 lines)"} {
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
