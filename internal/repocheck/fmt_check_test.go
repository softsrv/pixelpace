package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const formattedGo = "package x\n\nfunc F() {}\n"

// runFmtCheck runs the repo's real `make fmt-check` against a temp tree holding
// the given files (name -> content) and returns its combined output and exit.
func runFmtCheck(t *testing.T, files map[string]string) (string, int) {
	t.Helper()
	for _, tool := range []string{"make", "gofmt"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH: %v", tool, err)
		}
	}
	makefile, err := filepath.Abs(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command("make", "-s", "-C", dir, "-f", makefile, "fmt-check").CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("make did not run: %v", err)
	}
	return string(out), ee.ExitCode()
}

func TestFmtCheckCleanTreeExitsZero(t *testing.T) {
	out, code := runFmtCheck(t, map[string]string{"a.go": formattedGo})
	if code != 0 {
		t.Fatalf("exit %d on a clean tree, output:\n%s", code, out)
	}
}

func TestFmtCheckNamesUnformattedFiles(t *testing.T) {
	out, code := runFmtCheck(t, map[string]string{
		"good.go": formattedGo,
		"bad.go":  "package x\nfunc   F( ) {}\n",
	})
	if code == 0 {
		t.Fatalf("exit 0 with an unformatted file, output:\n%s", out)
	}
	if !strings.Contains(out, "bad.go") {
		t.Errorf("output does not name bad.go:\n%s", out)
	}
	if strings.Contains(out, "good.go") {
		t.Errorf("output names the formatted file good.go:\n%s", out)
	}
}

func TestFmtCheckFailsWhenGofmtFails(t *testing.T) {
	out, code := runFmtCheck(t, map[string]string{
		"good.go":   formattedGo,
		"broken.go": "package x\nfunc (\n",
	})
	if code == 0 {
		t.Fatalf("exit 0 when a file does not parse, output:\n%s", out)
	}
	if !strings.Contains(out, "broken.go") {
		t.Errorf("output does not name broken.go:\n%s", out)
	}
}
