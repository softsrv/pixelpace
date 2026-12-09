//go:build integration

package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// scratchSchema creates an empty schema in the TEST_DATABASE_URL database and
// returns an admin connection plus a URL whose search_path is that schema, so
// the migrator under test never touches the migrated public schema the other
// integration tests rely on. It skips like the repo's other integration tests
// when no database is configured.
func scratchSchema(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Skipf("database unreachable: %v", err)
	}
	schema := "migrate_test_" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "_")
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("TEST_DATABASE_URL is not a URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return admin, u.String()
}

func tableExists(t *testing.T, admin *pgx.Conn, schema, table string) bool {
	t.Helper()
	var n int
	err := admin.QueryRow(context.Background(),
		"SELECT count(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2",
		schema, table).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func schemaOf(t *testing.T) string {
	return "migrate_test_" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "_")
}

// Claim 2.1: every up file applied in ascending order, nothing else.
func TestApplyRunsUpFilesInAscendingOrderOnly(t *testing.T) {
	admin, dsn := scratchSchema(t)
	// Written out of order; a lexical sort must still apply a, b, c. The
	// down file and the stray file would add rows/tables if they were run.
	dir := writeFiles(t, map[string]string{
		"000003_c.up.sql":   "INSERT INTO applied_log (name) VALUES ('c');",
		"000001_a.up.sql":   "CREATE TABLE applied_log (n serial PRIMARY KEY, name text NOT NULL); INSERT INTO applied_log (name) VALUES ('a');",
		"000002_b.up.sql":   "INSERT INTO applied_log (name) VALUES ('b'); INSERT INTO applied_log (name) VALUES ('b2');",
		"000002_b.down.sql": "INSERT INTO applied_log (name) VALUES ('down');",
		"000004_x.sql":      "CREATE TABLE stray_table (id int);",
	})

	code, stdout, stderr := runWith([]string{"-dir", dir}, map[string]string{"TEST_DATABASE_URL": dsn})
	if code != 0 {
		t.Fatalf("exit %d, stderr=%q", code, stderr)
	}

	rows, err := admin.Query(context.Background(), "SELECT name FROM "+schemaOf(t)+".applied_log ORDER BY n")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a,b,b2,c" {
		t.Fatalf("applied rows = %v, want a,b,b2,c", got)
	}
	if tableExists(t, admin, schemaOf(t), "stray_table") {
		t.Fatal("a non-.up.sql file was applied")
	}
	if !strings.Contains(stdout, "000003_c.up.sql") {
		t.Fatalf("stdout %q does not report the last file", stdout)
	}
}

// Claim 2.2: the middle file fails; the run names it, exits non-zero, and the
// third file has no effect. The failing file's own earlier statements are
// rolled back too.
func TestApplyStopsAtFirstFailingFile(t *testing.T) {
	admin, dsn := scratchSchema(t)
	dir := writeFiles(t, map[string]string{
		"000001_first.up.sql":  "CREATE TABLE first_table (id int);",
		"000002_broken.up.sql": "CREATE TABLE broken_partial (id int); INSERT INTO no_such_table VALUES (1);",
		"000003_third.up.sql":  "CREATE TABLE third_table (id int);",
	})

	code, _, stderr := runWith([]string{"-dir", dir}, map[string]string{"TEST_DATABASE_URL": dsn})
	if code == 0 {
		t.Fatal("exit 0 although a migration failed")
	}
	if !strings.Contains(stderr, "000002_broken.up.sql") {
		t.Fatalf("stderr %q does not name the failing file", stderr)
	}
	if !tableExists(t, admin, schemaOf(t), "first_table") {
		t.Fatal("the file before the failure was not applied")
	}
	if tableExists(t, admin, schemaOf(t), "third_table") {
		t.Fatal("a file after the failing one was applied")
	}
	if tableExists(t, admin, schemaOf(t), "broken_partial") {
		t.Fatal("the failing file's earlier statement was committed")
	}
}

// Claim 2.4: a file running past the per-file timeout fails the run naming
// it, within the bound plus a margin, and leaves no committed effect, even
// after the server's sleep would have finished.
func TestApplyEnforcesPerFileTimeout(t *testing.T) {
	admin, dsn := scratchSchema(t)
	const sleepSeconds = 3
	dir := writeFiles(t, map[string]string{
		"000001_slow.up.sql": "CREATE TABLE slow_effect (id int); SELECT pg_sleep(3);",
	})

	start := time.Now()
	code, _, stderr := runWith([]string{"-dir", dir, "-timeout", "1s"}, map[string]string{"TEST_DATABASE_URL": dsn})
	elapsed := time.Since(start)

	if code == 0 {
		t.Fatal("exit 0 although the file exceeded its timeout")
	}
	if !strings.Contains(stderr, "000001_slow.up.sql") {
		t.Fatalf("stderr %q does not name the slow file", stderr)
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("run took %s, want about the 1s timeout (sleep was %ds)", elapsed, sleepSeconds)
	}
	time.Sleep((sleepSeconds + 1) * time.Second)
	if tableExists(t, admin, schemaOf(t), "slow_effect") {
		t.Fatal("the timed-out file's changes were committed")
	}
}

// Fresh-database contract: a second run against an already-migrated target is
// refused before any file is applied, with an error telling the operator to
// supply a fresh database, and nothing in the target is dropped or changed.
func TestRunRefusesAlreadyMigratedTarget(t *testing.T) {
	admin, dsn := scratchSchema(t)
	dir := writeFiles(t, map[string]string{
		"000001_a.up.sql": "CREATE TABLE runs (n serial PRIMARY KEY); INSERT INTO runs DEFAULT VALUES;",
	})
	env := map[string]string{"TEST_DATABASE_URL": dsn}

	if code, _, stderr := runWith([]string{"-dir", dir}, env); code != 0 {
		t.Fatalf("first run on an empty schema: exit %d, stderr=%q", code, stderr)
	}
	code, stdout, stderr := runWith([]string{"-dir", dir}, env)
	if code == 0 {
		t.Fatal("second run against the migrated schema exited 0")
	}
	for _, want := range []string{"refusing to migrate", schemaOf(t), "fresh"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr %q does not mention %q", stderr, want)
		}
	}
	if strings.Contains(stdout, "applied") {
		t.Errorf("a file was applied after the refusal: %q", stdout)
	}
	var n int
	if err := admin.QueryRow(context.Background(), "SELECT count(*) FROM "+schemaOf(t)+".runs").Scan(&n); err != nil {
		t.Fatalf("the migrated table is gone after the refusal: %v", err)
	}
	if n != 1 {
		t.Fatalf("runs has %d rows, want 1: the refused run changed the target", n)
	}
}
