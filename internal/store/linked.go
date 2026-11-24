package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// LinkedBy is who creates the rows for the control plane's orgs and
// workspaces in control-plane mode: the records are vbcdx-control's, and
// Dispatch keeps only what its own tables need to point at.
const (
	LinkedByKind = "system"
	LinkedByID   = "vbcdx-control"
)

// ErrNotLinked is a row with the asked-for id that Dispatch made itself (or
// a workspace in another org): never adopted as a control-plane one.
var ErrNotLinked = errors.New("store: the id belongs to a Dispatch org or workspace, not the control plane's")

// linkedActive reports whether a pair is already in place: both rows exist,
// were created for the control plane, the workspace is in that org, and
// both are active. It is one read, so a link request that arrives after the
// rows exist (a GET included) runs no write transaction.
func (s *Store) linkedActive(ctx context.Context, orgID, wsID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM orgs o
		    JOIN workspaces w ON w.org_id = o.id
		 WHERE o.id = ? AND w.id = ?
		   AND o.created_by_kind = ? AND o.created_by_id = ?
		   AND w.created_by_kind = ? AND w.created_by_id = ?
		   AND o.status = 'active' AND w.status = 'active'`),
		orgID, wsID, LinkedByKind, LinkedByID, LinkedByKind, LinkedByID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// EnsureLinkedWorkspace makes sure orgID and wsID (the control plane's ids,
// from a verified assertion) have their Dispatch rows, so messages can
// point at them. It creates what's missing and checks that what exists was
// created for the control plane, with the workspace in that org.
//
// A pair whose rows are already in place is accepted after one read, so a
// link request after the first does no write transaction. Nothing is
// remembered between requests: every request reads the rows, so a workspace
// deleted by another Dispatch instance, or deleted just before this check,
// is refused here exactly as the adoption transaction below refuses it.
func (s *Store) EnsureLinkedWorkspace(ctx context.Context, orgID, wsID string, now time.Time) error {
	ok, err := s.linkedActive(ctx, orgID, wsID)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	if s.adoptHook != nil {
		s.adoptHook()
	}
	ms := millis(now)
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO orgs (id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
			 VALUES (?, ?, 'active', ?, ?, ?, ?, 0) ON CONFLICT (id) DO NOTHING`),
			orgID, orgID, ms, LinkedByKind, LinkedByID, ms); err != nil {
			return err
		}
		var kind, by, status string
		if err := tx.QueryRowContext(ctx, s.q(`SELECT created_by_kind, created_by_id, status FROM orgs WHERE id = ?`), orgID).
			Scan(&kind, &by, &status); err != nil {
			return err
		}
		if kind != LinkedByKind || by != LinkedByID || status != "active" {
			return ErrNotLinked
		}
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO workspaces (id, org_id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
			 VALUES (?, ?, ?, 'active', ?, ?, ?, ?, 0) ON CONFLICT (id) DO NOTHING`),
			wsID, orgID, wsID, ms, LinkedByKind, LinkedByID, ms); err != nil {
			return err
		}
		var wsOrg string
		if err := tx.QueryRowContext(ctx, s.q(`SELECT org_id, created_by_kind, created_by_id, status FROM workspaces WHERE id = ?`), wsID).
			Scan(&wsOrg, &kind, &by, &status); err != nil {
			return err
		}
		if wsOrg != orgID || kind != LinkedByKind || by != LinkedByID || status != "active" {
			return ErrNotLinked
		}
		return nil
	})
}
