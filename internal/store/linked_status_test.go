package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// These tests use only the public store API, so they compile and fail
// against the cached implementation too: a pair accepted once is accepted
// again without reading the rows.

// A pair deleted through another Store on the same database is refused by
// the instance that accepted it earlier: more than one Dispatch instance on
// one configuration is supported, and only the deleting process would clear
// its own cache.
func TestEnsureLinkedWorkspaceRefusesAPairDeletedByAnotherStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := "sqlite://" + filepath.Join(t.TempDir(), "dispatch.db")
	a, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	now := time.Now()
	if err := a.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now); err != nil {
		t.Fatal(err)
	}
	by := Actor{Kind: "system", ID: "test", Label: "test"}
	if err := b.DeleteWorkspace(ctx, "org_cp", "ws_cp", by, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now.Add(time.Hour)); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("a pair deleted by another store: %v, want ErrNotLinked", err)
	}
}

// Every condition the check makes is read again on every request: a row
// changed in place (as another instance or a direct database change would)
// is refused, not answered from a check made earlier.
func TestEnsureLinkedWorkspaceReadsEveryCondition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// before runs once, after the pair was accepted.
		before string
		change string
	}{
		{
			name:   "org created by a user",
			change: `UPDATE orgs SET created_by_kind = 'user' WHERE id = 'org_cp'`,
		},
		{
			name:   "org created by another id",
			change: `UPDATE orgs SET created_by_id = 'u_own' WHERE id = 'org_cp'`,
		},
		{
			name:   "org not active",
			change: `UPDATE orgs SET status = 'deleted' WHERE id = 'org_cp'`,
		},
		{
			name:   "workspace created by a user",
			change: `UPDATE workspaces SET created_by_kind = 'user' WHERE id = 'ws_cp'`,
		},
		{
			name:   "workspace created by another id",
			change: `UPDATE workspaces SET created_by_id = 'u_own' WHERE id = 'ws_cp'`,
		},
		{
			name:   "workspace not active",
			change: `UPDATE workspaces SET status = 'deleted' WHERE id = 'ws_cp'`,
		},
		{
			name: "workspace in another org",
			before: `INSERT INTO orgs (id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
			         VALUES ('org_other', 'Other', 'active', 1, 'system', 'vbcdx-control', 1, 0)`,
			change: `UPDATE workspaces SET org_id = 'org_other' WHERE id = 'ws_cp'`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := openTemp(t)
			now := time.Now()
			if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now); err != nil {
				t.Fatal(err)
			}
			if c.before != "" {
				if _, err := st.DB().ExecContext(ctx, c.before); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.DB().ExecContext(ctx, c.change); err != nil {
				t.Fatalf("applying the change: %v", err)
			}
			if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now.Add(time.Hour)); !errors.Is(err, ErrNotLinked) {
				t.Fatalf("after %s: %v, want ErrNotLinked", c.name, err)
			}
		})
	}
}
