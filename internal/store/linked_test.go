package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// openTemp opens a fresh store for a test.
func openTemp(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), "sqlite://"+filepath.Join(t.TempDir(), "dispatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// adoptions makes this store report every adoption transaction it runs,
// and returns a function that reads the count.
func adoptions(t *testing.T, st *Store) func() int {
	t.Helper()
	n := 0
	st.adoptHook = func() { n++ }
	t.Cleanup(func() { st.adoptHook = nil })
	return func() int { return n }
}

// The rows are read first: a pair already in place is accepted with no
// adoption transaction, so the link request that follows the first (a GET
// included) does no write.
func TestEnsureLinkedWorkspaceAdoptsOnceThenOnlyReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTemp(t)
	count := adoptions(t, st)
	now := time.Now()

	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now); err != nil {
		t.Fatal(err)
	}
	if first := count(); first != 1 {
		t.Fatalf("first call ran %d adoption transactions, want 1", first)
	}
	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if second := count(); second != 1 {
		t.Fatalf("second call ran %d adoption transaction(s), want none", second-1)
	}
}

// A pair Dispatch made itself is never adopted, and the refusal is reported
// on every request: nothing about it is remembered.
func TestEnsureLinkedWorkspaceRefusesADispatchOwnedPairEveryTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTemp(t)
	count := adoptions(t, st)
	now := time.Now()

	if _, err := st.DB().ExecContext(ctx, `INSERT INTO orgs
		 (id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
		 VALUES ('org_own', 'Own', 'active', ?, 'user', 'u_own', ?, 0)`,
		now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.EnsureLinkedWorkspace(ctx, "org_own", "ws_own", now); !errors.Is(err, ErrNotLinked) {
			t.Fatalf("attempt %d: %v, want ErrNotLinked", i, err)
		}
	}
	if got := count(); got != 2 {
		t.Fatalf("refused pairs ran %d adoption transactions, want 2", got)
	}
}

// A workspace deleted by this same process is refused on the next link
// request: the rows are read every time, so the soft delete is seen, and the
// adoption transaction refuses a row that is no longer active.
func TestEnsureLinkedWorkspaceChecksADeletedPairAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTemp(t)
	now := time.Now()

	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now); err != nil {
		t.Fatal(err)
	}
	by := Actor{Kind: "system", ID: "test", Label: "test"}
	if err := st.DeleteWorkspace(ctx, "org_cp", "ws_cp", by, now); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_cp", now.Add(time.Hour)); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("after the workspace was deleted: %v, want ErrNotLinked", err)
	}
}

// The check is on the pair, not the org: a Dispatch-owned workspace in the
// control plane's org is refused, and does not ride on the org's row.
func TestEnsureLinkedWorkspaceChecksEveryPairOfAnAcceptedOrg(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTemp(t)
	now := time.Now()

	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_a", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO workspaces
		 (id, org_id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
		 VALUES ('ws_b', 'org_cp', 'B', 'active', ?, 'user', 'u_own', ?, 0)`,
		now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureLinkedWorkspace(ctx, "org_cp", "ws_b", now); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("ws_b in an accepted org: %v, want ErrNotLinked", err)
	}
}
