-- 2000: where an IMAP source found each stored message (issue 0042).
-- One row per copy: the mailbox, its UIDVALIDITY and the message's UID.
-- The same message (one source_id) can have copies in several mailboxes,
-- e.g. Gmail's All Mail and Sent. The IMAP source maps a server-side flag
-- change or expunge back to the stored message through these rows, and
-- removes a message only when every copy is gone. Gmail API messages have
-- none.

CREATE TABLE message_locations (
    message_id   INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    mailbox      TEXT NOT NULL,
    uidvalidity  INTEGER NOT NULL,
    uid          INTEGER NOT NULL,
    PRIMARY KEY (message_id, mailbox, uidvalidity, uid)
);
CREATE INDEX message_locations_mailbox ON message_locations(mailbox, uidvalidity, uid);
