// Command prsize is the pull-request size guard run by the required ci job.
//
// It measures `git diff --numstat` between a base and a head commit, leaves
// out the paths listed in .github/pr-size.json, and exits 1 when the counted
// files or counted changed lines (added plus deleted) pass the bound.
//
// The bound and the exclusion list are read from the BASE commit, so a pull
// request cannot loosen its own limit; only when the base holds no config at
// all (the pull request that introduces it) is the head's copy used. A path is
// excluded only by a config entry: file content is never read. The tool reads
// no environment variable and takes only the flags -base, -head and -config.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBase   = "HEAD^1"
	defaultHead   = "HEAD"
	defaultConfig = ".github/pr-size.json"
)

// gitTimeout bounds every git call.
var gitTimeout = 60 * time.Second

// Config is the bound and the exclusion list, as committed in pr-size.json.
type Config struct {
	MaxFiles int      `json:"max_files"`
	MaxLines int      `json:"max_lines"`
	Exclude  []string `json:"exclude"`
}

// FileStat is one changed path of a diff. Binary files have Lines 0.
type FileStat struct {
	Path   string
	Lines  int
	Binary bool
}

// Result is the measured diff: counted totals and every excluded path.
type Result struct {
	Files    int
	Lines    int
	Excluded []FileStat
}

// parseConfig decodes and validates a config; any defect is an error.
func parseConfig(data []byte) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("invalid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("invalid JSON: trailing data after the object")
	}
	if cfg.MaxFiles <= 0 || cfg.MaxLines <= 0 {
		return Config{}, errors.New("max_files and max_lines must be positive")
	}
	for _, e := range cfg.Exclude {
		if e == "" {
			return Config{}, errors.New("empty exclude entry")
		}
		if _, err := path.Match(e, ""); err != nil {
			return Config{}, fmt.Errorf("exclude entry %q: %w", e, err)
		}
	}
	return cfg, nil
}

// excluded reports whether p is listed in the config: an entry ending in "/"
// is a directory prefix, any other entry is a path.Match glob over the whole
// path. It looks at the path and the config only, never at file content.
func excluded(cfg Config, p string) bool {
	for _, e := range cfg.Exclude {
		if strings.HasSuffix(e, "/") {
			if strings.HasPrefix(p, e) {
				return true
			}
			continue
		}
		if ok, err := path.Match(e, p); err == nil && ok {
			return true
		}
	}
	return false
}

// ParseNumstat parses the output of `git diff --numstat -z`. A rename record
// ("a\td\t\0old\0new\0") yields one stat under the new path; a binary record
// ("-\t-\tpath\0") yields a stat with zero lines. A malformed record is an
// error, never skipped.
func ParseNumstat(out []byte) ([]FileStat, error) {
	var stats []FileStat
	toks := strings.Split(string(out), "\x00")
	if n := len(toks); n > 0 && toks[n-1] == "" {
		toks = toks[:n-1]
	}
	for i := 0; i < len(toks); i++ {
		parts := strings.SplitN(toks[i], "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("malformed numstat record %q", toks[i])
		}
		p := parts[2]
		if p == "" { // rename or copy: the next two tokens are old and new path
			if i+2 >= len(toks) || toks[i+2] == "" {
				return nil, fmt.Errorf("malformed numstat rename record %q", toks[i])
			}
			p = toks[i+2]
			i += 2
		}
		st := FileStat{Path: p}
		if parts[0] == "-" && parts[1] == "-" {
			st.Binary = true
		} else {
			add, errA := strconv.Atoi(parts[0])
			del, errD := strconv.Atoi(parts[1])
			if errA != nil || errD != nil || add < 0 || del < 0 {
				return nil, fmt.Errorf("malformed numstat counts in record %q", toks[i])
			}
			st.Lines = add + del
		}
		stats = append(stats, st)
	}
	return stats, nil
}

// Measure counts every non-excluded stat once and collects the excluded ones.
func Measure(stats []FileStat, cfg Config) Result {
	var r Result
	for _, s := range stats {
		if excluded(cfg, s.Path) {
			r.Excluded = append(r.Excluded, s)
			continue
		}
		r.Files++
		r.Lines += s.Lines
	}
	return r
}

// Violations names each exceeded bound and by how much; empty means within.
func Violations(r Result, cfg Config) []string {
	var v []string
	if r.Files > cfg.MaxFiles {
		v = append(v, fmt.Sprintf("counted files %d exceed max_files %d by %d", r.Files, cfg.MaxFiles, r.Files-cfg.MaxFiles))
	}
	if r.Lines > cfg.MaxLines {
		v = append(v, fmt.Sprintf("counted changed lines %d exceed max_lines %d by %d", r.Lines, cfg.MaxLines, r.Lines-cfg.MaxLines))
	}
	return v
}

// git runs one git command under gitTimeout and returns its stdout.
func git(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("git %s: timed out after %s", args[0], gitTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// resolve turns a revision into a full commit id, or fails naming the cause.
func resolve(label, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("%s revision %q is not a revision", label, rev)
	}
	out, err := git("rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s commit %q is missing or unresolvable (is the checkout deep enough, fetch-depth: 2?): %w", label, rev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// diff returns the changed paths between two commits; renames count once.
func diff(base, head string) ([]FileStat, error) {
	out, err := git("diff", "--numstat", "-z", "-M", "--no-ext-diff", "--no-color", base, head, "--")
	if err != nil {
		return nil, fmt.Errorf("cannot compute the diff %s..%s: %w", base, head, err)
	}
	return ParseNumstat(out)
}

// validConfigPath requires a clean repo-relative path.
func validConfigPath(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../") && !strings.HasPrefix(p, "-")
}

// blobAt reports whether commit holds a regular file at p, and reads it.
func blobAt(commit, p string) (data []byte, found bool, err error) {
	out, err := git("ls-tree", "--full-tree", "-z", commit, "--", p)
	if err != nil {
		return nil, false, err
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	if !bytes.HasPrefix(out, []byte("100644 blob ")) && !bytes.HasPrefix(out, []byte("100755 blob ")) {
		return nil, true, fmt.Errorf("%s in %s is not a regular file", p, commit)
	}
	data, err = git("show", commit+":"+p)
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

// loadConfig reads the config from the base commit. Only when the base holds
// none (the bootstrap case) is the head commit's copy used, with a notice.
// A config that exists but cannot be read or is invalid is an error.
func loadConfig(base, head, p string, stdout io.Writer) (Config, error) {
	if !validConfigPath(p) {
		return Config{}, fmt.Errorf("config path %q must be a clean path inside the repository", p)
	}
	data, found, err := blobAt(base, p)
	if err != nil {
		return Config{}, fmt.Errorf("cannot read config %s in base commit: %w", p, err)
	}
	if found {
		cfg, err := parseConfig(data)
		if err != nil {
			return Config{}, fmt.Errorf("config %s in base commit is invalid: %w", p, err)
		}
		pf(stdout, "config: %s from base commit\n", p)
		return cfg, nil
	}
	data, found, err = blobAt(head, p)
	if err != nil {
		return Config{}, fmt.Errorf("cannot read config %s in head commit: %w", p, err)
	}
	if !found {
		return Config{}, fmt.Errorf("config %s exists in neither the base nor the head commit", p)
	}
	cfg, err := parseConfig(data)
	if err != nil {
		return Config{}, fmt.Errorf("config %s in head commit is invalid: %w", p, err)
	}
	pf(stdout, "NOTICE: base commit has no %s; bootstrap: using the head commit's copy. Later pull requests are measured by the base's copy.\n", p)
	return cfg, nil
}

// run is the tool: it returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("prsize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseRev := fs.String("base", defaultBase, "base revision the pull request is measured against")
	headRev := fs.String("head", defaultHead, "head revision of the pull request")
	cfgPath := fs.String("config", defaultConfig, "repo-relative path of the config, read from the base commit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		pf(stderr, "prsize: unexpected arguments %q\n", fs.Args())
		return 2
	}
	fail := func(err error) int {
		pf(stderr, "prsize: FAIL: %v\n", err)
		return 1
	}

	base, err := resolve("base", *baseRev)
	if err != nil {
		return fail(err)
	}
	head, err := resolve("head", *headRev)
	if err != nil {
		return fail(err)
	}
	cfg, err := loadConfig(base, head, *cfgPath, stdout)
	if err != nil {
		return fail(err)
	}
	stats, err := diff(base, head)
	if err != nil {
		return fail(err)
	}
	r := Measure(stats, cfg)

	pf(stdout, "PR size: %s..%s\n", base[:12], head[:12])
	pf(stdout, "counted: %d files (max %d), %d changed lines (max %d)\n", r.Files, cfg.MaxFiles, r.Lines, cfg.MaxLines)
	exLines := 0
	for _, s := range r.Excluded {
		exLines += s.Lines
	}
	pf(stdout, "excluded: %d files, %d changed lines\n", len(r.Excluded), exLines)
	for _, s := range r.Excluded {
		if s.Binary {
			pf(stdout, "  excluded %s (binary, 0 lines)\n", s.Path)
		} else {
			pf(stdout, "  excluded %s (%d lines)\n", s.Path, s.Lines)
		}
	}
	if v := Violations(r, cfg); len(v) > 0 {
		for _, m := range v {
			pf(stderr, "prsize: FAIL: %s\n", m)
		}
		pl(stderr, "prsize: split this pull request into smaller changes")
		return 1
	}
	pl(stdout, "PR size OK")
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// pf and pl write a report line; a failed write to stdout or stderr has
// nowhere better to be reported, so the error is dropped here and only here.
func pf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func pl(w io.Writer, a ...any) { _, _ = fmt.Fprintln(w, a...) }
