package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// BackfillProgress is the state of a group's backfill in one account.
type BackfillProgress struct {
	AccountID int64
	GroupID   int64
	// StartDate (YYYY-MM-DD) and MembersKey identify what the run covers.
	StartDate   string
	MembersKey  string
	ThreadsDone int
	StartedAt   time.Time
	// CompletedAt is nil while the run is in progress.
	CompletedAt *time.Time
	UpdatedAt   time.Time
}

// Completed reports whether the run finished.
func (p BackfillProgress) Completed() bool { return p.CompletedAt != nil }

// GetBackfillProgress returns a group's backfill progress, or ErrNotFound if
// it was never backfilled in that account.
func (s *Store) GetBackfillProgress(ctx context.Context, accountID, groupID int64) (BackfillProgress, error) {
	p := BackfillProgress{AccountID: accountID, GroupID: groupID}
	var started, updated int64
	var completed sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT start_date, members_key, threads_done, started_at, completed_at, updated_at
		FROM backfill_progress WHERE account_id = ? AND group_id = ?`, accountID, groupID).
		Scan(&p.StartDate, &p.MembersKey, &p.ThreadsDone, &started, &completed, &updated)
	if err != nil {
		return BackfillProgress{}, notFound(err)
	}
	p.StartedAt = fromMillis(started)
	p.CompletedAt = timePtr(completed)
	p.UpdatedAt = fromMillis(updated)
	return p, nil
}

// StartBackfill begins or resumes a run covering members (membersKey) from
// startDate. An unfinished run with the same start date and members is
// resumed: its finished threads are kept. Otherwise the progress and its
// thread list are reset. It returns the progress to continue from.
func (s *Store) StartBackfill(ctx context.Context, accountID, groupID int64, startDate, membersKey string) (BackfillProgress, error) {
	if err := validDate(startDate); err != nil {
		return BackfillProgress{}, err
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var sd, mk string
		var completed sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT start_date, members_key, completed_at FROM backfill_progress
			WHERE account_id = ? AND group_id = ?`, accountID, groupID).Scan(&sd, &mk, &completed)
		if err == nil && !completed.Valid && sd == startDate && mk == membersKey {
			return nil // resume
		}
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		now := toMillis(s.now())
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM backfill_threads WHERE account_id = ? AND group_id = ?`, accountID, groupID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO backfill_progress(account_id, group_id, start_date, members_key, threads_done,
				started_at, completed_at, updated_at)
			VALUES (?, ?, ?, ?, 0, ?, NULL, ?)
			ON CONFLICT(account_id, group_id) DO UPDATE SET
				start_date = excluded.start_date, members_key = excluded.members_key,
				threads_done = 0, started_at = excluded.started_at, completed_at = NULL,
				updated_at = excluded.updated_at`,
			accountID, groupID, startDate, membersKey, now, now)
		return err
	})
	if err != nil {
		return BackfillProgress{}, fmt.Errorf("store: start backfill: %w", err)
	}
	return s.GetBackfillProgress(ctx, accountID, groupID)
}

// BackfillThreadsDone returns the source thread IDs the current run has finished.
func (s *Store) BackfillThreadsDone(ctx context.Context, accountID, groupID int64) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_thread_id FROM backfill_threads WHERE account_id = ? AND group_id = ?`, accountID, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		done[id] = true
	}
	return done, rows.Err()
}

// MarkBackfillThreadDone records that the current run finished a thread.
// Marking a thread twice is a no-op.
func (s *Store) MarkBackfillThreadDone(ctx context.Context, accountID, groupID int64, sourceThreadID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO backfill_threads(account_id, group_id, source_thread_id) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, accountID, groupID, sourceThreadID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return execOne(ctx, tx, `UPDATE backfill_progress SET threads_done = threads_done + 1, updated_at = ?
			WHERE account_id = ? AND group_id = ?`, toMillis(s.now()), accountID, groupID)
	})
}

// CompleteBackfill marks the current run finished and drops its thread list.
func (s *Store) CompleteBackfill(ctx context.Context, accountID, groupID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		now := toMillis(s.now())
		if err := execOne(ctx, tx, `UPDATE backfill_progress SET completed_at = ?, updated_at = ?
			WHERE account_id = ? AND group_id = ?`, now, now, accountID, groupID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM backfill_threads WHERE account_id = ? AND group_id = ?`, accountID, groupID)
		return err
	})
}

// ResetBackfill forgets a group's backfill progress in every account, so the
// next Backfill runs in full (e.g. after the change cursor expired).
func (s *Store) ResetBackfill(ctx context.Context, groupID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM backfill_progress WHERE group_id = ?`, groupID)
	return err
}
