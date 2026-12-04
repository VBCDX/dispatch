package store_test

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// pgSchemaLock takes the migration lock the same way internal/store does, for
// the schema the DSN's search_path resolves to. It repeats the key expression
// on purpose: if the shipped one changes, this raw lock stops matching and the
// test below fails instead of passing for the wrong reason.
const pgSchemaLock = `SELECT pg_try_advisory_lock($1::int4, ('x' || substr(md5(coalesce(current_schema(), current_database())), 1, 8))::bit(32)::int)`

// pgSchemaUnlock releases that lock.
const pgSchemaUnlock = `SELECT pg_advisory_unlock($1::int4, ('x' || substr(md5(coalesce(current_schema(), current_database())), 1, 8))::bit(32)::int)`

// Two processes migrating the same schema still take turns: while another
// session holds that schema's migration lock, an open waits for it and gives
// up when its context ends, naming the reason rather than blocking for ever.
func TestMigrationsOfASchemaWaitForItsLock(t *testing.T) {
	t.Parallel()
	b := onePostgresSchema(t)

	holder, err := sql.Open("pgx", b.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	// The lock belongs to a session, so it must be taken and released on the
	// same connection, never through the pool.
	conn, err := holder.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var got bool
	if err := conn.QueryRowContext(t.Context(), pgSchemaLock, store.MigrationLockClass).Scan(&got); err != nil {
		t.Fatalf("take the schema's migration lock: %v", err)
	}
	if !got {
		t.Fatal("could not take the schema's migration lock: nothing else should hold it")
	}

	// Cancel at a moment the test knows a lock attempt has failed, so no wall
	// clock decides the outcome: under load a deadline can expire inside a
	// query (connection setup or a slow attempt) and the error then names the
	// timeout instead of the lock.
	attempted := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(store.WithLockAttemptHook(t.Context(), func() {
		select {
		case attempted <- struct{}{}:
		default:
		}
	}))
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		st, err := store.Open(ctx, b.URL)
		if err == nil {
			st.Close()
		}
		errCh <- err
	}()
	select {
	case <-attempted:
	case <-time.After(30 * time.Second):
		// A liveness guard on a hang, not the thing being measured.
		t.Fatal("the open never tried the migration lock while another session held it")
	}
	cancel()
	err = <-errCh
	if err == nil {
		t.Fatal("an open succeeded while another session held the schema's migration lock")
	}
	if !strings.Contains(err.Error(), "another process is migrating this schema") {
		t.Fatalf("open error = %v, want the migration lock's own message", err)
	}

	if _, err := conn.ExecContext(t.Context(), pgSchemaUnlock, store.MigrationLockClass); err != nil {
		t.Fatalf("release the schema's migration lock: %v", err)
	}
	st, err := store.Open(t.Context(), b.URL)
	if err != nil {
		t.Fatalf("open after the lock was released: %v", err)
	}
	st.Close()
}

// The migration lock is per schema. Two schemas in one database are two
// independent sets of tables, so migrating one must not wait for the other;
// a database-wide lock made every test in the suite queue behind every other
// test's migrations, which is what put internal/server past its package
// timeout on 2026-11-24.
//
// The first schema is migrated, then a transaction holds schema_migrations
// exclusively, so a second open of that schema blocks inside its migration.
// While it is blocked there — it has already taken its migration lock — the
// second schema must still open.
func TestMigrationsOfOneSchemaDoNotWaitForAnother(t *testing.T) {
	t.Parallel()
	first, second := twoPostgresSchemas(t)
	firstSchema := schemaOf(t, first.URL)

	// Migrate the first schema completely, so its schema_migrations table
	// exists for the blocker to lock.
	st, err := store.Open(t.Context(), first.URL)
	if err != nil {
		t.Fatalf("open the first schema: %v", err)
	}
	defer st.Close()

	blocker, err := sql.Open("pgx", first.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	tx, err := blocker.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), "LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("hold schema_migrations: %v", err)
	}

	// A second open of the first schema: it takes that schema's migration lock
	// and then blocks on the table, which is where we want it.
	blockedCtx, stopBlocked := context.WithCancel(t.Context())
	defer stopBlocked()
	blocked := make(chan error, 1)
	go func() {
		s, err := store.Open(blockedCtx, first.URL)
		if err == nil {
			s.Close()
		}
		blocked <- err
	}()
	waitForMigrationHoldingTheTable(t, first.URL, firstSchema)

	// The other schema is free to migrate. A schema's own migrations take
	// well under a second here, so fifteen is a generous bound on a loaded
	// runner and still far short of the package deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	other, err := store.Open(ctx, second.URL)
	if err != nil {
		t.Fatalf("a second schema's migration waited for the first schema's: %v", err)
	}
	other.Close()

	stopBlocked()
	select {
	case <-blocked:
		// Either the cancelled open returns an error, or it finished once the
		// blocker is released below; both are fine, a hang is not.
	case <-time.After(30 * time.Second):
		t.Fatal("the blocked open did not return after its context was cancelled")
	}
}

// pgMigrationWaits counts the sessions waiting for a lock on schema_migrations
// in schema. A second open of that schema shows up here once it has passed the
// migration lock and reached the table the blocker holds.
const pgMigrationWaits = `
SELECT count(*)
FROM pg_locks l
JOIN pg_class c ON c.oid = l.relation
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = 'schema_migrations' AND NOT l.granted`

// pgMigrationLocks counts the granted migration advisory locks — the two-int
// form, which pg_locks reports with objsubid 2, the first key in classid. One
// schema may hold one; a migration that took no lock at all would show zero.
const pgMigrationLocks = `
SELECT count(*)
FROM pg_locks
WHERE locktype = 'advisory' AND objsubid = 2 AND granted AND classid::bigint = $1::bigint`

// waitForMigrationHoldingTheTable waits until the blocked open of schema has
// reached the table lock, so the test does not race an open that has not yet
// taken the migration lock.
func waitForMigrationHoldingTheTable(t *testing.T, dsn, schema string) {
	t.Helper()
	poll, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer poll.Close()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var waiting, locks int
		if err := poll.QueryRowContext(t.Context(), pgMigrationWaits, schema).Scan(&waiting); err != nil {
			t.Fatalf("count the migration's waits: %v", err)
		}
		if err := poll.QueryRowContext(t.Context(), pgMigrationLocks, store.MigrationLockClass).Scan(&locks); err != nil {
			t.Fatalf("count the migration locks: %v", err)
		}
		if waiting > 0 {
			// The blocked open passed the migration lock and is at the table,
			// so the lock it took must be visible: a migration that skipped
			// the lock entirely would let two processes race the same
			// CREATE TABLE, which is what the lock is for.
			if locks == 0 {
				t.Fatalf("the blocked open of %s runs its migration with no migration lock held", schema)
			}
			return
		}
	}
	t.Fatalf("the second open of %s never reached its table lock: the migration did not run", schema)
}

// twoPostgresSchemas returns two fresh, empty Postgres schemas, or skips when
// no Postgres is configured (CI sets DISPATCH_TEST_REQUIRE_POSTGRES=1, so a
// missing one fails there instead).
func twoPostgresSchemas(t *testing.T) (storetest.Backend, storetest.Backend) {
	t.Helper()
	var b []storetest.Backend
	for range 2 {
		for _, backend := range storetest.Backends(t) {
			if backend.Name == "postgres" {
				b = append(b, backend)
			}
		}
	}
	if len(b) != 2 {
		t.Skip("needs DISPATCH_TEST_POSTGRES_URL: SQLite has no advisory locks")
	}
	return b[0], b[1]
}

// onePostgresSchema returns one fresh, empty Postgres schema, or skips when no
// Postgres is configured.
func onePostgresSchema(t *testing.T) storetest.Backend {
	t.Helper()
	for _, b := range storetest.Backends(t) {
		if b.Name == "postgres" {
			return b
		}
	}
	t.Skip("needs DISPATCH_TEST_POSTGRES_URL: SQLite has no advisory locks")
	return storetest.Backend{}
}

// schemaOf is the schema a storetest DSN points at. The DSN carries a password,
// so nothing here repeats it.
func schemaOf(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse the test DSN: %v", err)
	}
	schema := u.Query().Get("search_path")
	if schema == "" {
		t.Fatal("the test DSN has no search_path")
	}
	return schema
}
