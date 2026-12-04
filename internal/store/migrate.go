package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLockClass is the Postgres advisory lock class that serialises
// migrations when several Dispatch instances start at once. The second key is
// the schema the connection is in, so processes migrating one schema still
// wait for each other, and two schemas in one database do not: the test suite
// builds a schema per test, and a database-wide lock made every test wait for
// every other test's migrations (measured on 2026-11-24: 12 schemas took 10.5
// times one schema's time, one at a time).
const migrationLockClass = 0x64697370 // "disp"

// migrationLockScope is the schema's half of that key, computed by the server
// so it matches whatever search_path the connection resolved. md5's first 32
// bits rather than hashtext: md5 is documented and its output is stable across
// releases, and a collision only makes two schemas share a lock.
const migrationLockScope = `('x' || substr(md5(coalesce(current_schema(), current_database())), 1, 8))::bit(32)::int`

const (
	migrationLockSQL   = `SELECT pg_try_advisory_lock($1::int4, ` + migrationLockScope + `)`
	migrationUnlockSQL = `SELECT pg_advisory_unlock($1::int4, ` + migrationLockScope + `)`
	// migrationLockPoll is how often a migration asks for the lock again
	// while another migration holds it.
	migrationLockPoll = 50 * time.Millisecond
)

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(prefix)
		if !ok || err != nil {
			return nil, fmt.Errorf("store: migration %q must be named NNNN_name.sql", e.Name())
		}
		body, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, name: e.Name(), sql: string(body)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	return ms, nil
}

// statements splits a migration file on semicolons that end a line, after
// dropping "--" comment lines, so each driver receives one statement at a time.
func statements(src string) []string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	var out []string
	for _, stmt := range strings.Split(b.String(), ";\n") {
		if stmt = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stmt), ";")); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

func (s *Store) migrate(ctx context.Context) error { return s.migrateTo(ctx, -1) }

// migrateTo applies pending migrations up to and including version max, or
// all of them when max is negative. Tests use it to build an older schema.
func (s *Store) migrateTo(ctx context.Context, max int) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if s.dialect == Postgres {
		if err := s.lockMigrations(ctx, conn); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), migrationUnlockSQL, migrationLockClass)
	}

	if _, err := conn.ExecContext(ctx,
		"CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at BIGINT NOT NULL)"); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	applied := map[int]bool{}
	rows, err := conn.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, m := range ms {
		if max >= 0 && m.version > max {
			break
		}
		if applied[m.version] {
			continue
		}
		if err := s.apply(ctx, conn, m); err != nil {
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
	}
	return nil
}

type lockAttemptKey struct{}

// notifyLockAttempt, used only by tests, receives the ctx of an opener that
// has just failed to take the migration lock. Nil in production: no caller
// sets it, and the lookup is one context value read (a walk up the parent
// chain, no allocation) on a contended path only.
func notifyLockAttempt(ctx context.Context) {
	if f, ok := ctx.Value(lockAttemptKey{}).(func()); ok && f != nil {
		f()
	}
}

// lockMigrations takes the migration lock for the schema conn resolves to,
// waiting until it is free or ctx ends.
//
// pg_try_advisory_lock in a loop, not pg_advisory_lock: a blocking call whose
// context is cancelled can leave the session holding a lock it never reported
// taking, and the pool would then carry that lock into every later migration
// of that schema. Here a lock is only ever held once an attempt returned true.
func (s *Store) lockMigrations(ctx context.Context, conn *sql.Conn) error {
	for {
		var got bool
		if err := conn.QueryRowContext(ctx, migrationLockSQL, migrationLockClass).Scan(&got); err != nil {
			return fmt.Errorf("store: migration lock: %w", err)
		}
		if got {
			return nil
		}
		notifyLockAttempt(ctx)
		select {
		case <-ctx.Done():
			return fmt.Errorf("store: migration lock: another process is migrating this schema: %w", ctx.Err())
		case <-time.After(migrationLockPoll):
		}
	}
}

// jsonbType matches the jsonb column type in migrations. Postgres keeps it;
// SQLite gets TEXT, since SQLite would give an unknown type name NUMERIC
// affinity and turn a JSON number into an integer.
var jsonbType = regexp.MustCompile(`(?i)\bjsonb\b`)

// ddl adapts one migration statement to the dialect.
func (s *Store) ddl(stmt string) string {
	if s.dialect == SQLite {
		return jsonbType.ReplaceAllString(stmt, "TEXT")
	}
	return stmt
}

func (s *Store) apply(ctx context.Context, conn *sql.Conn, m migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range statements(m.sql) {
		if _, err := tx.ExecContext(ctx, s.ddl(stmt)); err != nil {
			return fmt.Errorf("%w\n%s", err, stmt)
		}
	}
	if _, err := tx.ExecContext(ctx, s.q("INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)"),
		m.version, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
