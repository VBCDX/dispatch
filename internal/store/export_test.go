package store

import "context"

// OpenAt opens rawURL and applies migrations up to version max only.
func OpenAt(ctx context.Context, rawURL string, max int) (*Store, error) {
	s, err := open(rawURL)
	if err != nil {
		return nil, err
	}
	if err := s.migrateTo(ctx, max); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// MigrationLockClass is the advisory lock class that serialises migrations, for
// the test that checks the lock is per schema.
const MigrationLockClass = migrationLockClass

// WithLockAttemptHook returns ctx carrying f, which lockMigrations calls after
// an attempt to take the migration lock has failed. Tests use it to cancel at a
// known point instead of racing a wall clock.
func WithLockAttemptHook(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, lockAttemptKey{}, f)
}
