// Package storetest gives tests a fresh database on every backend that is
// available: SQLite always, and Postgres when DISPATCH_TEST_POSTGRES_URL is
// set. CI sets DISPATCH_TEST_REQUIRE_POSTGRES=1 so a missing Postgres fails
// the run instead of silently testing SQLite only.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
)

// Backend is a database URL a test can open.
type Backend struct {
	Name string
	URL  string
}

// Backends returns one fresh, empty database per available backend.
func Backends(t testing.TB) []Backend {
	t.Helper()
	bs := []Backend{{Name: "sqlite", URL: "sqlite://" + filepath.Join(t.TempDir(), "dispatch.db")}}
	pg := os.Getenv("DISPATCH_TEST_POSTGRES_URL")
	if pg == "" {
		if os.Getenv("DISPATCH_TEST_REQUIRE_POSTGRES") == "1" {
			t.Fatal("DISPATCH_TEST_REQUIRE_POSTGRES=1 but DISPATCH_TEST_POSTGRES_URL is not set")
		}
		return bs
	}
	return append(bs, Backend{Name: "postgres", URL: freshSchema(t, pg)})
}

// Run calls fn once per backend as a subtest.
func Run(t *testing.T, fn func(t *testing.T, b Backend)) {
	for _, b := range Backends(t) {
		t.Run(b.Name, func(t *testing.T) { fn(t, b) })
	}
}

// setupWait bounds one setup step of a test: creating its schema, or opening
// and migrating its store. A loaded runner makes these slow; a step that really
// hangs must fail as the test that called it, with the reason, rather than at
// the package deadline, which throws away every other test's result (2026-11-24:
// internal/server's last test was inside its store open when the 10-minute
// package timeout hit).
const setupWait = 2 * time.Minute

// setupCtx is the context for one setup step, bounded by setupWait and by the
// test itself: t.Context() is cancelled when the test ends, so a step that
// outlives it stops too.
func setupCtx(t testing.TB) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), setupWait)
}

// Open returns an open, migrated store for b, closed when the test ends.
func Open(t testing.TB, b Backend) *store.Store {
	t.Helper()
	ctx, cancel := setupCtx(t)
	defer cancel()
	st, err := store.Open(ctx, b.URL)
	if err != nil {
		t.Fatalf("open %s: %v", b.Name, err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// freshSchema creates an empty Postgres schema and returns a URL whose
// search_path points at it, so tests never see each other's tables.
func freshSchema(t testing.TB, base string) string {
	t.Helper()
	schema := "t_" + strings.ToLower(rand.Text())
	db, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := setupCtx(t)
	defer cancel()
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer db.Close()
		// t.Context() is already cancelled when cleanups run, so this bound is
		// the only one: a drop that hangs must not hold the package open.
		ctx, cancel := context.WithTimeout(context.Background(), setupWait)
		defer cancel()
		_, _ = db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
	})
	dsn, err := testDSN(base, schema)
	if err != nil {
		t.Fatal(err)
	}
	return dsn
}

// testDSN points base at schema and turns synchronous_commit off.
//
// A store test on the CI runner is limited by how long a commit waits for
// the disk. synchronous_commit=off drops only what would survive a crash of
// the database server, which no test here simulates: a clean close, a reopen
// and every assertion behave the same. A test that is about crash durability
// must not use this helper.
func testDSN(base, schema string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("options", "-c synchronous_commit=off")
	// url.Values writes the space in the options value as "+", and pgx
	// percent-decodes the query without reading "+" as a space, so the
	// server received the parameter name "+synchronous_commit" and refused
	// every connection with SQLSTATE 42704. %20 is decoded as a space by
	// pgx and by libpq, which is what the server's options parser expects.
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	return u.String(), nil
}
