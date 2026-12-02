-- 1900: where each alias came from (issue 0035). 'provider' aliases are the
-- ones the mail source lists (Gmail's send-as addresses); every alias refresh
-- replaces them. 'manual' aliases are the ones you added or confirmed on the
-- account's Addresses page (IMAP can't list aliases); a refresh never
-- touches them. Every existing row came from Gmail.

ALTER TABLE account_aliases ADD COLUMN origin TEXT NOT NULL DEFAULT 'provider'
    CHECK (origin IN ('provider', 'manual'));
