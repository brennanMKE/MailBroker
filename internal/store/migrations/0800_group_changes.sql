-- 0800: group change queue (issue 0015).
-- The web UI (0009) records each membership or start-date change here, in the
-- same transaction as the change itself (Store.EditGroup). The sync engine
-- (sync.Syncer.ProcessGroupChanges) re-matches stored mail, backfills new
-- members and deletes the rows it has handled. Rows go with their group.

CREATE TABLE group_changes (
    id              INTEGER PRIMARY KEY,
    group_id        INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL CHECK (kind IN ('member_added', 'member_removed', 'start_date')),
    member_kind     TEXT NOT NULL DEFAULT '' CHECK (member_kind IN ('', 'address', 'domain')),
    member_value    TEXT NOT NULL DEFAULT '',
    old_start_date  TEXT NOT NULL DEFAULT '',
    new_start_date  TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
);
CREATE INDEX group_changes_group ON group_changes(group_id, id);
