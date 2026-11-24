package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Delivery is one targeted message's wake-up record for one recipient:
// the pointer, never the message's body.
type Delivery struct {
	ID          string
	OrgID       string
	WorkspaceID string
	MessageID   string
	Seq         uint64
	Recipient   Recipient
	State       string // pending, acked or failed
	Attempts    int
	AckedAt     *time.Time
	AckedVia    string // push or pull, once acked
}

// DeliveryStates are the states a delivery list can ask for.
var DeliveryStates = []string{"pending", "acked", "failed"}

// DeliveryFilter picks a recipient's deliveries: one state, those after a
// stream sequence, oldest first.
type DeliveryFilter struct {
	State string
	After uint64
	Limit int
}

// ListDeliveries returns recipient's own deliveries in a workspace. Only
// the recipient's: nothing here can list another principal's.
func (s *Store) ListDeliveries(ctx context.Context, orgID, workspaceID string, recipient Recipient, f DeliveryFilter) ([]Delivery, error) {
	var out []Delivery
	err := s.queryRows(ctx,
		`SELECT id, message_id, seq, state, attempts, acked_at, acked_via FROM deliveries
		  WHERE org_id = ? AND workspace_id = ? AND recipient_kind = ? AND recipient_id = ? AND state = ? AND seq > ?
		  ORDER BY seq, id LIMIT ?`,
		[]any{orgID, workspaceID, recipient.Kind, recipient.ID, f.State, int64(f.After), clampLimit(f.Limit)},
		func(r rowScanner) error {
			d := Delivery{OrgID: orgID, WorkspaceID: workspaceID, Recipient: recipient}
			var seq int64
			var ackedAt sql.NullInt64
			var via sql.NullString
			if err := r.Scan(&d.ID, &d.MessageID, &seq, &d.State, &d.Attempts, &ackedAt, &via); err != nil {
				return err
			}
			d.Seq = uint64(seq)
			if ackedAt.Valid {
				t := time.UnixMilli(ackedAt.Int64).UTC()
				d.AckedAt = &t
			}
			d.AckedVia = via.String
			out = append(out, d)
			return nil
		})
	return out, err
}

// AckDelivery marks recipient's delivery id acked, by via (push or pull),
// and reports whether that changed it. Acking one already acked changes
// nothing and succeeds; a failed one becomes acked. A delivery that isn't recipient's, in this workspace, is
// ErrNotFound, exactly as one that doesn't exist.
//
// via must be push or pull; the deliveries table's CHECK refuses anything
// else.
func (s *Store) AckDelivery(ctx context.Context, orgID, workspaceID string, recipient Recipient, id, via string, now time.Time) (d Delivery, changed bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// Find the caller's own delivery first: that is the only place the
		// recipient is checked, so nothing below can touch another's.
		var seq int64
		var ackedAt sql.NullInt64
		var ackedVia sql.NullString
		d = Delivery{ID: id, OrgID: orgID, WorkspaceID: workspaceID, Recipient: recipient}
		err := tx.QueryRowContext(ctx, s.q(
			`SELECT message_id, seq, state, attempts, acked_at, acked_via FROM deliveries
			  WHERE id = ? AND org_id = ? AND workspace_id = ? AND recipient_kind = ? AND recipient_id = ?`),
			id, orgID, workspaceID, recipient.Kind, recipient.ID).Scan(&d.MessageID, &seq, &d.State, &d.Attempts, &ackedAt, &ackedVia)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		d.Seq = uint64(seq)
		if d.State == "acked" {
			t := time.UnixMilli(ackedAt.Int64).UTC()
			d.AckedAt, d.AckedVia = &t, ackedVia.String
			return nil
		}
		if _, err := tx.ExecContext(ctx, s.q(`UPDATE deliveries SET state = 'acked', acked_at = ?, acked_via = ? WHERE id = ?`),
			millis(now), via, id); err != nil {
			return err
		}
		t := now.UTC().Truncate(time.Millisecond)
		d.State, d.AckedAt, d.AckedVia, changed = "acked", &t, via, true
		return nil
	})
	if err != nil {
		return Delivery{}, false, err
	}
	return d, changed, nil
}

// The two ways a principal's deliveries wake it.
const (
	DeliveryPush = "push"
	DeliveryPull = "pull"
)

// DeliverySetting returns how principal's deliveries in org wake it: push
// unless the principal (or an org admin) chose pull.
func (s *Store) DeliverySetting(ctx context.Context, orgID string, principal Recipient) (string, error) {
	var d string
	err := s.db.QueryRowContext(ctx, s.q(
		`SELECT delivery FROM delivery_settings WHERE org_id = ? AND principal_kind = ? AND principal_id = ?`),
		orgID, principal.Kind, principal.ID).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryPush, nil
	}
	return d, err
}

// SetDeliverySetting records principal's choice in org and reports whether
// it changed. by is who set it (the principal, or an org admin). The
// table's CHECK refuses anything but push or pull.
func (s *Store) SetDeliverySetting(ctx context.Context, orgID string, principal Recipient, delivery, by string, now time.Time) (bool, error) {
	var changed bool
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var old string
		err := tx.QueryRowContext(ctx, s.q(
			`SELECT delivery FROM delivery_settings WHERE org_id = ? AND principal_kind = ? AND principal_id = ?`),
			orgID, principal.Kind, principal.ID).Scan(&old)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			old = DeliveryPush
			_, err = tx.ExecContext(ctx, s.q(
				`INSERT INTO delivery_settings (org_id, principal_kind, principal_id, delivery, updated_at, updated_by)
				 VALUES (?, ?, ?, ?, ?, ?)`),
				orgID, principal.Kind, principal.ID, delivery, millis(now), by)
		case err == nil:
			_, err = tx.ExecContext(ctx, s.q(
				`UPDATE delivery_settings SET delivery = ?, updated_at = ?, updated_by = ?
				  WHERE org_id = ? AND principal_kind = ? AND principal_id = ?`),
				delivery, millis(now), by, orgID, principal.Kind, principal.ID)
		}
		if err != nil {
			return err
		}
		changed = old != delivery
		return nil
	})
	return changed, err
}

// PushDue is one pending delivery the push emitter may offer now.
type PushDue struct {
	Delivery
	Offers int
}

// DuePushes returns up to limit pending deliveries to offer at now: a user
// recipient (core's streams are users' only today), whose setting is push
// (or unset), and whose next offer is due. Oldest first.
func (s *Store) DuePushes(ctx context.Context, now time.Time, limit int) ([]PushDue, error) {
	var out []PushDue
	err := s.queryRows(ctx,
		`SELECT d.id, d.org_id, d.workspace_id, d.message_id, d.seq, d.recipient_id, d.attempts, d.offers
		   FROM deliveries d
		   LEFT JOIN delivery_settings ds
		     ON ds.org_id = d.org_id AND ds.principal_kind = d.recipient_kind AND ds.principal_id = d.recipient_id
		  WHERE d.state = 'pending' AND d.recipient_kind = 'user'
		    AND (ds.delivery IS NULL OR ds.delivery = 'push')
		    AND (d.next_attempt_at IS NULL OR d.next_attempt_at <= ?)
		  ORDER BY d.created_at, d.id LIMIT ?`,
		[]any{millis(now), clampLimit(limit)},
		func(r rowScanner) error {
			var p PushDue
			var seq int64
			p.Recipient.Kind = "user"
			if err := r.Scan(&p.ID, &p.OrgID, &p.WorkspaceID, &p.MessageID, &seq, &p.Recipient.ID, &p.Attempts, &p.Offers); err != nil {
				return err
			}
			p.Seq, p.State = uint64(seq), "pending"
			out = append(out, p)
			return nil
		})
	return out, err
}

// PushOutcome is what one offer of a delivery did, for RecordPush.
type PushOutcome struct {
	Tried  bool      // the control plane routed it to a stream: a real try (attempts + 1)
	Fail   bool      // the delivery is now failed (Class says why)
	Class  string    // last_error_class; empty for a routed offer
	NextAt time.Time // when to offer it again (ignored when Fail)
}

// RecordPush records one offer of a pending delivery: one more offer, one
// more try when it was routed, the next offer's time, or failed. Only a
// delivery still pending is changed, so an ack that lands first always
// wins. It reports whether the row changed.
func (s *Store) RecordPush(ctx context.Context, id string, o PushOutcome, now time.Time) (bool, error) {
	tried := 0
	if o.Tried {
		tried = 1
	}
	state, next := "pending", any(millis(o.NextAt))
	if o.Fail {
		state, next = "failed", nil
	}
	res, err := s.db.ExecContext(ctx, s.q(
		`UPDATE deliveries SET state = ?, offers = offers + 1, attempts = attempts + ?,
		        last_attempt_at = ?, last_error_class = ?, next_attempt_at = ?
		  WHERE id = ? AND state = 'pending'`),
		state, tried, millis(now), nullable(o.Class), next, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FailPush marks a pending delivery failed with class, without an offer
// (it ran out of tries). Only a pending delivery is changed.
func (s *Store) FailPush(ctx context.Context, id, class string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, s.q(
		`UPDATE deliveries SET state = 'failed', last_attempt_at = ?, last_error_class = ?, next_attempt_at = NULL
		  WHERE id = ? AND state = 'pending'`),
		millis(now), class, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ExpirePending fails every delivery still pending that was created before
// cutoff (class expired), for push and pull alike: one offline principal
// must not keep a row and a retry schedule forever. The message stays
// readable by id. It returns how many it failed.
func (s *Store) ExpirePending(ctx context.Context, cutoff, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.q(
		`UPDATE deliveries SET state = 'failed', last_attempt_at = ?, last_error_class = 'expired', next_attempt_at = NULL
		  WHERE state = 'pending' AND created_at < ?`),
		millis(now), millis(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
