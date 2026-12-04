package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// composeFile is the part of docker-compose.yml these tests read. Parsing it
// means indentation and quoting are the author's business, not the test's;
// `environment` is read in its map form, which is the form the file uses.
type composeFile struct {
	Services map[string]composeService `yaml:"services"`
}

type composeService struct {
	Image       string         `yaml:"image"`
	Environment map[string]any `yaml:"environment"`
	Healthcheck *struct {
		Test []string `yaml:"test"`
	} `yaml:"healthcheck"`
	DependsOn map[string]struct {
		Condition string `yaml:"condition"`
	} `yaml:"depends_on"`
}

func readCompose(t *testing.T) composeFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var f composeFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		t.Fatalf("docker-compose.yml: %v", err)
	}
	return f
}

// composeEnvString renders a parsed environment value for comparison. A value
// quoted in the file and the same value unquoted parse to the same string.
func composeEnvString(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

var (
	pgIsReadyTCP  = regexp.MustCompile(`(^|\s)-h (127\.0\.0\.1|localhost)(\s|$)`)
	pgIsReadyPort = regexp.MustCompile(`(^|\s)-p (\S+)`)
)

// checkComposeStartOrder is the start-order rule: Dispatch starts only after a
// postgres healthcheck that the image's temporary init server (unix socket
// only, listen_addresses empty) cannot pass.
func checkComposeStartOrder(compose composeFile) error {
	pg, ok := compose.Services["postgres"]
	if !ok || pg.Healthcheck == nil {
		return errors.New("the postgres service has no pg_isready healthcheck")
	}
	cmd := ""
	for _, arg := range pg.Healthcheck.Test {
		if strings.Contains(arg, "pg_isready") {
			cmd = arg
			break
		}
	}
	if cmd == "" {
		return errors.New("the postgres service has no pg_isready healthcheck")
	}
	if !pgIsReadyTCP.MatchString(cmd) {
		return fmt.Errorf("the postgres healthcheck %q checks the unix socket: it passes during init", cmd)
	}
	if p := pgIsReadyPort.FindStringSubmatch(cmd); p != nil && p[2] != "5432" {
		return fmt.Errorf("the postgres healthcheck %q probes port %s; the container's own port is 5432", cmd, p[2])
	}
	dispatch, ok := compose.Services["dispatch"]
	if !ok || dispatch.DependsOn["postgres"].Condition != "service_healthy" {
		return errors.New("dispatch doesn't wait for postgres to be healthy (depends_on: postgres: condition: service_healthy)")
	}
	return nil
}

// composeFrom parses a compose document, failing the test if it is not YAML.
func composeFrom(t *testing.T, text string) composeFile {
	t.Helper()
	var f composeFile
	if err := yaml.Unmarshal([]byte(text), &f); err != nil {
		t.Fatalf("the mutated compose file is not YAML: %v", err)
	}
	return f
}

// TestComposePostgresHealthcheckUsesTCP pins the start-order rule on the real
// file, through the parsed document: the postgres healthcheck must probe the
// container's TCP port and Dispatch must wait for it to be healthy.
func TestComposePostgresHealthcheckUsesTCP(t *testing.T) {
	if err := checkComposeStartOrder(readCompose(t)); err != nil {
		t.Fatal(err)
	}
}

// TestComposeStartOrderRejects mutates the real file one way at a time; each
// mutation must change the file and must be refused.
func TestComposeStartOrderRejects(t *testing.T) {
	real := readComposeText(t)
	const tcp = `"pg_isready -h 127.0.0.1 -p 5432 -U dispatch -d dispatch"`
	cases := []struct{ name, old, new, old2, new2 string }{
		{"unix socket (the old check)", tcp, `"pg_isready -U dispatch -d dispatch"`, "", ""},
		{"-h dropped, -p kept", tcp, `"pg_isready -p 5432 -U dispatch -d dispatch"`, "", ""},
		{"-h a socket dir", tcp, `"pg_isready -h /var/run/postgresql -p 5432 -U dispatch -d dispatch"`, "", ""},
		{"a published port, not the container's", tcp, `"pg_isready -h 127.0.0.1 -p 15432 -U dispatch -d dispatch"`, "", ""},
		{"healthcheck commented out", `      test: [`, `      # test: [`, "", ""},
		{"no healthcheck at all", `      test: ["CMD-SHELL", ` + tcp + `]`, `      interval_only: true`, "", ""},
		{"dispatch waits only for start", "        condition: service_healthy", "        condition: service_started", "", ""},
		{"no depends_on", "    depends_on:\n      postgres:\n        condition: service_healthy\n", "", "", ""},
		{"depends_on commented out", "    depends_on:\n      postgres:\n        condition: service_healthy\n", "    # depends_on:\n    #   postgres:\n    #     condition: service_healthy\n", "", ""},
		{"healthcheck key renamed (test: no longer a healthcheck)", "    healthcheck:\n", "    healthcheck_moved:\n", "", ""},
		{"postgres service renamed", "\n  postgres:\n", "\n  db:\n", "", ""},
		{"-h a non-loopback name that starts with localhost", tcp, `"pg_isready -h localhost.example.org -p 5432 -U dispatch -d dispatch"`, "", ""},
		{"healthcheck under a service declared after postgres", "    healthcheck:\n", "  pgproxy:\n    image: example/pgproxy\n    healthcheck:\n", "", ""},
		{"service_healthy wait on another service, not dispatch",
			"    depends_on:\n      postgres:\n        condition: service_healthy\n", "",
			"\nvolumes:\n", "  worker:\n    image: example/worker\n    depends_on:\n      postgres:\n        condition: service_healthy\n\nvolumes:\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if strings.Count(real, c.old) != 1 {
				t.Fatalf("fixture: %q occurs %d times in docker-compose.yml, want exactly 1", c.old, strings.Count(real, c.old))
			}
			mutated := strings.Replace(real, c.old, c.new, 1)
			if c.old2 != "" {
				if strings.Count(mutated, c.old2) != 1 {
					t.Fatalf("fixture: %q occurs %d times, want exactly 1", c.old2, strings.Count(mutated, c.old2))
				}
				mutated = strings.Replace(mutated, c.old2, c.new2, 1)
			}
			if mutated == real {
				t.Fatal("fixture: the mutation changed nothing")
			}
			if err := checkComposeStartOrder(composeFrom(t, mutated)); err == nil {
				t.Fatal("accepted a compose file that lets Dispatch start against the init server")
			}
		})
	}
}

// TestComposeStartOrderAcceptsLocalhost: the AC allows `-h localhost` too.
func TestComposeStartOrderAcceptsLocalhost(t *testing.T) {
	real := readComposeText(t)
	m := strings.Replace(real, "-h 127.0.0.1 -p 5432", "-h localhost -p 5432", 1)
	if m == real {
		t.Fatal("fixture: the mutation changed nothing")
	}
	if err := checkComposeStartOrder(composeFrom(t, m)); err != nil {
		t.Fatal(err)
	}
}

// readComposeText is the file as text, for the mutation fixtures above.
func readComposeText(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
