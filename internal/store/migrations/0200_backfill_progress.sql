-- 0200: per-group backfill progress (issue 0013).
-- One row per (account, group). A run covers the group's members (members_key)
-- from start_date. completed_at is NULL while the run is in progress; the
-- threads it has finished are listed in backfill_threads so an interrupted run
-- resumes where it stopped. A new run (earlier start date or other members)
-- resets the row and its thread list.

CREATE TABLE backfill_progress (
    account_id    INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    group_id      INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    start_date    TEXT NOT NULL,
    members_key   TEXT NOT NULL,
    threads_done  INTEGER NOT NULL DEFAULT 0,
    started_at    INTEGER NOT NULL,
    completed_at  INTEGER,
    updated_at    INTEGER NOT NULL,
    PRIMARY KEY (account_id, group_id)
);

CREATE TABLE backfill_threads (
    account_id       INTEGER NOT NULL,
    group_id         INTEGER NOT NULL,
    gmail_thread_id  TEXT NOT NULL,
    PRIMARY KEY (account_id, group_id, gmail_thread_id),
    FOREIGN KEY (account_id, group_id)
        REFERENCES backfill_progress(account_id, group_id) ON DELETE CASCADE
);
