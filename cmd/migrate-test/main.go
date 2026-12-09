// Command migrate-test applies the up migrations of a directory to the
// database named by TEST_DATABASE_URL, in ascending file-name order, one file
// at a time. It replaces a psql loop so that CI and the integration script
// need no psql binary. It stops at the first failing file and names it.
//
// Each file is sent as one multi-statement Exec (simple protocol), so it runs
// as a single implicit transaction: a failure or a timeout leaves none of that
// file's changes behind.
//
// It needs a fresh, disposable database per run: before applying any file it
// refuses a target schema that already holds a table, view or sequence (the
// migrations are not repeatable), and it never drops or resets a database.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
)

const (
	envDatabaseURL = "TEST_DATABASE_URL"
	upSuffix       = ".up.sql"

	defaultDir            = "db/migrations"
	defaultFileTimeout    = 120 * time.Second
	defaultConnectTimeout = 10 * time.Second

	// cancelGrace bounds how long a timed-out statement may take to be
	// cancelled by the server before the socket deadline cuts it.
	cancelGrace = 5 * time.Second
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run is the whole command: it parses args, refuses bad input before any
// connection, then connects and applies the files. It returns the exit code.
// A write to stdout or stderr that fails is ignored: there is no other
// channel to report it on, and the exit code still carries the outcome.
func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate-test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defaultDir, "directory holding the *.up.sql migrations")
	fileTimeout := fs.Duration("timeout", defaultFileTimeout, "maximum time one migration file may run")
	connectTimeout := fs.Duration("connect-timeout", defaultConnectTimeout, "maximum time to connect to the database")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *fileTimeout <= 0 || *connectTimeout <= 0 {
		_, _ = fmt.Fprintln(stderr, "migrate-test: -timeout and -connect-timeout must be positive")
		return 2
	}

	dsn := getenv(envDatabaseURL)
	if dsn == "" {
		_, _ = fmt.Fprintf(stderr, "migrate-test: %s is unset or empty\n", envDatabaseURL)
		return 2
	}
	files, err := migrationFiles(*dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "migrate-test: %v\n", err)
		return 2
	}

	conn, err := connect(dsn, *connectTimeout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "migrate-test: connect: %v\n", err)
		return 1
	}
	defer func() {
		if err := conn.Close(context.Background()); err != nil {
			_, _ = fmt.Fprintf(stderr, "migrate-test: close: %v\n", err)
		}
	}()

	if err := checkFresh(conn, *connectTimeout); err != nil {
		_, _ = fmt.Fprintf(stderr, "migrate-test: %v\n", err)
		return 1
	}

	for _, f := range files {
		if err := apply(conn, f, *fileTimeout); err != nil {
			_, _ = fmt.Fprintf(stderr, "migrate-test: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "applied %s\n", filepath.Base(f))
	}
	return 0
}

// migrationFiles returns the paths of the *.up.sql files directly in dir,
// sorted by file name. Anything else (.down.sql, other files, directories) is
// ignored. A directory with no up file is an error naming the directory.
func migrationFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations directory %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), upSuffix) {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("migrations directory %s holds no *%s file", dir, upSuffix)
	}
	sort.Strings(names)
	paths := make([]string, len(names))
	for i, n := range names {
		paths[i] = filepath.Join(dir, n)
	}
	return paths, nil
}

// connect opens one connection, bounded as a whole (dial and handshake) by
// timeout so an unreachable address cannot hang the run.
func connect(dsn string, timeout time.Duration) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ConnectTimeout = timeout
	// On a per-file timeout, ask the server to cancel the running statement
	// (so its implicit transaction rolls back) rather than only dropping the
	// socket, which a server busy in a long statement may not notice.
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:          c,
			DeadlineDelay: cancelGrace,
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return pgx.ConnectConfig(ctx, cfg)
}

// existingRelationsSQL lists the tables, views and sequences already in the
// schema the migrations would write to (the first schema on search_path).
const existingRelationsSQL = `SELECT c.relname
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema()
  AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
ORDER BY c.relname`

// checkFresh refuses a target that already holds relations: the migrations
// are not repeatable (000006 renames a column), so a second run against the
// same database fails part-way. The contract is a fresh, disposable database
// per run; this never drops or resets anything.
func checkFresh(conn *pgx.Conn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var schema *string
	if err := conn.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return fmt.Errorf("check target is fresh: %w", err)
	}
	rows, err := conn.Query(ctx, existingRelationsSQL)
	if err != nil {
		return fmt.Errorf("check target is fresh: %w", err)
	}
	existing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("check target is fresh: %w", err)
	}
	name := ""
	if schema != nil {
		name = *schema
	}
	return refuseMigrated(name, existing)
}

// refuseMigrated is the freshness rule: any existing relation in the target
// schema means the database was already migrated (or is not a throwaway one),
// and the run is refused before any file is applied.
func refuseMigrated(schema string, existing []string) error {
	if len(existing) == 0 {
		return nil
	}
	shown := existing
	if len(shown) > 5 {
		shown = shown[:5]
	}
	return fmt.Errorf("refusing to migrate: schema %q already holds %d relation(s) (%s); "+
		"migrations are not repeatable, so supply a fresh, empty database for each run "+
		"(this tool never drops or resets one)", schema, len(existing), strings.Join(shown, ", "))
}

// apply runs one migration file as a single Exec bounded by timeout. The
// error names the file; on timeout the server rolls the file's transaction
// back.
func apply(conn *pgx.Conn, path string, timeout time.Duration) error {
	name := filepath.Base(path)
	sql, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("apply %s: %w", name, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := conn.Exec(ctx, string(sql)); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("apply %s: exceeded the %s per-file timeout: %w", name, timeout, err)
		}
		return fmt.Errorf("apply %s: %w", name, err)
	}
	return nil
}
