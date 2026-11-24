-- Push for targeted messages. Each principal picks
-- how its deliveries wake it: push (Dispatch offers a pointer to the
-- control plane, which hands it to the principal's sidecar stream) or pull
-- (the principal lists its own pending deliveries). No row means push.
CREATE TABLE delivery_settings (
    org_id         TEXT NOT NULL,
    principal_kind TEXT NOT NULL CHECK (principal_kind IN ('user', 'agent')),
    principal_id   TEXT NOT NULL,
    delivery       TEXT NOT NULL CHECK (delivery IN ('push', 'pull')),
    updated_at     BIGINT NOT NULL,
    updated_by     TEXT NOT NULL,
    PRIMARY KEY (org_id, principal_kind, principal_id)
);

-- The push emitter's schedule: when a pending delivery is next offered,
-- and how many offers it has had (attempts counts only real tries: offers
-- the control plane routed to a stream).
ALTER TABLE deliveries ADD COLUMN next_attempt_at BIGINT;
ALTER TABLE deliveries ADD COLUMN offers INTEGER NOT NULL DEFAULT 0;
CREATE INDEX deliveries_due ON deliveries (state, next_attempt_at);
