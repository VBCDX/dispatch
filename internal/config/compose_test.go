package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// composeService returns the lines of one service block under `services:` in
// docker-compose.yml (a two-space indented key; the block ends at the next
// key at that level or at the top level), with comment lines dropped so a
// commented-out setting never counts. A missing service gives "".
func composeService(compose, name string) string {
	var b strings.Builder
	in := false
	for _, line := range strings.Split(compose, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if composeKey.MatchString(line) {
			in = line == "  "+name+":"
			continue
		}
		if in {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

var (
	composeKey      = regexp.MustCompile(`^(  )?[A-Za-z0-9_-]+:\s*$`)
	pgIsReadyTest   = regexp.MustCompile(`(?m)^    healthcheck:\n      test: \[.*"(pg_isready[^"]*)"\]`)
	pgIsReadyTCP    = regexp.MustCompile(`(^|\s)-h (127\.0\.0\.1|localhost)(\s|$)`)
	pgIsReadyPort   = regexp.MustCompile(`(^|\s)-p (\S+)`)
	waitsForHealthy = regexp.MustCompile(`(?m)^    depends_on:\n      postgres:\n        condition: service_healthy\s*$`)
)

// checkComposeStartOrder is the start-order rule: Dispatch starts only after a
// postgres healthcheck that the image's temporary init server (unix socket
// only, listen_addresses empty) cannot pass.
func checkComposeStartOrder(compose string) error {
	m := pgIsReadyTest.FindStringSubmatch(composeService(compose, "postgres"))
	if m == nil {
		return errors.New("the postgres service has no pg_isready healthcheck")
	}
	if !pgIsReadyTCP.MatchString(m[1]) {
		return fmt.Errorf("the postgres healthcheck %q checks the unix socket: it passes during init", m[1])
	}
	if p := pgIsReadyPort.FindStringSubmatch(m[1]); p != nil && p[2] != "5432" {
		return fmt.Errorf("the postgres healthcheck %q probes port %s; the container's own port is 5432", m[1], p[2])
	}
	if !waitsForHealthy.MatchString(composeService(compose, "dispatch")) {
		return errors.New("dispatch doesn't wait for postgres to be healthy (depends_on: postgres: condition: service_healthy)")
	}
	return nil
}

func readCompose(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestComposePostgresHealthcheckUsesTCP pins the start-order rule on the real file.
func TestComposePostgresHealthcheckUsesTCP(t *testing.T) {
	if err := checkComposeStartOrder(readCompose(t)); err != nil {
		t.Fatal(err)
	}
}

// TestComposeStartOrderRejects mutates the real file one way at a time; each
// mutation must change the file and must be refused.
func TestComposeStartOrderRejects(t *testing.T) {
	real := readCompose(t)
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
			if err := checkComposeStartOrder(mutated); err == nil {
				t.Fatal("accepted a compose file that lets Dispatch start against the init server")
			}
		})
	}
}

// TestComposeStartOrderAcceptsLocalhost: the AC allows `-h localhost` too.
func TestComposeStartOrderAcceptsLocalhost(t *testing.T) {
	real := readCompose(t)
	m := strings.Replace(real, "-h 127.0.0.1 -p 5432", "-h localhost -p 5432", 1)
	if m == real {
		t.Fatal("fixture: the mutation changed nothing")
	}
	if err := checkComposeStartOrder(m); err != nil {
		t.Fatal(err)
	}
}
