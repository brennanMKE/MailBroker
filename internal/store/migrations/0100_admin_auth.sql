-- 0100: web admin sign-in (issue 0007): passkey credentials and admin sessions.
-- Timestamps are INTEGER Unix milliseconds (UTC).

-- One row per registered passkey. credential is the go-webauthn Credential
-- record as JSON (public key, sign count, flags, transports).
CREATE TABLE passkeys (
    id             INTEGER PRIMARY KEY,
    credential_id  BLOB NOT NULL UNIQUE,
    name           TEXT NOT NULL DEFAULT '',
    credential     TEXT NOT NULL,
    created_at     INTEGER NOT NULL,
    last_used      INTEGER
);

-- Signed-in admin sessions. Only the SHA-256 of the cookie token is stored.
CREATE TABLE admin_sessions (
    token_hash  BLOB PRIMARY KEY,
    csrf_token  TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
);
CREATE INDEX admin_sessions_expires ON admin_sessions(expires_at);
