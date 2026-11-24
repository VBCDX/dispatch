-- Targeted messages. A message sent with a "to" list is
-- readable only by its author and the principals listed here; its
-- messages row has targeted set. (audience_mode is the mock's agent-only
-- audience, kept as it is.) Each recipient also gets one delivery: the
-- record both wake-up transports (push and pull) share, pending until the
-- recipient acks it.

ALTER TABLE messages ADD COLUMN targeted BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE message_recipients (
    message_id     TEXT NOT NULL REFERENCES messages (id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL,
    workspace_id   TEXT NOT NULL,
    recipient_kind TEXT NOT NULL CHECK (recipient_kind IN ('user', 'agent')),
    recipient_id   TEXT NOT NULL,
    PRIMARY KEY (message_id, recipient_kind, recipient_id)
);
CREATE INDEX message_recipients_principal ON message_recipients (org_id, workspace_id, recipient_kind, recipient_id);

CREATE TABLE deliveries (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL,
    workspace_id     TEXT NOT NULL,
    message_id       TEXT NOT NULL REFERENCES messages (id) ON DELETE CASCADE,
    seq              BIGINT NOT NULL,
    recipient_kind   TEXT NOT NULL CHECK (recipient_kind IN ('user', 'agent')),
    recipient_id     TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending', 'acked', 'failed')),
    attempts         INTEGER NOT NULL,
    last_attempt_at  BIGINT,
    last_error_class TEXT,
    acked_at         BIGINT,
    acked_via        TEXT CHECK (acked_via IN ('push', 'pull')),
    created_at       BIGINT NOT NULL,
    UNIQUE (message_id, recipient_kind, recipient_id),
    CHECK (state <> 'acked' OR (acked_at IS NOT NULL AND acked_via IS NOT NULL))
);
CREATE INDEX deliveries_principal ON deliveries (org_id, workspace_id, recipient_kind, recipient_id, state, seq);
