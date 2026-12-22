-- +goose Up
-- Service keys: a credential for a program, with a small fixed set of
-- rights (issue #38). Sayso stores only the SHA-256 of a key.
CREATE TABLE service_keys (
    id           uuid PRIMARY KEY,
    name         text NOT NULL,
    key_hash     bytea NOT NULL UNIQUE,
    prefix       text NOT NULL,
    created_by   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    revoked_at   timestamptz,
    revoked_by   text
);
CREATE UNIQUE INDEX service_keys_active_name ON service_keys (lower(name)) WHERE revoked_at IS NULL;

ALTER TABLE audit_log DROP CONSTRAINT audit_log_actor_kind_check;
ALTER TABLE audit_log ADD CONSTRAINT audit_log_actor_kind_check CHECK (actor_kind IN ('user', 'system', 'github', 'service_key'));

-- +goose Down
ALTER TABLE audit_log DROP CONSTRAINT audit_log_actor_kind_check;
ALTER TABLE audit_log ADD CONSTRAINT audit_log_actor_kind_check CHECK (actor_kind IN ('user', 'system', 'github'));
DROP TABLE service_keys;
