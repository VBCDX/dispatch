-- Six tables the product never touched. They came over with the mock schema
-- and stayed when Dispatch grew its own records: no non-test Go reads or
-- writes them, no live table has a foreign key into them, no view or trigger
-- names them, and the demo seed fills none of them. A table nothing reads is
-- support the code does not have, and the next change to look at the schema
-- can mistake it for support that exists. The only test that names them is the
-- one asserting they are gone (`drop_unused_test.go`).
--
-- Two of them (`mfa_factors`, `support_locks`) cascade from `users`, which
-- stays; `enrollment_tokens` references `orgs` without cascading, and the rest
-- stand alone. Dropping them is the same statement on Postgres and on SQLite,
-- so this needs no dialect hook.
--
-- Five of the six are shared-suite tables (`0002_shared.sql`), so a suite auth
-- or outbox component must never be pointed at a database where this runs:
-- `mfa_factors`, `support_locks`, `outbox`, `outbox_consumers` and
-- `applied_events`. `enrollment_tokens` is Dispatch's own.
--
-- What stays, and why: `sidecars` still has readers (`internal/store/read.go`,
-- `internal/server/api_v1_admin.go`), so it cannot go before that read does.
-- The webhook tables, and the sealed rows inside `sealed_secrets`, go together
-- with the demo seed that fills them, so they are not dropped here.
--
-- `message_blobs` also stays, and not because something reads it today —
-- nothing does: `internal/server/api_messages.go` serves `m.Body.Preview` for a
-- `blob` body, and `docs/data-model.md` says nothing reads or writes the table
-- yet. It stays because it is the only storage a blob body can occupy:
-- `messages` has a CHECK requiring `body_blob_id` when `body_storage = 'blob'`
-- (`0003_dispatch.sql`), and `MessageBody.BlobID` / `Message.PayloadBlobID`
-- point into it. Nothing reads it today: the intended reader (`GetMessageBlob` /
-- `ListMessageBlobs`) is not in the tree yet. The table stays because it is the
-- only storage a blob body can occupy, and a DROP is irreversible. No code path
-- writes a blob row while `MaxBodyBytes` caps a body at 32 KiB, but a database
-- written before that cap (or by the over-64-KiB path `docs/data-model.md`
-- describes) can hold one.
DROP TABLE IF EXISTS outbox_consumers;
DROP TABLE IF EXISTS applied_events;
DROP TABLE IF EXISTS outbox;
DROP TABLE IF EXISTS mfa_factors;
DROP TABLE IF EXISTS support_locks;
DROP TABLE IF EXISTS enrollment_tokens;
