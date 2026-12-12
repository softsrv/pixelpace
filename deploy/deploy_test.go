package deploy_test

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const composeFile = "docker-compose.yml"

// addressForm is the only accepted syslog-address: a fixed udp:// scheme and a
// required (":?") PIXELPACE_SYSLOG_ADDRESS with no default.
var addressForm = regexp.MustCompile(`^udp://\$\{PIXELPACE_SYSLOG_ADDRESS:\?[^}]+\}$`)

var bufferSize = regexp.MustCompile(`^[0-9]+[kmg]?$`)

type compose struct {
	Services map[string]struct {
		Logging *struct {
			Driver  string            `yaml:"driver"`
			Options map[string]string `yaml:"options"`
		} `yaml:"logging"`
	} `yaml:"services"`
}

// checkLogging decides whether every service in a compose document, whatever
// its profile, ships its logs through the shared best-effort syslog setting.
func checkLogging(doc []byte) error {
	var c compose
	if err := yaml.Unmarshal(doc, &c); err != nil {
		return fmt.Errorf("parse compose file: %w", err)
	}
	if len(c.Services) == 0 {
		return fmt.Errorf("no services declared")
	}
	names := make([]string, 0, len(c.Services))
	for name := range c.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		l := c.Services[name].Logging
		if l == nil {
			return fmt.Errorf("service %q has no logging setting", name)
		}
		if l.Driver != "syslog" {
			return fmt.Errorf("service %q logging driver is %q, want syslog", name, l.Driver)
		}
		if !addressForm.MatchString(l.Options["syslog-address"]) {
			return fmt.Errorf("service %q syslog-address %q is not udp://${PIXELPACE_SYSLOG_ADDRESS:?message}", name, l.Options["syslog-address"])
		}
		if !strings.Contains(l.Options["tag"], "{{.Name}}") {
			return fmt.Errorf("service %q tag %q must name the unit with {{.Name}}", name, l.Options["tag"])
		}
		if l.Options["mode"] != "non-blocking" {
			return fmt.Errorf("service %q mode is %q, want non-blocking", name, l.Options["mode"])
		}
		if !bufferSize.MatchString(l.Options["max-buffer-size"]) {
			return fmt.Errorf("service %q max-buffer-size %q must be a bounded size such as 4m", name, l.Options["max-buffer-size"])
		}
	}
	return nil
}

func readCompose(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(composeFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComposeLogging(t *testing.T) {
	doc := readCompose(t)
	if err := checkLogging([]byte(doc)); err != nil {
		t.Fatal(err)
	}
	// The guard covers the services this file declares today, profile-gated
	// migrate included, so a pass is not vacuous.
	var c compose
	if err := yaml.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"app", "valkey", "migrate"} {
		if _, ok := c.Services[want]; !ok {
			t.Errorf("service %q missing from %s", want, composeFile)
		}
	}
}

const goodBlock = `x-logging: &logging
  driver: syslog
  options:
    syslog-address: "udp://${PIXELPACE_SYSLOG_ADDRESS:?set it}"
    tag: "pixelpace/{{.Name}}"
    mode: non-blocking
    max-buffer-size: 4m
`

func TestCheckLoggingRejects(t *testing.T) {
	good := goodBlock + "services:\n  app:\n    logging: *logging\n"
	if err := checkLogging([]byte(good)); err != nil {
		t.Fatalf("fixture should pass: %v", err)
	}

	tests := []struct {
		name string
		doc  string
		want string
	}{
		{"empty services", "services: {}\n", "no services"},
		{"no services key", "x-other: 1\n", "no services"},
		{"service without logging", goodBlock + "services:\n  app:\n    logging: *logging\n  worker:\n    image: x\n", `"worker" has no logging`},
		{"profile-gated service without logging", goodBlock + "services:\n  app:\n    logging: *logging\n  migrate:\n    profiles: [tools]\n    image: x\n", `"migrate" has no logging`},
		{"other driver", "services:\n  app:\n    logging:\n      driver: json-file\n", "want syslog"},
		{"no driver", "services:\n  app:\n    logging:\n      options: {}\n", "want syslog"},
		{"address missing", mutate(good, `    syslog-address: "udp://${PIXELPACE_SYSLOG_ADDRESS:?set it}"`, ""), "syslog-address"},
		{"address with default", mutate(good, ":?set it", ":-localhost:514"), "syslog-address"},
		{"address not required", mutate(good, ":?set it", ""), "syslog-address"},
		{"tcp scheme", mutate(good, "udp://", "tcp://"), "syslog-address"},
		{"no scheme", mutate(good, "udp://", ""), "syslog-address"},
		{"wrong variable", mutate(good, "PIXELPACE_SYSLOG_ADDRESS", "SYSLOG_ADDRESS"), "syslog-address"},
		{"hardcoded address", mutate(good, "${PIXELPACE_SYSLOG_ADDRESS:?set it}", "10.0.0.1:514"), "syslog-address"},
		{"tag missing", mutate(good, `    tag: "pixelpace/{{.Name}}"`+"\n", ""), "tag"},
		{"tag not per unit", mutate(good, "pixelpace/{{.Name}}", "pixelpace"), "tag"},
		{"blocking mode", mutate(good, "mode: non-blocking", "mode: blocking"), "mode"},
		{"mode missing", mutate(good, "    mode: non-blocking\n", ""), "mode"},
		{"buffer missing", mutate(good, "    max-buffer-size: 4m\n", ""), "max-buffer-size"},
		{"buffer unbounded", mutate(good, "max-buffer-size: 4m", "max-buffer-size: unlimited"), "max-buffer-size"},
		{"invalid yaml", "services: [", "parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLogging([]byte(tt.doc))
			if err == nil {
				t.Fatal("guard accepted a bad compose file")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

// TestRealFileMutations feeds the guard the real deploy file with one service's
// logging line removed, so the shipped file's shape is what is mutated.
func TestRealFileMutations(t *testing.T) {
	doc := readCompose(t)
	line := "    logging: *logging\n"
	parts := strings.Split(doc, line)
	if len(parts) < 4 {
		t.Fatalf("expected the shared setting on every service, found %d uses", len(parts)-1)
	}
	for i := 0; i < len(parts)-1; i++ {
		mutated := strings.Join(parts[:i+1], line) + strings.Join(parts[i+1:], line)
		if err := checkLogging([]byte(mutated)); err == nil {
			t.Errorf("guard accepted the real file with use %d of the shared setting removed", i+1)
		}
	}
}

func mutate(doc, old, repl string) string {
	if !strings.Contains(doc, old) {
		panic("fixture does not contain " + old)
	}
	return strings.Replace(doc, old, repl, 1)
}

func TestLoggingVariableDocumented(t *testing.T) {
	const v = "PIXELPACE_SYSLOG_ADDRESS"
	// forbids: a placeholder assigned in a shell command is not copyable
	// (`<…>` is a redirection), and no doc may claim compose never reads the
	// repo-root .env: which .env it reads by default varies by version, so the
	// docs select deploy/.env explicitly instead.
	forbids := []string{v + "=<", "not the repo-root", "not this file"}
	tests := []struct {
		file  string
		wants []string
	}{
		{"../README.md", []string{v, "shell or `deploy/.env`", "`host:port`", "export " + v + "=192.0.2.10:514", "--env-file deploy/.env"}},
		{"../.env.example", []string{v, "shell or deploy/.env", "host:port", "--env-file deploy/.env"}},
		{"../CLAUDE.md", []string{v, "--env-file deploy/.env"}},
		{composeFile, []string{v, "--env-file deploy/.env"}},
	}
	for _, tt := range tests {
		b, err := os.ReadFile(tt.file)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tt.wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s does not contain %q", tt.file, want)
			}
		}
		for _, bad := range forbids {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s contains %q", tt.file, bad)
			}
		}
	}
}
