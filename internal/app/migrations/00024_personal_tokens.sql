-- +goose Up
-- Personal tokens: a credential of one user for the sayso CLI. A request
-- with a personal token acts as that user, with the role of the user.
-- Sayso stores only the SHA-256 of a token.
CREATE TABLE personal_tokens (
    id           uuid PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES users (id),
    name         text NOT NULL,
    token_hash   bytea NOT NULL UNIQUE,
    prefix       text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_used_at timestamptz,
    revoked_at   timestamptz,
    revoked_by   text
);
CREATE INDEX personal_tokens_user ON personal_tokens (user_id, created_at DESC);

-- A CLI authorization is the one-time code that the browser gives to the
-- CLI after the user approves a sign-in. The CLI swaps the code and its
-- verifier for a personal token.
CREATE TABLE cli_authorizations (
    code_hash      bytea PRIMARY KEY,
    user_id        uuid NOT NULL REFERENCES users (id),
    name           text NOT NULL,
    challenge      text NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    used_at        timestamptz
);

-- +goose Down
DROP TABLE cli_authorizations;
DROP TABLE personal_tokens;
