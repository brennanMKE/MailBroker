-- 0500: Gmail send-as aliases per account (issue 0025).
-- account_aliases lists the account's verified send-as addresses other than
-- its primary email; status computation counts mail to any of them as mail to
-- you. account_alias_refresh records when the list was last fetched from
-- Gmail (users.settings.sendAs.list), so sync can refresh it periodically.

CREATE TABLE account_aliases (
    account_id  INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    address     TEXT NOT NULL COLLATE NOCASE,
    PRIMARY KEY (account_id, address)
);

CREATE TABLE account_alias_refresh (
    account_id    INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    refreshed_at  INTEGER NOT NULL
);
