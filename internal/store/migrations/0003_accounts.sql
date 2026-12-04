-- Optional visitor accounts. The address is stored encrypted; email_index is a
-- keyed hash used for lookup. A query belongs to an account only if it was sent
-- while signed in or added by its query id.
CREATE TABLE queries.accounts (
    id            BIGSERIAL PRIMARY KEY,
    email_index   BYTEA NOT NULL UNIQUE,
    email_sealed  BYTEA NOT NULL,
    password_hash TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    failed_logins INTEGER NOT NULL DEFAULT 0,
    locked_until  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE queries.sessions (
    token_hash BYTEA PRIMARY KEY,
    account_id BIGINT NOT NULL REFERENCES queries.accounts (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX sessions_account_idx ON queries.sessions (account_id);

ALTER TABLE queries.queries ADD COLUMN account_id BIGINT REFERENCES queries.accounts (id) ON DELETE SET NULL;
CREATE INDEX queries_account_idx ON queries.queries (account_id, created_at DESC, id DESC) WHERE account_id IS NOT NULL;
