package repocheck

import (
	"fmt"
	"strings"
	"testing"
)

// Claim 4.3: one negative fixture per download form, each in a script the
// tree walk finds; the violation names the file.

const fetchViolation = "downloads outside " + fetchHelper

func TestScanFetchRefusesEveryDownloadOutsideTheHelper(t *testing.T) {
	for _, tc := range []struct{ name, file, src, want string }{
		{"curl -o", "scripts/it.sh", "curl -o x https://example.com/x\n", "scripts/it.sh:1 " + fetchViolation + ": runs curl"},
		{"env curl", "scripts/it.sh", "env curl https://example.com/x\n", "runs curl"},
		{"sh -c curl", "scripts/it.sh", "sh -c 'curl https://example.com/x'\n", "runs curl"},
		{"command curl by a path", "scripts/it.sh", "command /usr/bin/curl -O \"$U\"\n", "runs curl"},
		{"wget", "scripts/it.sh", "wget -q \"$U\"\n", "runs wget"},
		{"dev tcp to a remote host", "scripts/it.sh", "exec 3<>/dev/tcp/example.com/80\n", `opens /dev/tcp to the host "example.com"`},
		{"dev tcp to a variable host", "scripts/it.sh", "exec 3<>/dev/tcp/$host/80\n", `opens /dev/tcp to the host "$host"`},
		{"dev udp to a remote host", "scripts/it.sh", "echo x >/dev/udp/10.0.0.1/53\n", `opens /dev/udp to the host "10.0.0.1"`},
		{"go install behind env", "scripts/it.sh", "env GOBIN=x go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1\n", "runs go install"},
		{"go install module path", "scripts/it.sh", "env GOBIN=x go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1\n", "names the module path github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1"},
		{"go get", "scripts/it.sh", "go get example.com/x\n", "runs go get"},
		{"go run a module path", "scripts/it.sh", "go run github.com/sqlc-dev/sqlc/cmd/sqlc generate\n", "names the module path github.com/sqlc-dev/sqlc/cmd/sqlc"},
		{"apt-get", "scripts/it.sh", "apt-get install -y x\n", "runs apt-get"},
		{"brew", "scripts/it.sh", "brew install x\n", "runs brew"},
		{"python one-liner", "scripts/it.sh", "python3 -c \"import urllib.request as u; u.urlretrieve('https://example.com/x', 'x')\"\n", "runs python3"},
		{"python one-liner URL", "scripts/it.sh", "python3 -c \"import urllib.request as u; u.urlretrieve('https://example.com/x', 'x')\"\n", "the URL https://example.com/x"},
		{"a second URL after the helper call", "scripts/it.sh", "fetch_verified \"https://example.com/a\" \"$d\" \"$sha\" \"https://example.com/b\"\n", "the URL https://example.com/b"},
		{"a URL after || true", "scripts/it.sh", "fetch_verified \"https://example.com/a\" \"$d\" \"$sha\" || true \"https://example.com/b\"\n", "the URL https://example.com/b"},
		{"a URL in an echo", "scripts/it.sh", "echo \"see https://example.com/x\"\n", "the URL https://example.com/x"},
		{"a pin mixed with a command", "scripts/it.sh", "U=https://example.com/x sh get\n", "the URL https://example.com/x"},
		{"unpinned curl pipe sh anywhere", "tools/get.sh", "curl -sSL https://example.com/install.sh | sh\n", "tools/get.sh:1 " + fetchViolation + ": runs curl"},
		{"unverified URL on a deny-listed tool", "tools/dl.sh", "aria2c https://example.com/x\n", "tools/dl.sh:1 " + fetchViolation + ": runs aria2c"},
		{"a helper copy elsewhere", "tools/fetch-verified.sh", "fetch_verified() { curl -o \"$2\" \"$1\"; }\n", "tools/fetch-verified.sh:1 " + fetchViolation + ": runs curl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantViolation(t, scriptsRepo(map[string]string{tc.file: tc.src}), tc.want)
		})
	}
}

// Claim 4.3: a download in a CI recipe is found in Make's dry-run text.
func TestScanFetchReadsMakesDryRun(t *testing.T) {
	for _, tc := range []struct{ name, mk, want string }{
		{"curl in a recipe", "it:\n\tcurl -o x https://example.com/x\n", "Make's dry-run line:1 " + fetchViolation + ": runs curl"},
		{"go install with a make variable", "V := v1\nit:\n\tgo install x@$(V)\n", "runs go install"},
		{"go install with an unset variable", "it:\n\tgo install x@$(V)\n", "runs go install"},
		{"a URL through a variable", "U := https://example.com/x\nit:\n\twget $(U)\n", "runs wget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantViolation(t, fixtureRepo("it", tc.mk, nil), tc.want)
		})
	}
}

// Claims 4.2 and 4.3: every scan reads logical commands, so a command wrapped
// with a backslash-newline is read whole, in a shell file and in what Make
// prints for a recipe (Make keeps the backslash-newline in -n output). Each
// violation names the command's first line.
func TestScansJoinContinuedCommands(t *testing.T) {
	for _, tc := range []struct{ name, file, src, want string }{
		{"go install split after go", "tools/setup.sh", "x=1\ngo \\\n  install ./cmd/tool\n", "tools/setup.sh:2 " + fetchViolation + ": runs go install"},
		{"go get split", "tools/setup.sh", "go \\\n\tget \\\n\t./...\n", "tools/setup.sh:1 " + fetchViolation + ": runs go get"},
		{"module path after a continued go run", "tools/setup.sh", "go run \\\n  github.com/x/y/cmd/z\n", "tools/setup.sh:1 " + fetchViolation + ": names the module path github.com/x/y/cmd/z"},
		{"psql split from its env prefix", "tools/db.sh", "PGPASSWORD=x \\\n  psql -c x\n", "tools/db.sh:1 runs psql"},
		{"docker split from sudo", "tools/db.sh", "sudo \\\n  docker run x\n", "tools/db.sh:1 runs docker outside"},
		{"bare make split from env", "tools/db.sh", "env \\\n  make hidden\n", "tools/db.sh:1 runs a bare `make`"},
		{"a second URL on a continued helper call", "tools/dl.sh", "fetch_verified \"https://example.com/a\" \\\n  \"$d\" \"$sha\" \\\n  \"https://example.com/b\"\n", "tools/dl.sh:1 " + fetchViolation + ": the URL https://example.com/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantViolation(t, scriptsRepo(map[string]string{tc.file: tc.src}), tc.want)
		})
	}
	for _, tc := range []struct{ name, mk, want string }{
		{"go install split in a recipe", "it:\n\tgo \\\n\t  install ./cmd/tool\n", "Make's dry-run line:1 " + fetchViolation + ": runs go install"},
		{"psql split in a recipe", "it:\n\t@true; \\\n\tpsql -c x\n", "Make's dry-run line 1 runs psql"},
		{"bare make split in a recipe", "it:\n\t@true && \\\n\tmake hidden\nhidden:\n\t@:\n", "runs a bare `make`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantViolation(t, fixtureRepo("it", tc.mk, nil), tc.want)
		})
	}
	// A backslash closing a comment does not continue it into code, and an
	// escaped backslash does not continue a line.
	wantClean(t, scriptsRepo(map[string]string{"tools/ok.sh": "# go \\\necho install\necho a\\\\\necho done\n"}))
}

func TestCodeLinesJoinsContinuations(t *testing.T) {
	lines, numbers := codeLines("a \\\nb\n# c \\\nd\ne\\\\\nf \\\n")
	got := strings.Join(lines, "|")
	if got != "a b|d|e\\\\|f " || fmt.Sprint(numbers) != "[1 4 5 6]" {
		t.Fatalf("codeLines = %q %v", got, numbers)
	}
}

// Claim 4.3: what the helper rule allows stays clean: pins, the helper call
// by its path or function, the loopback port probe, a local socket URL, and
// the helper itself at its exact path. No directory is skipped by name: a
// script under node_modules is scanned like any other.
func TestScanFetchAllowsPinsTheHelperAndLoopback(t *testing.T) {
	clean := "# curl and wget named in a comment are not run\n" +
		"PG_URL=\"https://repo.example.org/pg-${V}.jar\"\n" +
		"export TEST_DATABASE_URL=\"postgres://postgres@127.0.0.1:${p}/postgres?sslmode=disable\"\n" +
		"fetch_verified \"$PG_URL\" \"$cache/pg.jar\" \"$PG_SHA\" || return $?\n" +
		"fetch_verified \"https://example.com/a\" \"$d\" \"$sha\"\n" +
		"./scripts/fetch-verified.sh \"https://example.com/a\" \"$d\" \"$sha\" || exit 1\n" +
		"if ! (exec 3<>\"/dev/tcp/127.0.0.1/$port\") 2>/dev/null; then :; fi\n" +
		"exec 3<>/dev/tcp/localhost/80\n" +
		"DOCKER_HOST=\"unix://$d/no.sock\" \"$@\"\n" +
		"go run ./cmd/migrate-test -timeout 10s\n"
	wantClean(t, scriptsRepo(map[string]string{"scripts/it.sh": clean}))
	wantClean(t, scriptsRepo(map[string]string{fetchHelper: "curl --fail --output \"$partial\" \"$url\"\n"}))
	wantViolation(t, scriptsRepo(map[string]string{"node_modules/x/get.sh": "curl -sSL https://example.com/x | sh\n"}), "node_modules/x/get.sh:1 downloads outside")
	wantClean(t, fixtureRepo("it", "U := https://example.com/x\nit:\n\t./scripts/fetch-verified.sh \"$(U)\" d 0\n", nil))
}

// The free_port probe of scripts/local-services.sh, exactly as written there.
func TestDevNetHostOK(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "localhost": true, "example.com": false, "$host": false, "127.0.0.2": false, "": false} {
		if got := devNetHostOK(host); got != want {
			t.Errorf("devNetHostOK(%q) = %v, want %v", host, got, want)
		}
	}
	if vs := scanFetchText("x.sh", `    if ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then`); len(vs) != 0 {
		t.Errorf("the free_port probe is flagged: %v", vs)
	}
}
