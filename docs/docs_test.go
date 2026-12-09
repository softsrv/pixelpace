package docs_test

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func readDoc(t *testing.T, repo fs.FS, name string) string {
	t.Helper()
	data, err := fs.ReadFile(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// markdownBlocks separates fenced examples from prose so an example can't
// accidentally supply a section heading, table row, or link.
func markdownBlocks(doc string) (blocks []markdownBlock) {
	var marker, info string
	var lines []string
	flush := func(fenced bool) {
		blocks = append(blocks, markdownBlock{lines: lines, info: info, fenced: fenced})
		lines = nil
	}
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 && len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			rest := strings.TrimLeft(trimmed, trimmed[:1])
			run := trimmed[:len(trimmed)-len(rest)]
			if marker == "" && len(run) >= 3 {
				flush(false)
				marker, info = run, strings.TrimSpace(rest)
				continue
			}
			if marker != "" && strings.HasPrefix(run, marker) && strings.TrimSpace(rest) == "" {
				flush(true)
				marker, info = "", ""
				continue
			}
		}
		lines = append(lines, line)
	}
	if marker == "" {
		flush(false)
	}
	return blocks
}

type markdownBlock struct {
	lines  []string
	info   string
	fenced bool
}

func markdownSection(blocks []markdownBlock, heading string) (section []markdownBlock) {
	level := strings.IndexByte(heading, ' ')
	found := false
	for _, block := range blocks {
		if block.fenced {
			if found {
				section = append(section, block)
			}
			continue
		}
		for _, line := range block.lines {
			line = strings.TrimSpace(line)
			if found {
				if n := strings.IndexByte(line, ' '); n > 0 && n <= level && strings.Trim(line[:n], "#") == "" {
					return section
				}
				section = append(section, markdownBlock{lines: []string{line}})
			} else if line == heading {
				found = true
			}
		}
	}
	return section
}

func requiredPackageRows(repo fs.FS) (map[string]bool, error) {
	required := map[string]bool{
		"cmd/app": true, "web": true, "web/templates": true,
		"web/templates/partials": true, "web/static/js": true,
	}
	for _, root := range []string{"internal", "web"} {
		err := fs.WalkDir(repo, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && entry.Name() == "vendor" {
				return fs.SkipDir
			}
			if !entry.IsDir() && strings.HasSuffix(name, ".go") {
				required[path.Dir(name)] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return required, nil
}

var (
	packageHeader = regexp.MustCompile(`^\|\s*Package\s*\|\s*Purpose\s*\|$`)
	tableDivider  = regexp.MustCompile(`^\|\s*:?-+:?\s*\|\s*:?-+:?\s*\|$`)
	packageRow    = regexp.MustCompile("^\\|\\s*`([^`]+)`\\s*\\|.+\\|$")
)

func checkPackageRows(repo fs.FS, claude string) error {
	required, err := requiredPackageRows(repo)
	if err != nil {
		return err
	}
	var lines []string
	for _, block := range markdownSection(markdownBlocks(claude), "### Key packages") {
		if !block.fenced {
			lines = append(lines, block.lines...)
		} else {
			lines = append(lines, "")
		}
	}
	for i := 0; i+1 < len(lines); i++ {
		if !packageHeader.MatchString(lines[i]) || !tableDivider.MatchString(lines[i+1]) {
			continue
		}
		for _, line := range lines[i+2:] {
			if !strings.HasPrefix(line, "|") {
				break
			}
			if row := packageRow.FindStringSubmatch(line); row != nil {
				delete(required, strings.TrimSuffix(row[1], "/"))
			}
		}
		break
	}
	if len(required) != 0 {
		return fmt.Errorf("CLAUDE.md Key packages table is missing rows for %v", required)
	}
	return nil
}

func TestKeyPackageRows(t *testing.T) {
	repo := os.DirFS("..")
	claude := readDoc(t, repo, "CLAUDE.md")
	if err := checkPackageRows(repo, claude); err != nil {
		t.Fatal(err)
	}

	const surface = "web/templates/partials"
	for _, tc := range []struct{ name, replacement string }{
		{"missing row", ""},
		{"prose only", "\nThis is `" + surface + "`.\n"},
		{"description cell only", "| Shared fragments | `" + surface + "` |"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := regexp.MustCompile("(?m)^\\| `" + surface + "` \\|[^\\n]*\\n")
			if !row.MatchString(claude) {
				t.Fatal("expected the real package row to mutate")
			}
			changed := row.ReplaceAllString(claude, "")
			if strings.HasPrefix(tc.replacement, "|") {
				changed = row.ReplaceAllString(claude, tc.replacement+"\n")
			} else {
				changed += tc.replacement
			}
			if err := checkPackageRows(repo, changed); err == nil || !strings.Contains(err.Error(), surface) {
				t.Fatalf("want a missing row for %s, got %v", surface, err)
			}
		})
	}
	t.Run("new nested Go package", func(t *testing.T) {
		const nested = "internal/future/nested"
		fixture := fstest.MapFS{
			nested + "/doc.go": {Data: []byte("package nested\n")},
			"web":             {Mode: fs.ModeDir},
		}
		if err := checkPackageRows(fixture, claude); err == nil || !strings.Contains(err.Error(), nested) {
			t.Fatalf("want a missing row for %s, got %v", nested, err)
		}
	})
}
