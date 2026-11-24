package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// binaryRun is one execution of the built dispatch binary.
type binaryRun struct {
	rc             int
	stdout, stderr string
}

// binaryHarness builds cmd/dispatch once and runs it with a minimal
// environment: DATA_DIR is an empty directory, and LISTEN_ADDR is a
// loopback listener the harness owns, so anything that serves or dials
// shows up as a failed bind (rc 1), a write under DATA_DIR, or an accept.
type binaryHarness struct {
	t       *testing.T
	bin     string
	dataDir string
	addr    string
	accepts atomic.Int64
	// coverDir is DISPATCH_TEST_BINARY_COVERDIR: when set, the binary is
	// built with -cover and writes its coverage data there, for CI's gate.
	coverDir string
}

func newBinaryHarness(t *testing.T) *binaryHarness {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("this test builds the real binary and needs the go tool: %v", err)
	}
	h := &binaryHarness{t: t, bin: filepath.Join(t.TempDir(), "dispatch"), coverDir: os.Getenv("DISPATCH_TEST_BINARY_COVERDIR")}
	buildArgs := []string{"build", "-o", h.bin}
	if h.coverDir != "" {
		// CI's coverage gate counts what the real binary runs too.
		buildArgs = append(buildArgs, "-cover", "-coverpkg=github.com/VBCDX/dispatch/...")
	}
	build := exec.Command(goTool, append(buildArgs, ".")...)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	h.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			h.accepts.Add(1)
			c.Close()
		}
	}()
	h.freshDataDir()
	return h
}

func (h *binaryHarness) freshDataDir() {
	h.dataDir = filepath.Join(h.t.TempDir(), "data")
	if err := os.Mkdir(h.dataDir, 0o700); err != nil {
		h.t.Fatal(err)
	}
}

// The budgets a command run gets before it is killed. runBudget is the guard
// that catches a command which should only print help and has started
// something: it is short on purpose, and every row that asserts only a usage
// error keeps it, whether or not the password it is given would be hashed.
// writeBudget is for a row that hashes a password or writes the database:
// argon2 in a -cover binary takes seconds on a loaded runner, and that row's
// subject is the write it makes, never how fast the disk is.
const (
	runBudget   = 10 * time.Second
	writeBudget = 60 * time.Second
)

// run executes the binary with args, killed after runBudget: a command that
// should only print help and is still running has started something.
func (h *binaryHarness) run(args ...string) binaryRun {
	h.t.Helper()
	return h.runIn("", args...)
}

// runWriting is run for a row that writes the database or hashes a password,
// with writeBudget instead.
func (h *binaryHarness) runWriting(args ...string) binaryRun {
	h.t.Helper()
	return h.runWritingIn("", args...)
}

// runIn is run with stdin.
func (h *binaryHarness) runIn(stdin string, args ...string) binaryRun {
	h.t.Helper()
	return h.runEnv(stdin, nil, args...)
}

// runWritingIn is runWriting with stdin.
func (h *binaryHarness) runWritingIn(stdin string, args ...string) binaryRun {
	h.t.Helper()
	return h.runWith(writeBudget, stdin, nil, args...)
}

// runEnv is runIn with extra environment variables (KEY=VALUE).
func (h *binaryHarness) runEnv(stdin string, env []string, args ...string) binaryRun {
	h.t.Helper()
	return h.runWith(runBudget, stdin, env, args...)
}

// runWith is every other run, with the budget named: a kill always says which
// budget it used, so the next failure is diagnosable from the log alone.
func (h *binaryHarness) runWith(budget time.Duration, stdin string, env []string, args ...string) binaryRun {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, args...)
	cmd.Env = []string{
		"HOME=" + h.dataDir,
		"DATA_DIR=" + h.dataDir,
		"LISTEN_ADDR=" + h.addr,
	}
	if h.coverDir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+h.coverDir)
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Dir = h.dataDir
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		h.t.Fatalf("dispatch %s was still running after %s (it started something, or the budget for this row is too small)", strings.Join(args, " "), budget)
	}
	r := binaryRun{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		r.rc = ee.ExitCode()
	default:
		h.t.Fatalf("dispatch %s: %v", strings.Join(args, " "), err)
	}
	return r
}

func (h *binaryHarness) dataDirEntries() []string {
	h.t.Helper()
	es, err := os.ReadDir(h.dataDir)
	if err != nil {
		h.t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

// oneDashFlag is Go's default flag spelling (-email), which the help never
// uses: every flag is written --flag.
var oneDashFlag = regexp.MustCompile(`(^|[\s\[,])-[a-z][a-z-]+`)

// TestEveryCommandHelpRunsNothing runs the built binary for every command
// the top-level help lists, with every help spelling, and requires that it
// prints that command's help and does nothing else: rc 0, no stderr, no
// accept on LISTEN_ADDR, nothing written under DATA_DIR. (`serve --help`
// used to start the server on 0.0.0.0:8080.)
func TestEveryCommandHelpRunsNothing(t *testing.T) {
	h := newBinaryHarness(t)

	type row struct {
		args []string
		want string // the start of stdout
	}
	var rows []row
	for _, c := range commands {
		if c.names[0] == "help" {
			continue // the top-level help itself; TestHelpPrintsUsageWithoutServing
		}
		want := "usage: dispatch " + c.synopsis + "\n"
		for _, name := range c.names {
			for _, flag := range []string{"--help", "-h", "-help", "--h"} {
				rows = append(rows, row{append(strings.Fields(name), flag), want})
			}
		}
		if words := strings.Fields(c.names[0]); len(words) == 2 {
			// The group alone (user, agent, link) shows its commands.
			rows = append(rows, row{[]string{words[0], "--help"}, want})
		}
	}
	// Help wins wherever it is on the line, before any other flag is read.
	rows = append(rows,
		row{[]string{"serve", "--port", "9", "--help"}, "usage: dispatch serve\n"},
		row{[]string{"agent", "demo", "--say", "hi", "-h"}, "usage: dispatch agent demo"},
		row{[]string{"check", "--env-file", "/nonexistent", "--help"}, "usage: dispatch check"},
		row{[]string{"user", "create", "--nope", "--help"}, "usage: dispatch user create"},
	)
	if len(rows) < 40 {
		t.Fatalf("only %d rows: the table didn't pick up the commands", len(rows))
	}

	for _, r := range rows {
		name := strings.Join(r.args, " ")
		got := h.run(r.args...)
		if got.rc != 0 || got.stderr != "" {
			t.Errorf("dispatch %s: rc %d, stderr %q; want rc 0 and no stderr", name, got.rc, got.stderr)
			continue
		}
		if !strings.HasPrefix(got.stdout, r.want) {
			t.Errorf("dispatch %s printed %q; want it to start %q", name, got.stdout, r.want)
		}
		for _, bad := range []string{"Usage of", "help requested"} {
			if strings.Contains(got.stdout, bad) {
				t.Errorf("dispatch %s printed Go's default %q", name, bad)
			}
		}
		if m := oneDashFlag.FindString(got.stdout); m != "" {
			t.Errorf("dispatch %s writes a flag with one dash: %q", name, m)
		}
		if n := h.accepts.Load(); n != 0 {
			t.Fatalf("dispatch %s connected to LISTEN_ADDR (%d accepts)", name, n)
		}
		if e := h.dataDirEntries(); len(e) != 0 {
			t.Fatalf("dispatch %s wrote %v under DATA_DIR", name, e)
		}
	}

	// Controls: the same harness does see a dial and a write.
	if got := h.run("healthcheck"); got.rc != 1 || h.accepts.Load() == 0 {
		t.Fatalf("control: plain healthcheck: rc %d, %d accepts; the harness can't see a dial", got.rc, h.accepts.Load())
	}
	if got := h.runWriting("seed"); got.rc != 0 || len(h.dataDirEntries()) == 0 {
		t.Fatalf("control: plain seed: rc %d, stderr %q, DATA_DIR %v; the harness can't see a write", got.rc, got.stderr, h.dataDirEntries())
	}
}

// TestMainExitCodes runs the real main and checks the codes the root help
// documents: 0 ok, 1 a command that failed, 2 a usage error.
func TestMainExitCodes(t *testing.T) {
	h := newBinaryHarness(t)
	for _, c := range []struct {
		args   []string
		rc     int
		stderr string
	}{
		{[]string{"--help"}, 0, ""},
		{[]string{"version"}, 0, ""},
		{[]string{"bogus"}, 2, `unknown command "bogus"`},
		{[]string{"bogus", "--help"}, 2, `unknown command "bogus"`},
		{[]string{"--port"}, 2, `unknown command "--port"`},
		{[]string{"serve", "--port", "9"}, 2, "serve takes no arguments (got 2); usage: dispatch serve"},
		{[]string{"healthcheck", "now"}, 2, "healthcheck takes no arguments"},
		{[]string{"version", "x"}, 2, "version takes no arguments"},
		{[]string{"seed", "x"}, 2, "seed takes no arguments"},
		{[]string{"user"}, 2, "usage: dispatch user create"},
		{[]string{"user", "create"}, 2, "--email is required"},
		{[]string{"user", "create", "--nope"}, 2, "unknown flag --nope; usage: dispatch user create"},
		{[]string{"user", "create", "--email"}, 2, "--email needs a value"},
		{[]string{"user", "create", "--email", "a@b.c", "--password-stdin=maybe"}, 2, "a bad value for --password-stdin"},
		{[]string{"user", "create", "--email", "a@b.c", "extra"}, 2, "1 unexpected arguments after the flags"},
		{[]string{"agent", "demo", "--nope"}, 2, "unknown flag --nope; usage: dispatch agent demo"},
		{[]string{"link", "csr", "--key-out", "a"}, 2, "give --key-out and --csr-out"},
		{[]string{"check", "x"}, 2, "usage: dispatch check"},
		{[]string{"user", "create", "--email", "not-an-email"}, 2, "--email: the email address isn't valid"},
		{[]string{"user", "create", "--email", "a b@c.d"}, 2, "--email: the email address isn't valid"},
		{[]string{"check", "--env-file", "/nonexistent"}, 1, "--env-file: can't read the file: no such file or directory"},
	} {
		name := strings.Join(c.args, " ")
		got := h.run(c.args...)
		if got.rc != c.rc || !strings.Contains(got.stderr, c.stderr) {
			t.Errorf("dispatch %s: rc %d, stderr %q; want rc %d and stderr containing %q", name, got.rc, got.stderr, c.rc, c.stderr)
		}
		if strings.Contains(got.stderr, "Usage of") {
			t.Errorf("dispatch %s printed Go's default usage: %q", name, got.stderr)
		}
	}
	if n := h.accepts.Load(); n != 0 {
		t.Fatalf("a usage error connected to LISTEN_ADDR (%d accepts)", n)
	}
	if e := h.dataDirEntries(); len(e) != 0 {
		t.Fatalf("a usage error wrote %v under DATA_DIR", e)
	}
}

// Canaries: values nobody should see again. One isn't name-shaped (mixed
// case, a dot); one is a word of hex digits, which is name-shaped apart from
// the hex rule.
const (
	canary    = "Zq9.SECRET-canary"
	hexCanary = "deadbeefcafe0123"
)

// TestUsageErrorsNeverEchoAValue runs the real binary with a secret-like
// value in every place a command line takes one, for every command, and
// requires that it shows up in neither stdout nor stderr: a usage error names
// the flag, the kind of problem or the count, never what was typed.
func TestUsageErrorsNeverEchoAValue(t *testing.T) {
	h := newBinaryHarness(t)
	for _, v := range []string{canary, hexCanary} {
		for _, c := range []struct {
			args  []string
			stdin string
		}{
			{[]string{v}, ""},
			{[]string{"--" + v}, ""},
			{[]string{v, "--help"}, ""},
			{[]string{"serve", v}, ""},
			{[]string{"serve", "--" + v}, ""},
			{[]string{"healthcheck", v}, ""},
			{[]string{"version", v}, ""},
			{[]string{"seed", v}, ""},
			{[]string{"check", v}, ""},
			{[]string{"check", "--env-file", v}, ""},
			{[]string{"check", "--env-file=" + v}, ""},
			{[]string{"user", v}, ""},
			{[]string{"user", "create", "--" + v}, ""},
			{[]string{"user", "create", "--" + v + "=x"}, ""},
			{[]string{"user", "create", "--password-stdin=" + v}, ""},
			{[]string{"user", "create", "--email", "a@b.c", v}, ""},
			{[]string{"user", "create", "--email", v, "--password-stdin"}, "a long enough password 123\n"},
			{[]string{"agent", v}, ""},
			{[]string{"agent", "demo", "--" + v}, ""},
			{[]string{"agent", "demo", "--url", "http://127.0.0.1:1", v}, ""},
			{[]string{"link", v}, ""},
			{[]string{"link", "csr", "--" + v}, ""},
			{[]string{"link", "csr", "--key-out", v}, ""},
			{[]string{"link", "csr", "--key-out", v, "--csr-out", v}, ""},
			{[]string{"link", "csr", "--key-out", "k", "--csr-out", "c", v}, ""},
		} {
			name := strings.Join(c.args, " ")
			got := h.runIn(c.stdin, c.args...)
			if got.rc == 0 {
				t.Errorf("dispatch %s: rc 0; want an error", name)
			}
			if strings.Contains(got.stdout+got.stderr, v) {
				t.Errorf("dispatch %s echoed the value: stdout %q, stderr %q", name, got.stdout, got.stderr)
			}
		}
	}
	// A path that already exists: link csr refuses it by flag, not by path.
	// (The harness runs in DATA_DIR, so a relative name lands there.)
	for _, v := range []string{canary, hexCanary} {
		if err := os.WriteFile(filepath.Join(h.dataDir, v), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"link", "csr", "--key-out", v, "--csr-out", "new.csr"},
			{"link", "csr", "--key-out", "new.key", "--csr-out", v},
		} {
			got := h.run(args...)
			if got.rc != 1 || !strings.Contains(got.stderr, "file exists") {
				t.Errorf("dispatch %s: rc %d, stderr %q; want rc 1 and the exists refusal", strings.Join(args, " "), got.rc, got.stderr)
			}
			if strings.Contains(got.stdout+got.stderr, v) {
				t.Errorf("dispatch %s echoed the path: %q", strings.Join(args, " "), got.stderr)
			}
		}
	}

	// The rule still names what is name-shaped, so errors stay useful.
	if got := h.run("user", "create", "--nope"); !strings.Contains(got.stderr, "unknown flag --nope") {
		t.Errorf("a name-shaped flag isn't named: %q", got.stderr)
	}
	if got := h.run("bogus"); !strings.Contains(got.stderr, `unknown command "bogus"`) {
		t.Errorf("a name-shaped command isn't named: %q", got.stderr)
	}
}

func TestShownName(t *testing.T) {
	for _, c := range []struct {
		in   string
		ok   bool
		want string
	}{
		{"nope", true, "nope"},
		{"--nope", true, "--nope"},
		{"-x", true, "-x"},
		{"password-stdin", true, "password-stdin"},
		{"z" + strings.Repeat("y", 31), true, "z" + strings.Repeat("y", 31)}, // 32: the longest shown
		{"z" + strings.Repeat("y", 32), false, ""},
		{"---nope", false, ""},
		{"Nope", false, ""},
		{"no.pe", false, ""},
		{"9lives", false, ""},
		{"", false, ""},
		{"deadbeef", false, ""},
		{"cafe", false, ""},
		{"face1", false, ""},
		{"beefy", true, "beefy"},
		{canary, false, ""},
		{hexCanary, false, ""},
	} {
		got, ok := shownName(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("shownName(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestMalformedValuesAreUsageErrors: a password that can't be used is a
// usage error (2), refused before the database is opened: a malformed
// value is a usage error, so it exits 2. The email rows are in TestMainExitCodes.
func TestMalformedValuesAreUsageErrors(t *testing.T) {
	h := newBinaryHarness(t)
	for _, c := range []struct{ stdin, want string }{
		{"short\n", "at least"},
		{strings.Repeat("x", 4096) + "\n", "at most"},
	} {
		// The password is refused before it is hashed, so these two stay on the
		// help rows' short guard: they assert a usage error, not an account.
		got := h.runIn(c.stdin, "user", "create", "--email", "a@example.com", "--password-stdin")
		if got.rc != 2 || !strings.Contains(got.stderr, c.want) {
			t.Errorf("password %d bytes: rc %d, stderr %q; want rc 2 and %q", len(c.stdin)-1, got.rc, got.stderr, c.want)
		}
		if strings.Contains(got.stderr, "short") || strings.Contains(got.stderr, "xxxx") {
			t.Errorf("the password was echoed: %q", got.stderr)
		}
	}
	if e := h.dataDirEntries(); len(e) != 0 {
		t.Fatalf("a malformed value opened the database: DATA_DIR has %v", e)
	}
	// Control: a good password does open it (rc 0, the account is made). It
	// hashes with argon2, so it gets writeBudget, not the help rows' guard.
	if got := h.runWritingIn("a long enough password 123\n", "user", "create", "--email", "a@example.com", "--password-stdin"); got.rc != 0 || len(h.dataDirEntries()) == 0 {
		t.Fatalf("control: rc %d, stderr %q, DATA_DIR %v", got.rc, got.stderr, h.dataDirEntries())
	}
}

// TestConfigErrorsNeverEchoAValue sets each setting to a value carrying a
// canary and runs the real binary's check (or seed, which opens the
// database). It must fail, naming the setting, with the canary in neither
// stdout nor stderr: a URL's password, a pasted token, a path.
func TestConfigErrorsNeverEchoAValue(t *testing.T) {
	h := newBinaryHarness(t)
	cp := func(kv ...string) []string {
		base := map[string]string{
			"VBCDX_LINK_ADDR": "127.0.0.1:18444", "VBCDX_SERVICE_CERT": "/nonexistent/cert",
			"VBCDX_SERVICE_KEY": "/nonexistent/key", "VBCDX_CONTROL_URL": "https://127.0.0.1:18443",
		}
		for i := 0; i < len(kv); i += 2 {
			base[kv[i]] = kv[i+1]
		}
		var out []string
		for k, v := range base {
			out = append(out, k+"="+v)
		}
		return out
	}
	zitadel := []string{"AUTH_MODE=zitadel", "OIDC_ISSUER=https://issuer.example.com", "OIDC_CLIENT_ID=id", "OIDC_CLIENT_SECRET=s",
		"PUBLIC_URL=https://dispatch.example.com"}
	for _, v := range []string{canary, hexCanary} {
		controlWithUser := "https://user:" + v + "@127.0.0.1:18443"
		for _, c := range []struct {
			cmd  string
			env  []string
			name string // the setting the error must name
		}{
			{"check", []string{"PUBLIC_URL=https://user:" + v + "@dispatch.example.com"}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=http://user:" + v + "@dispatch.example.com"}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=https://dispatch.example.com/" + v}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=https://dispatch.example.com/?t=" + v}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=http://dispatch.example.com/?t=" + v}, "PUBLIC_URL"}, // the https rule, before the path rule
			{"check", []string{"PUBLIC_URL=ftp://" + v}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=http://[::1/" + v}, "PUBLIC_URL"},
			{"check", []string{"PUBLIC_URL=" + v}, "PUBLIC_URL"},
			{"check", []string{"AUTH_MODE=" + v}, "AUTH_MODE"},
			{"check", []string{"SESSION_TTL=" + v}, "SESSION_TTL"},
			{"check", []string{"SEED_DEMO_DATA=" + v}, "SEED_DEMO_DATA"},
			{"check", []string{"GA_MEASUREMENT_ID=" + v}, "GA_MEASUREMENT_ID"},
			{"check", []string{"SUITE_APPS=" + v}, "SUITE_APPS"},
			{"check", []string{"SUITE_APPS=Docs=" + v}, "SUITE_APPS"},
			{"check", []string{"SUITE_APPS=Docs=https://user:" + v + "@docs.example.com"}, "SUITE_APPS"},
			{"check", []string{"SUITE_APPS=Docs=http://docs.example.com/" + v}, "SUITE_APPS"},
			{"check", []string{"TRUSTED_PROXIES=" + v}, "TRUSTED_PROXIES"},
			{"check", append(zitadel, "OIDC_REDIRECT_URL=https://dispatch.example.com/"+v), "OIDC_REDIRECT_URL"},
			{"check", cp("VBCDX_LINK_ADDR", v), "VBCDX_LINK_ADDR"},
			{"check", cp("VBCDX_CONTROL_URL", controlWithUser), "VBCDX_CONTROL_URL"},
			{"check", cp("VBCDX_CONTROL_URL", v), "VBCDX_CONTROL_URL"},
			{"check", cp("VBCDX_SERVICE_CERT", "/nonexistent/"+v), "service certificate"},
			{"check", cp("VBCDX_SERVICE_CERT", "/dev/null", "VBCDX_SERVICE_KEY", "/nonexistent/"+v), "service key"},
			{"seed", []string{"DATABASE_URL=postgres://user:" + v + "@127.0.0.1:1/dispatch?connect_timeout=1"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://" + v + "@127.0.0.1:1/dispatch?connect_timeout=1"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u@127.0.0.1:1/" + v + "?connect_timeout=1"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u@127.0.0.1:1/db?sslmode=" + v}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u@127.0.0.1:1/db?sslpassword=" + v + "&sslmode=nope"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u@127.0.0.1:1/db?application_name=" + v + "&connect_timeout=1"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=" + v}, "DATABASE_URL"},
			// Malformed DSNs carrying a password: pgx's parse error text never
			// comes through (its masking misses a raw @ or / with a bad %).
			{"seed", []string{"DATABASE_URL=postgres://CU:SEC@" + v + "%zz@127.0.0.1:1/db"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u:" + v + "/x%zz@127.0.0.1:1/db"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u:" + v + "@[::1/db"}, "DATABASE_URL"},
			{"seed", []string{"DATABASE_URL=postgres://u@127.0.0.1:1/db?sslmode=nope&password=" + v}, "DATABASE_URL"},
			{"seed", []string{"DATA_DIR=/proc/" + v}, "DATA_DIR"},
			{"check", []string{"LISTEN_ADDR=" + v}, "LISTEN_ADDR"},
			{"healthcheck", []string{"LISTEN_ADDR=" + v}, "LISTEN_ADDR"},
			{"healthcheck", []string{"LISTEN_ADDR=127.0.0.1:" + v}, "LISTEN_ADDR"},
			{"check", []string{"LISTEN_ADDR=127.0.0.1:" + v}, "LISTEN_ADDR"},
			{"check", []string{"BOOTSTRAP_ADMIN_EMAIL=" + v, "BOOTSTRAP_ADMIN_PASSWORD=a long enough password 1"}, "BOOTSTRAP_ADMIN_EMAIL"},
			{"check", []string{"SUITE_APPS=Docs=https://docs.example.com/?token=" + v}, "SUITE_APPS"},
			{"check", []string{"SUITE_APPS=Docs=https://docs.example.com/#" + v}, "SUITE_APPS"},
			{"agent demo --url http://127.0.0.1:1/?t=" + v, []string{"DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "--url"},
			{"agent demo --url http://u:" + v + "@127.0.0.1:1", []string{"DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "--url"},
			{"agent demo --url http://" + v + "@127.0.0.1:1", []string{"DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "--url"},
			{"agent demo --url http://127.0.0.1:1/#" + v, []string{"DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "--url"},
			{"agent demo", []string{"DISPATCH_URL=http://127.0.0.1:1/?t=" + v, "DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "DISPATCH_URL"},
			{"agent demo", []string{"DISPATCH_URL=http://u:" + v + "@127.0.0.1:1", "DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "DISPATCH_URL"},
			{"agent demo --url ftp://user:" + v + "@127.0.0.1:1", []string{"DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "--url"},
			{"agent demo", []string{"DISPATCH_URL=ftp://user:" + v + "@127.0.0.1:1", "DISPATCH_AGENT_TOKEN=a", "DISPATCH_WORKSPACE_TOKEN=w"}, "DISPATCH_URL"},
		} {
			got := h.runEnv("", c.env, strings.Fields(c.cmd)...)
			label := c.cmd + " with " + strings.Join(c.env, " ")
			want := 1 // a failed check, a failed open
			if strings.HasPrefix(c.cmd, "agent") {
				want = 2 // a malformed --url is a usage error
			}
			if got.rc != want {
				t.Errorf("%s: rc %d, stderr %q; want rc %d", label, got.rc, got.stderr, want)
			}
			if strings.Contains(got.stdout+got.stderr, v) {
				t.Errorf("%s echoed the value: stdout %q, stderr %q", label, got.stdout, got.stderr)
			}
			if c.name != "" && !strings.Contains(got.stderr, c.name) {
				t.Errorf("%s: the error doesn't name %s: %q", label, c.name, got.stderr)
			}
		}
	}
}

// A bad LISTEN_ADDR stops serve before it opens anything, without repeating
// the value. A TRUSTED_PROXIES entry that would trust everyone is named by
// position, not shown.
func TestServeRefusesABadListenAddrFirst(t *testing.T) {
	h := newBinaryHarness(t)
	for _, v := range []string{canary, "127.0.0.1:" + hexCanary} {
		got := h.runEnv("", []string{"LISTEN_ADDR=" + v}, "serve")
		if got.rc != 1 || !strings.Contains(got.stderr, "LISTEN_ADDR must be") || strings.Contains(got.stdout+got.stderr, strings.TrimPrefix(v, "127.0.0.1:")) {
			t.Errorf("serve with LISTEN_ADDR=%s: rc %d, stderr %q", v, got.rc, got.stderr)
		}
	}
	if e := h.dataDirEntries(); len(e) != 0 {
		t.Fatalf("a bad LISTEN_ADDR still opened the store: DATA_DIR has %v", e)
	}
	got := h.runEnv("", []string{"TRUSTED_PROXIES=10.0.0.1,::/0"}, "check")
	if got.rc != 1 || !strings.Contains(got.stderr, "TRUSTED_PROXIES: entry 2 would let every client") || strings.Contains(got.stderr, "::/0") {
		t.Errorf("TRUSTED_PROXIES with ::/0: rc %d, stderr %q", got.rc, got.stderr)
	}
}
