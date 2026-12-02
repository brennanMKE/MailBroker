-- 1600: threading headers per message (issue 0032).
-- In-Reply-To and References are kept so MailBroker can build threads from
-- headers for providers without native thread IDs, and rebuild them after a
-- change to the threading algorithm. "references" is an SQL keyword, so the
-- column takes the _header suffix like message_id_header.

ALTER TABLE messages ADD COLUMN in_reply_to TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN references_header TEXT NOT NULL DEFAULT '';
