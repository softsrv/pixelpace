package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runWith(args []string, env map[string]string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, func(k string) string { return env[k] }, &out, &errb)
	return code, out.String(), errb.String()
}

// Claim 2.1 (listing half): only *.up.sql files, ascending by file name.
func TestMigrationFilesListsOnlyUpFilesInOrder(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"000010_late.up.sql":     "",
		"000002_b.up.sql":        "",
		"000002_b.down.sql":      "",
		"000001_a.up.sql":        "",
		"000001_a.down.sql":      "",
		"README.md":              "",
		"000003_c.up.sql.bak":    "",
		"up.sql":                 "",
		"000004_dir.up.sql.d.up": "",
	})
	if err := os.Mkdir(filepath.Join(dir, "000005_subdir.up.sql"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := migrationFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, filepath.Base(p))
	}
	want := []string{"000001_a.up.sql", "000002_b.up.sql", "000010_late.up.sql"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("migrationFiles = %v, want %v", names, want)
	}
}

// Claim 2.3: both refusals name their cause, exit non-zero, and open no
// connection even when the URL points at a live listener.
func TestRunRefusesBeforeAnyConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener: %v", err)
	}
	defer func() {
		if err := ln.Close(); err != nil {
			t.Logf("closing listener: %v", err)
		}
	}()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			// The listener only counts connections; a close error is moot.
			_ = c.Close()
		}
	}()
	dsn := "postgres://u:p@" + ln.Addr().String() + "/db?sslmode=disable"

	upDir := writeFiles(t, map[string]string{"000001_a.up.sql": "SELECT 1"})
	emptyDir := writeFiles(t, map[string]string{"000001_a.down.sql": "SELECT 1", "notes.txt": ""})

	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		mentions string
	}{
		{"unset url", []string{"-dir", upDir}, map[string]string{}, "TEST_DATABASE_URL"},
		{"empty url", []string{"-dir", upDir}, map[string]string{"TEST_DATABASE_URL": ""}, "TEST_DATABASE_URL"},
		{"dir without up file", []string{"-dir", emptyDir}, map[string]string{"TEST_DATABASE_URL": dsn}, emptyDir},
		{"missing dir", []string{"-dir", filepath.Join(upDir, "nope")}, map[string]string{"TEST_DATABASE_URL": dsn}, "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runWith(tc.args, tc.env)
			if code == 0 {
				t.Fatalf("exit 0, want non-zero; stderr=%q", stderr)
			}
			if !strings.Contains(stderr, tc.mentions) {
				t.Fatalf("stderr %q does not name %q", stderr, tc.mentions)
			}
		})
	}
	time.Sleep(100 * time.Millisecond) // let a stray accept register
	if n := accepted.Load(); n != 0 {
		t.Fatalf("migrator opened %d connection(s) while refusing", n)
	}
}

// Claim 2.10: a server that accepts TCP but never sends the PostgreSQL
// handshake must not hang the run: it fails with a connect error within the
// connect timeout plus a margin. The listener must have accepted, so a fast
// refusal cannot pass, and the test has its own deadline so an unbounded
// connect fails it rather than hanging it.
func TestRunConnectTimeoutBoundsStalledHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("no loopback listener: %v", err)
	}
	defer func() {
		if err := ln.Close(); err != nil {
			t.Logf("closing listener: %v", err)
		}
	}()
	var accepted atomic.Int32
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			mu.Lock()
			held = append(held, c) // hold it open, read nothing, answer nothing
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			if err := c.Close(); err != nil {
				t.Logf("closing held connection: %v", err)
			}
		}
	}()

	dir := writeFiles(t, map[string]string{"000001_a.up.sql": "SELECT 1"})
	env := map[string]string{"TEST_DATABASE_URL": "postgres://u:p@" + ln.Addr().String() + "/db?sslmode=disable"}

	type result struct {
		code    int
		stderr  string
		elapsed time.Duration
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		code, _, stderr := runWith([]string{"-dir", dir, "-connect-timeout", "1s"}, env)
		done <- result{code, stderr, time.Since(start)}
	}()

	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("migrator still connecting after 10s with -connect-timeout 1s: the connect is unbounded")
	}
	if accepted.Load() == 0 {
		t.Fatalf("the stalled listener never accepted a connection; the run did not reach the handshake (stderr=%q)", r.stderr)
	}
	if r.code == 0 {
		t.Fatalf("exit 0 against a server that never answers; stderr=%q", r.stderr)
	}
	if !strings.Contains(r.stderr, "connect") {
		t.Fatalf("stderr %q is not a connect error", r.stderr)
	}
	if r.elapsed < 900*time.Millisecond {
		t.Fatalf("run ended after %s, before the 1s connect timeout: it failed for another reason (stderr=%q)", r.elapsed, r.stderr)
	}
	if r.elapsed > 4*time.Second {
		t.Fatalf("run took %s, want within the 1s connect timeout plus margin", r.elapsed)
	}
}

// The freshness rule (finding env-retry-reapplies-nonrepeatable-migrations):
// an empty target passes; any existing relation refuses, naming the schema
// and telling the operator to supply a fresh database.
func TestRefuseMigrated(t *testing.T) {
	if err := refuseMigrated("public", nil); err != nil {
		t.Fatalf("empty schema refused: %v", err)
	}
	for _, existing := range [][]string{
		{"users"},
		{"a", "b", "c", "d", "e", "f", "schema_migrations"},
	} {
		err := refuseMigrated("public", existing)
		if err == nil {
			t.Fatalf("existing %v: not refused", existing)
		}
		for _, want := range []string{`"public"`, existing[0], "fresh", "never drops"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("existing %v: error %q does not mention %q", existing, err, want)
			}
		}
	}
}

func TestRunRejectsNonPositiveTimeouts(t *testing.T) {
	dir := writeFiles(t, map[string]string{"000001_a.up.sql": "SELECT 1"})
	env := map[string]string{"TEST_DATABASE_URL": "postgres://u:p@127.0.0.1:1/db"}
	for _, args := range [][]string{
		{"-dir", dir, "-timeout", "0s"},
		{"-dir", dir, "-connect-timeout", "-1s"},
	} {
		if code, _, stderr := runWith(args, env); code == 0 || !strings.Contains(stderr, "timeout") {
			t.Fatalf("args %v: code=%d stderr=%q", args, code, stderr)
		}
	}
}
