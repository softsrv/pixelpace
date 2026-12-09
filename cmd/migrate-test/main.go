// Command migrate-test applies the up migrations of a directory to the
// database named by TEST_DATABASE_URL, in ascending file-name order, one file
// at a time. It replaces a psql loop so that CI and the integration script
// need no psql binary. It stops at the first failing file and names it.
//
// Each file is sent as one multi-statement Exec (simple protocol), so it runs
// as a single implicit transaction: a failure or a timeout leaves none of that
// file's changes behind.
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
		fmt.Fprintln(stderr, "migrate-test: -timeout and -connect-timeout must be positive")
		return 2
	}

	dsn := getenv(envDatabaseURL)
	if dsn == "" {
		fmt.Fprintf(stderr, "migrate-test: %s is unset or empty\n", envDatabaseURL)
		return 2
	}
	files, err := migrationFiles(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "migrate-test: %v\n", err)
		return 2
	}

	conn, err := connect(dsn, *connectTimeout)
	if err != nil {
		fmt.Fprintf(stderr, "migrate-test: connect: %v\n", err)
		return 1
	}
	defer conn.Close(context.Background())

	for _, f := range files {
		if err := apply(conn, f, *fileTimeout); err != nil {
			fmt.Fprintf(stderr, "migrate-test: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "applied %s\n", filepath.Base(f))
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
