package store_test

import (
	"context"
	"testing"

	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// droppedByTheMigration are the tables the drop migration removes.
var droppedByTheMigration = []string{
	"mfa_factors", "support_locks", "outbox", "outbox_consumers",
	"applied_events", "enrollment_tokens",
}

// populatedBeforeTheDrop fills one row into every table the migration removes,
// one into `message_blobs` (which stays: it is the only storage a blob body can
// occupy, `messages.body_blob_id` points into it, and the intended reader is
// not in the tree yet) and the records the product keeps around them. Every value is a
// plain literal: an untyped '{}' is jsonb on Postgres and TEXT on SQLite, so
// the same statement runs on both.
var populatedBeforeTheDrop = []string{
	`INSERT INTO users (id, email, name, created_at, updated_at)
	 VALUES ('u_keep', 'keep@example.com', 'Keep', 1, 1)`,
	`INSERT INTO orgs (id, name, status, audit_retention_days, created_at, created_by_kind, created_by_id, updated_at, rev)
	 VALUES ('org_keep', 'Keep Co', 'active', 365, 1, 'user', 'u_keep', 1, 0)`,
	`INSERT INTO workspaces (id, org_id, name, status, created_at, created_by_kind, created_by_id, updated_at, rev)
	 VALUES ('ws_keep', 'org_keep', 'Keep', 'active', 1, 'user', 'u_keep', 1, 0)`,
	`INSERT INTO messages (id, org_id, workspace_id, author_kind, author_id, body_storage, body_text, audience_mode, created_at, trk, delete_at)
	 VALUES ('msg_keep', 'org_keep', 'ws_keep', 'user', 'u_keep', 'inline', 'kept body', 'all', 1, 'trk_keep', 0)`,
	`INSERT INTO mfa_factors (id, user_id, type, created_at) VALUES ('mfa_keep', 'u_keep', 'totp', 1)`,
	`INSERT INTO support_locks (id, user_id, status, locked_at, locked_by_kind, locked_by_id, reason)
	 VALUES ('lock_keep', 'u_keep', 'active', 1, 'user', 'u_keep', 'a reason')`,
	`INSERT INTO outbox (id, type, schema_version, org_id, aggregate_kind, aggregate_id, aggregate_rev,
	                     origin_app, actor_kind, actor_label, occurred_at, trk, payload)
	 VALUES ('ob_keep', 'org.created', 1, 'org_keep', 'org', 'org_keep', 1,
	         'dispatch', 'user', 'Keep', 1, 'trk_ob', '{}')`,
	`INSERT INTO outbox_consumers (id, resume_token, updated_at) VALUES ('obc_keep', '{}', 1)`,
	`INSERT INTO applied_events (id, org_id, type, applied_at, delete_at)
	 VALUES ('ae_keep', 'org_keep', 'org.created', 1, 0)`,
	`INSERT INTO message_blobs (id, org_id, workspace_id, message_id, part, content_type, encoding,
	                            bytes, sha256, data, created_at, delete_at)
	 VALUES ('blob_keep', 'org_keep', 'ws_keep', 'msg_keep', 'body', 'text/plain; charset=utf-8', 'identity',
	         3, 'sha', 'abc', 1, 0)`,
	`INSERT INTO enrollment_tokens (id, org_id, app, component_kind, token_alg, token_hash, token_prefix,
	                                token_last4, token_issued_at, status, created_at, created_by_kind,
	                                created_by_id, expires_at, intent_name, intent_agent_id, intent_local)
	 VALUES ('enr_keep', 'org_keep', 'dispatch', 'dispatch_sidecar', 'sha256', 'hash', 'dsp_enr_', 'last',
	         1, 'pending', 1, 'user', 'u_keep', 2, 'a sidecar', 'ag_keep', '{}')`,
}

// TestUpgradeDropsUnusedTables upgrades a database that still has the tables
// the drop migration removes, with a row in every one of them, and checks the
// outcome on each backend: the six are gone, `message_blobs` and its row stay
// (messages read bodies from it), and the records the product keeps are still
// there, still readable.
//
// A mutation is the point of the fixture: deleting one DROP from the migration
// leaves that table, its row included, and this test fails naming it.
func TestUpgradeDropsUnusedTables(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		ctx := context.Background()
		old, err := store.OpenAt(ctx, b.URL, 7)
		if err != nil {
			t.Fatalf("open at the previous schema: %v", err)
		}
		for _, stmt := range populatedBeforeTheDrop {
			if _, err := old.DB().ExecContext(ctx, stmt); err != nil {
				t.Fatalf("populating the old schema: %v\n%s", err, stmt)
			}
		}
		old.Close()

		st := storetest.Open(t, b)
		tableExists := tableExistsPostgres
		if st.Dialect() == store.SQLite {
			tableExists = tableExistsSQLite
		}

		for _, table := range droppedByTheMigration {
			var n int
			if err := st.DB().QueryRowContext(ctx, tableExists, table).Scan(&n); err != nil {
				t.Fatalf("%s: reading the catalogue: %v", table, err)
			}
			if n != 0 {
				t.Errorf("%s still exists after the drop migration (%d)", table, n)
			}
		}

		// `message_blobs` is not dropped: it is the only storage a blob body can
		// occupy (`messages.body_blob_id` and `payload_blob_id` point into it),
		// so a `blob` body written before the 32 KiB cap would be unreadable
		// without it. Nothing reads the table yet: the intended reader
		// (`GetMessageBlob` / `ListMessageBlobs`) is not in the tree yet.
		var blobs int
		if err := st.DB().QueryRowContext(ctx, tableExists, "message_blobs").Scan(&blobs); err != nil {
			t.Fatalf("message_blobs: reading the catalogue: %v", err)
		}
		if blobs != 1 {
			t.Errorf("message_blobs is absent from the catalogue (%d), but it is the only storage a messages blob body can occupy", blobs)
		}
		var blobID, blobData string
		if err := st.DB().QueryRowContext(ctx,
			"SELECT id, data FROM message_blobs WHERE message_id = 'msg_keep'").Scan(&blobID, &blobData); err != nil {
			t.Fatalf("the message_blobs row did not survive: %v", err)
		}
		if blobID != "blob_keep" || blobData != "abc" {
			t.Errorf("message_blobs row = %q, %q; want the values written before the upgrade", blobID, blobData)
		}

		// The migration is recorded once, and it is this one.
		var applied int
		if err := st.DB().QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations WHERE version = 8").Scan(&applied); err != nil {
			t.Fatalf("schema_migrations: %v", err)
		}
		if applied != 1 {
			t.Errorf("migration 8 is recorded %d times, want 1", applied)
		}

		// Rows in the tables that stay are untouched: a drop must not be a
		// rebuild of the schema around it.
		var email, body string
		if err := st.DB().QueryRowContext(ctx,
			"SELECT email FROM users WHERE id = 'u_keep'").Scan(&email); err != nil {
			t.Fatalf("the user row did not survive: %v", err)
		}
		if err := st.DB().QueryRowContext(ctx,
			"SELECT body_text FROM messages WHERE id = 'msg_keep'").Scan(&body); err != nil {
			t.Fatalf("the message row did not survive: %v", err)
		}
		if email != "keep@example.com" || body != "kept body" {
			t.Errorf("kept rows = %q, %q; want the values written before the upgrade", email, body)
		}
	})
}

// The catalogue each backend keeps its table names in: sqlite_master, or the
// information_schema of the schema the connection resolves to. Both take one
// argument, the table name.
const tableExistsSQLite = `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
const tableExistsPostgres = `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`
