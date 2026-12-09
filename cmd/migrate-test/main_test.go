package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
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

// Claim 2.10: an address that does not answer fails within the connect
// timeout plus a margin. A fast refusal or "unreachable" also passes; only a
// run that outlasts the bound fails.
func TestRunConnectTimeoutBoundsUnreachableDatabase(t *testing.T) {
	dir := writeFiles(t, map[string]string{"000001_a.up.sql": "SELECT 1"})
	env := map[string]string{"TEST_DATABASE_URL": "postgres://u:p@10.255.255.1:5432/db"}

	start := time.Now()
	code, _, stderr := runWith([]string{"-dir", dir, "-connect-timeout", "1s"}, env)
	elapsed := time.Since(start)

	if code == 0 {
		t.Fatalf("exit 0 against an unreachable database; stderr=%q", stderr)
	}
	if !strings.Contains(stderr, "connect") {
		t.Fatalf("stderr %q is not a connect error", stderr)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("run took %s, want within 1s connect timeout plus margin", elapsed)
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
