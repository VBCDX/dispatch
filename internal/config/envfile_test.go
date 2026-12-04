package config

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// .env.example and docker-compose.yml are what someone with a fresh clone
// starts from. These tests keep install-specific defaults out of
// .env.example, and keep docker-compose.yml passing through every setting
// load reads. (envexample_test.go checks .env.example lists them all.)

// envExample returns the KEY=value assignments in the repository's
// .env.example, in file order.
func envExample(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := envLine.FindStringSubmatch(sc.Text()); m != nil {
			if _, dup := out[m[1]]; dup {
				t.Errorf(".env.example sets %s twice", m[1])
			}
			out[m[1]] = m[2]
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var envLine = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=(.*)$`)

// A value in .env.example is copied into every new install's .env, so it
// must not point at anyone's real service: everything is blank except the
// local defaults below.
func TestEnvExampleHasNoInstallDefaults(t *testing.T) {
	allowed := map[string]string{
		"AUTH_MODE":  "local",
		"PUBLIC_URL": "http://localhost:8080",
	}
	example := envExample(t)
	for k, v := range example {
		if want, ok := allowed[k]; ok {
			if v != want {
				t.Errorf(".env.example: %s=%q, want %q", k, v, want)
			}
			continue
		}
		if v != "" {
			t.Errorf(".env.example: %s=%q, want it blank (put examples in a comment)", k, v)
		}
	}
	for k := range allowed {
		if _, ok := example[k]; !ok {
			t.Errorf(".env.example does not list %s", k)
		}
	}
}

// docker-compose.yml passes every setting from .env through to Dispatch,
// except the ones it fixes on purpose: the bundled Postgres URL, and the
// listen address and data paths the image sets to match the port mapping and
// the /data volume.
//
// It reads the parsed file's environment map, not the text: indentation and
// quoting are the author's business, the assignment is the contract.
func TestComposePassesEveryVariable(t *testing.T) {
	compose := readCompose(t)
	dispatch, ok := compose.Services["dispatch"]
	if !ok {
		t.Fatal("docker-compose.yml has no dispatch service")
	}
	if got := composeEnvString(dispatch.Environment["DATABASE_URL"]); !strings.HasPrefix(got, "postgres://") {
		t.Errorf("docker-compose.yml no longer sets DATABASE_URL to the bundled Postgres (got %q)", got)
	}
	fixed := map[string]bool{"DATABASE_URL": true, "LISTEN_ADDR": true, "DATA_DIR": true, "NATS_STORE_DIR": true}
	for _, k := range envKeys(t) {
		passes := composePassesThrough(dispatch.Environment[k], k)
		switch {
		case fixed[k] && passes:
			t.Errorf("docker-compose.yml passes %s through from .env; the image fixes it", k)
		case !fixed[k] && !passes:
			t.Errorf("docker-compose.yml does not pass %s through (want `${%s:-...}`)", k, k)
		}
	}
}

// composePassesThrough reports whether v passes key through from the host
// environment: `${KEY:-default}` or `${KEY}`.
func composePassesThrough(v any, key string) bool {
	s := composeEnvString(v)
	return s == "${"+key+"}" || strings.HasPrefix(s, "${"+key+":-")
}
