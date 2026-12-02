-- 0001: initial MailBroker schema.
-- Timestamps are INTEGER Unix milliseconds (UTC). Calendar dates are TEXT 'YYYY-MM-DD'.

CREATE TABLE accounts (
    id          INTEGER PRIMARY KEY,
    email       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    state       TEXT NOT NULL DEFAULT 'connected',
    last_error  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);

CREATE TABLE groups (
    id                      INTEGER PRIMARY KEY,
    name                    TEXT NOT NULL UNIQUE COLLATE NOCASE,
    start_date              TEXT NOT NULL,
    deadline_business_days  INTEGER NOT NULL DEFAULT 1 CHECK (deadline_business_days >= 0),
    created_at              INTEGER NOT NULL
);

CREATE TABLE group_members (
    id        INTEGER PRIMARY KEY,
    group_id  INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    kind      TEXT NOT NULL CHECK (kind IN ('address', 'domain')),
    value     TEXT NOT NULL CHECK (value = lower(value) AND value <> ''),
    UNIQUE (group_id, kind, value)
);
CREATE INDEX group_members_value ON group_members(value);

CREATE TABLE threads (
    id               INTEGER PRIMARY KEY,
    account_id       INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    gmail_id         TEXT NOT NULL,
    subject          TEXT NOT NULL DEFAULT '',
    last_message_at  INTEGER NOT NULL DEFAULT 0,
    UNIQUE (account_id, gmail_id)
);

CREATE TABLE messages (
    id                INTEGER PRIMARY KEY,
    account_id        INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    gmail_id          TEXT NOT NULL,
    thread_id         INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    from_header       TEXT NOT NULL DEFAULT '',
    to_header         TEXT NOT NULL DEFAULT '',
    cc_header         TEXT NOT NULL DEFAULT '',
    subject           TEXT NOT NULL DEFAULT '',
    date_header       TEXT NOT NULL DEFAULT '',
    message_id_header TEXT NOT NULL DEFAULT '',
    list_unsubscribe  TEXT NOT NULL DEFAULT '',
    auto_submitted    TEXT NOT NULL DEFAULT '',
    labels            TEXT NOT NULL DEFAULT '[]', -- JSON array of Gmail label IDs
    internal_date     INTEGER NOT NULL,
    body_text         TEXT NOT NULL DEFAULT '',
    UNIQUE (account_id, gmail_id)
);
CREATE INDEX messages_thread ON messages(thread_id, internal_date);

CREATE TABLE attachments (
    id          INTEGER PRIMARY KEY,
    message_id  INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    name        TEXT NOT NULL DEFAULT '',
    mime_type   TEXT NOT NULL DEFAULT '',
    size        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX attachments_message ON attachments(message_id);

-- Full-text index over subject and body. FTS4 (FTS5 needs a build tag in the
-- SQLCipher driver). It lives in the same encrypted file, so it is encrypted too.
CREATE VIRTUAL TABLE messages_fts USING fts4(subject, body_text, tokenize=unicode61);

CREATE TRIGGER messages_fts_ai AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(docid, subject, body_text) VALUES (new.id, new.subject, new.body_text);
END;
CREATE TRIGGER messages_fts_ad AFTER DELETE ON messages BEGIN
    DELETE FROM messages_fts WHERE docid = old.id;
END;
CREATE TRIGGER messages_fts_au AFTER UPDATE OF subject, body_text ON messages BEGIN
    DELETE FROM messages_fts WHERE docid = old.id;
    INSERT INTO messages_fts(docid, subject, body_text) VALUES (new.id, new.subject, new.body_text);
END;

-- One row per (thread, group) the thread belongs to. The row's existence is the
-- thread-to-group association; status is computed by the sync engine.
CREATE TABLE thread_group_status (
    thread_id       INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    group_id        INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    status          TEXT NOT NULL DEFAULT 'done'
                    CHECK (status IN ('needs_reply', 'waiting_on_them', 'done', 'dismissed')),
    awaiting_since  INTEGER,
    due_at          INTEGER,
    dismissed_by    TEXT NOT NULL DEFAULT '',
    dismissed_at    INTEGER,
    dismiss_note    TEXT NOT NULL DEFAULT '',
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (thread_id, group_id)
);
CREATE INDEX thread_group_status_group ON thread_group_status(group_id, status);

CREATE TABLE agent_keys (
    id          INTEGER PRIMARY KEY,
    name        TEXT NOT NULL,
    hash        BLOB NOT NULL UNIQUE, -- SHA-256 of the token
    created_at  INTEGER NOT NULL,
    revoked_at  INTEGER,
    last_used   INTEGER
);

CREATE TABLE agent_key_groups (
    key_id    INTEGER NOT NULL REFERENCES agent_keys(id) ON DELETE CASCADE,
    group_id  INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (key_id, group_id)
);

CREATE TABLE settings (
    key    TEXT PRIMARY KEY,
    value  TEXT NOT NULL
);

CREATE TABLE holidays (
    date   TEXT PRIMARY KEY,
    label  TEXT NOT NULL DEFAULT ''
);

CREATE TABLE audit_log (
    id          INTEGER PRIMARY KEY,
    at          INTEGER NOT NULL,
    actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('admin', 'agent', 'system')),
    key_id      INTEGER, -- agent key, when actor_kind = 'agent'
    actor_name  TEXT NOT NULL DEFAULT '',
    action      TEXT NOT NULL,
    args        TEXT NOT NULL DEFAULT '',
    outcome     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at);

CREATE TABLE sync_state (
    account_id  INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    history_id  TEXT NOT NULL,
    updated_at  INTEGER NOT NULL
);
