package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// R2's statement coverage for this command: the write failure its own helper
// reports, the password read the command has to hand back, and the one
// start-up refusal that costs a wait (the interactive prompt is in
// r2b11_pty_test.go, which needs a terminal). Each row names the statements
// it covers, as the earlier batches do.

// writeNew's write can fail after the file is open (a full disk is the real
// case). The file-size limit is the one write fault a test can inject without
// a product change: the kernel refuses the write with EFBIG and raises
// SIGXFSZ, which the default action would answer by killing the test binary.
// serial: it changes a process-wide limit and a signal disposition
func TestR2B11WriteNewReportsAWriteError(t *testing.T) {
	var saved syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &saved); err != nil {
		t.Fatal(err)
	}
	limited := saved
	limited.Cur = 1
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &saved); err != nil {
			t.Errorf("restoring RLIMIT_FSIZE: %v", err)
		}
	}()

	path := filepath.Join(t.TempDir(), "link.key")
	// link.go:52-55: the write fails, the file is closed, and the reason is
	// returned rather than swallowed.
	if err := writeNew(path, []byte("a key longer than the one byte this process may write"), 0o600); !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("link.go:52-55: writeNew = %v; want the file-size refusal EFBIG", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file the kernel refused was not created: %v", err)
	}
}

// A password read that fails for a reason the command cannot use is returned
// as itself, not as a usage error: the operator sees the read failure.
func TestR2B11UserCreateReportsAReadError(t *testing.T) {
	t.Parallel()
	readErr := errors.New("r2b11 the terminal went away")
	err := userCmd(context.Background(),
		[]string{"create", "--email", "a@example.com", "--password-stdin"},
		r2b9ErrReader{err: readErr}, io.Discard)
	// main.go:321: the error is not a password mismatch, so it is returned.
	if !errors.Is(err, readErr) {
		t.Fatalf("main.go:321: user create = %v; want the reader's error", err)
	}
	var usage usageError
	if errors.As(err, &usage) {
		t.Errorf("main.go:321: a read failure was reported as a usage error: %v", err)
	}
}

// A store directory the embedded server cannot create: the server's Start
// returns without becoming ready, and bus.Start reports it after its own
// 30-second ready wait. That wait is why the earlier batch left the row out
// (see TestR2B9ServeStartupErrors); every statement here is now the target, so
// it is paid once here. It also covers internal/bus's not-ready branch, which
// CI measures across every test by package.
func TestR2B11ServeRefusesAStoreDirTheBusCannotCreate(t *testing.T) {
	r2b9Env(t)
	_, dataDir := r2b9Local(t)
	// A regular file where the store directory's parent must be: the server
	// cannot create its store below it.
	blocker := filepath.Join(dataDir, "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATS_STORE_DIR", filepath.Join(blocker, "nats"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := serve(ctx)
	// main.go:135-137: the bus's refusal is serve's refusal, not a listener
	// that comes up without a bus behind it.
	if err == nil || !strings.Contains(err.Error(), "embedded NATS server did not become ready") {
		t.Fatalf("main.go:135-137: serve = %v; want the bus's not-ready error", err)
	}
}
