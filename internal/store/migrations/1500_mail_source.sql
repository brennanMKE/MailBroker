-- 1500: provider-neutral mail source (issue 0030; docs/design.md "Mail
-- access"). Sync reads every account through internal/mailsrc, so nothing in
-- the schema names Gmail any more:
--
--   * threads/messages.gmail_id become source_id: the source's own thread or
--     message ID, opaque and unique per account. Existing Gmail IDs stay valid
--     as they are.
--   * messages carry from_me and draft, set at sync time by the source. They
--     replace looking for the Gmail SENT and DRAFT labels; existing rows are
--     filled in from their labels. labels stays, as display-only provider
--     labels or flags.
--   * accounts carry a provider and the settings an IMAP account needs. The
--     IMAP password lives in the Keychain, never here.
--   * sync_state.history_id becomes cursor (an opaque string per account) and
--     backfill_threads.gmail_thread_id becomes source_thread_id.

ALTER TABLE threads RENAME COLUMN gmail_id TO source_id;
ALTER TABLE messages RENAME COLUMN gmail_id TO source_id;

ALTER TABLE messages ADD COLUMN from_me INTEGER NOT NULL DEFAULT 0 CHECK (from_me IN (0, 1));
ALTER TABLE messages ADD COLUMN draft INTEGER NOT NULL DEFAULT 0 CHECK (draft IN (0, 1));
-- labels is a JSON array of strings, so a quoted label can't match part of
-- another label.
UPDATE messages SET from_me = 1 WHERE labels LIKE '%"SENT"%';
UPDATE messages SET draft = 1 WHERE labels LIKE '%"DRAFT"%';

ALTER TABLE accounts ADD COLUMN provider TEXT NOT NULL DEFAULT 'gmail_api'
    CHECK (provider IN ('gmail_api', 'imap'));
ALTER TABLE accounts ADD COLUMN imap_host TEXT NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN imap_port INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN imap_username TEXT NOT NULL DEFAULT '';
-- 'tls' is implicit TLS (usually port 993); 'starttls' upgrades a plain
-- connection. Plaintext is not an option.
ALTER TABLE accounts ADD COLUMN imap_tls TEXT NOT NULL DEFAULT ''
    CHECK (imap_tls IN ('', 'tls', 'starttls'));

ALTER TABLE sync_state RENAME COLUMN history_id TO cursor;
ALTER TABLE backfill_threads RENAME COLUMN gmail_thread_id TO source_thread_id;
