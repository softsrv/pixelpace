package docs_test

import (
	"fmt"
	"io/fs"
	"net/url"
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
			"web":              {Mode: fs.ModeDir},
		}
		if err := checkPackageRows(fixture, claude); err == nil || !strings.Contains(err.Error(), nested) {
			t.Fatalf("want a missing row for %s, got %v", nested, err)
		}
	})
}

// These are the repository's citation forms. Standalone ADR-0007 (used as
// hypothetical notation in the agent handbook) is not a citation.
var (
	decisionCitation = regexp.MustCompile(`(?i)\b(decision|ADR)[ \t]+` + "`?" + `([A-Z]*[0-9]+)\b`)
	adrFilename      = regexp.MustCompile(`(?i)^([A-Z]*[0-9]+)(?:-[^/]+)?\.md$`)
	inlineLink       = regexp.MustCompile(`!?\[[^\]]*\]\(\s*<?([^\s>)]+)>?(?:\s+"[^"]*")?\s*\)`)
	linkDefinition   = regexp.MustCompile(`(?m)^ {0,3}\[[^\]\n]+\]:[ \t]*<?([^\s>]+)>?`)
)

// localMarkdownTarget resolves a repository-relative or relative Markdown URL.
// External URLs and links within the current page are not file targets.
func localMarkdownTarget(source, dest string) (string, *url.URL) {
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "" {
		return "", nil
	}
	if strings.HasPrefix(u.Path, "/") {
		return path.Clean(strings.TrimLeft(u.Path, "/")), u
	}
	return path.Join(path.Dir(source), u.Path), u
}

func decisionKey(id string) string {
	if normalized := strings.TrimLeft(id, "0"); normalized != "" {
		return strings.ToUpper(normalized)
	}
	return "0"
}

func checkDecisionCitations(repo fs.FS) error {
	adrs, err := fs.ReadDir(repo, "docs/adr")
	if err != nil {
		return err
	}
	ids := make(map[string]bool)
	for _, entry := range adrs {
		if match := adrFilename.FindStringSubmatch(entry.Name()); !entry.IsDir() && match != nil {
			ids[decisionKey(match[1])] = true
		}
	}
	return fs.WalkDir(repo, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// Skip third-party Markdown and local build/tool output, not docs.
			switch {
			case entry.Name() == "vendor", name == ".git", name == ".local", name == "bin", name == "tmp":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(path.Ext(name), ".md") {
			return nil
		}
		data, err := fs.ReadFile(repo, name)
		if err != nil {
			return err
		}
		for _, block := range markdownBlocks(string(data)) {
			if block.fenced {
				continue
			}
			prose := strings.Join(block.lines, "\n")
			links := append(inlineLink.FindAllStringSubmatch(prose, -1), linkDefinition.FindAllStringSubmatch(prose, -1)...)
			for _, match := range links {
				if strings.HasPrefix(match[0], "!") {
					continue
				}
				target, _ := localMarkdownTarget(name, match[1])
				if !strings.HasPrefix(target, "docs/adr/") {
					continue
				}
				if info, err := fs.Stat(repo, target); err != nil || !info.Mode().IsRegular() {
					return fmt.Errorf("%s: ADR link does not resolve to a file: %s", name, target)
				}
			}
			for _, match := range decisionCitation.FindAllStringSubmatch(prose, -1) {
				if !ids[decisionKey(match[2])] {
					return fmt.Errorf("%s: unresolved decision citation %q (see docs/adr)", name, match[0])
				}
			}
		}
		return nil
	})
}

func TestDecisionCitations(t *testing.T) {
	repo := os.DirFS("..")
	if err := checkDecisionCitations(repo); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, citation, want string }{
		{"former U1 reference", "(decision U1)", "decision U1"},
		{"missing ADR number", "See ADR 0099.", "ADR 0099"},
		{"missing ADR link", "See [ADR 0001](../adr/0001-missing.md).", "docs/adr/0001-missing.md"},
		{"valid references", "See ADR 0001, ADR 0002, ADR 0003 and [ADR 0004](../adr/0004-keep-race-type-wire-names.md).", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := fstest.MapFS{
				"docs/guides/note.md":          {Data: []byte(tc.citation)},
				"web/static/js/vendor/nope.md": {Data: []byte("(decision U999) and [missing](/docs/adr/0999-nope.md)")},
			}
			adrs, err := fs.ReadDir(repo, "docs/adr")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range adrs {
				if !entry.IsDir() {
					name := path.Join("docs/adr", entry.Name())
					fixture[name] = &fstest.MapFile{Data: []byte(readDoc(t, repo, name))}
				}
			}
			err = checkDecisionCitations(fixture)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "docs/guides/note.md") {
				t.Fatalf("want an unresolved citation %q in the note, got %v", tc.want, err)
			}
		})
	}
}

const nodeTestGlob = "web/static/js/*.test.mjs"

var nodeSuiteLine = regexp.MustCompile(`^node[ \t]+--test[ \t]+` + regexp.QuoteMeta(nodeTestGlob) + `([ \t]+#.*)?$`)

func checkJavaScriptTestCommand(repo fs.FS, claude string) error {
	files, err := fs.Glob(repo, nodeTestGlob)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no JavaScript test files match %s", nodeTestGlob)
	}
	for _, block := range markdownSection(markdownBlocks(claude), "## Commands") {
		if !block.fenced {
			continue
		}
		switch block.info {
		case "", "bash", "sh", "shell", "zsh":
			for _, line := range block.lines {
				if nodeSuiteLine.MatchString(strings.TrimSpace(line)) {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("CLAUDE.md Commands is missing a shell example for node --test %s", nodeTestGlob)
}

func TestJavaScriptTestCommand(t *testing.T) {
	repo := os.DirFS("..")
	claude := readDoc(t, repo, "CLAUDE.md")
	if err := checkJavaScriptTestCommand(repo, claude); err != nil {
		t.Fatal(err)
	}
	const invocation = "node --test " + nodeTestGlob
	files, err := fs.Glob(repo, nodeTestGlob)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, replacement, appendDoc string }{
		{"removed", "", ""},
		{"one file", "node --test " + files[0], ""},
		{"prose only", "", "\nRun `" + invocation + "` to test.\n"},
		{"another section only", "", "\n## Other section\n\n```bash\n" + invocation + "\n```\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.ReplaceAll(claude, invocation, tc.replacement)
			if tc.name == "prose only" {
				changed = strings.Replace(changed, "## Commands\n", "## Commands\n"+tc.appendDoc, 1)
			} else {
				changed += tc.appendDoc
			}
			if err := checkJavaScriptTestCommand(repo, changed); err == nil || !strings.Contains(err.Error(), "CLAUDE.md Commands") {
				t.Fatalf("want a missing suite command, got %v", err)
			}
		})
	}
}

const architectureDoc = "docs/architecture.md"

var diagramHeadings = []string{"## Room and race lifecycle", "## Telemetry path"}

func checkArchitectureDiagrams(repo fs.FS, claude string) error {
	// A page link reaches both diagrams. Alternatively, links can point to
	// the two diagram headings individually.
	var pageLinked bool
	fragments := make(map[string]bool)
	for _, block := range markdownSection(markdownBlocks(claude), "## Architecture") {
		if block.fenced {
			continue
		}
		for _, match := range inlineLink.FindAllStringSubmatch(strings.Join(block.lines, "\n"), -1) {
			if strings.HasPrefix(match[0], "!") {
				continue
			}
			target, u := localMarkdownTarget("CLAUDE.md", match[1])
			if target == architectureDoc {
				if u.Fragment == "" {
					pageLinked = true
				}
				fragments[u.Fragment] = true
			}
		}
	}
	for _, heading := range diagramHeadings {
		fragment := strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(heading, "## ")), " ", "-")
		if !pageLinked && !fragments[fragment] {
			return fmt.Errorf("CLAUDE.md Architecture is missing a link to %s for %s", architectureDoc, heading)
		}
	}
	data, err := fs.ReadFile(repo, architectureDoc)
	if err != nil {
		return fmt.Errorf("CLAUDE.md Architecture link to %s: %w", architectureDoc, err)
	}
	blocks := markdownBlocks(string(data))
	for _, heading := range diagramHeadings {
		if !hasMermaidDiagram(markdownSection(blocks, heading)) {
			return fmt.Errorf("%s: %s is missing a non-empty Mermaid diagram", architectureDoc, heading)
		}
	}
	return nil
}

func hasMermaidDiagram(section []markdownBlock) bool {
	for _, block := range section {
		if block.fenced && block.info == "mermaid" {
			for _, line := range block.lines {
				line = strings.TrimSpace(line)
				if line != "" && !strings.HasPrefix(line, "%%") {
					return true
				}
			}
		}
	}
	return false
}

func TestArchitectureDiagrams(t *testing.T) {
	repo := os.DirFS("..")
	claude := readDoc(t, repo, "CLAUDE.md")
	if err := checkArchitectureDiagrams(repo, claude); err != nil {
		t.Fatal(err)
	}
	doc := readDoc(t, repo, architectureDoc)
	for _, heading := range diagramHeadings {
		for _, tc := range []struct{ name, replacement string }{
			{"removed", ""},
			{"empty", "```mermaid\n  \n```"},
		} {
			t.Run(heading+"/"+tc.name, func(t *testing.T) {
				diagram := regexp.MustCompile(regexp.QuoteMeta(heading) + "\n\n(```mermaid\n(?s:.*?)\n```)")
				match := diagram.FindStringSubmatchIndex(doc)
				if match == nil {
					t.Fatal("expected the real diagram to mutate")
				}
				changed := doc[:match[2]] + tc.replacement + doc[match[3]:]
				fixture := fstest.MapFS{architectureDoc: {Data: []byte(changed)}}
				if err := checkArchitectureDiagrams(fixture, claude); err == nil || !strings.Contains(err.Error(), heading+" is missing a non-empty Mermaid diagram") {
					t.Fatalf("want a missing diagram for %s, got %v", heading, err)
				}
			})
		}
	}
	t.Run("dangling architecture link", func(t *testing.T) {
		changed := strings.ReplaceAll(claude, "("+architectureDoc+")", "(docs/missing-architecture.md)")
		if err := checkArchitectureDiagrams(repo, changed); err == nil || !strings.Contains(err.Error(), "missing a link") {
			t.Fatalf("want a missing architecture link, got %v", err)
		}
	})
	t.Run("missing linked document", func(t *testing.T) {
		if err := checkArchitectureDiagrams(fstest.MapFS{}, claude); err == nil || !strings.Contains(err.Error(), "Architecture link to "+architectureDoc) {
			t.Fatalf("want an unreachable architecture document, got %v", err)
		}
	})
}
