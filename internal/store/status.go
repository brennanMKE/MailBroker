package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Status is a thread's reply state within one group.
type Status string

const (
	StatusNeedsReply    Status = "needs_reply"
	StatusWaitingOnThem Status = "waiting_on_them"
	StatusDone          Status = "done"
	StatusDismissed     Status = "dismissed"
)

// ThreadStatus is a thread's status in one group. A row exists for every group
// the thread belongs to; its existence is the thread-to-group association.
type ThreadStatus struct {
	ThreadID      int64
	GroupID       int64
	Status        Status
	AwaitingSince *time.Time
	DueAt         *time.Time
	// DismissedBy is who marked the thread "no reply needed", e.g. "admin" or
	// "key:<id>". Empty when not dismissed.
	DismissedBy string
	DismissedAt *time.Time
	DismissNote string
	UpdatedAt   time.Time
}

const statusCols = `thread_id, group_id, status, awaiting_since, due_at, dismissed_by, dismissed_at, dismiss_note, updated_at`

func scanStatus(row interface{ Scan(...any) error }) (ThreadStatus, error) {
	var ts ThreadStatus
	var status string
	var awaiting, due, dismissedAt sql.NullInt64
	var updated int64
	if err := row.Scan(&ts.ThreadID, &ts.GroupID, &status, &awaiting, &due,
		&ts.DismissedBy, &dismissedAt, &ts.DismissNote, &updated); err != nil {
		return ThreadStatus{}, notFound(err)
	}
	ts.Status = Status(status)
	ts.AwaitingSince = timePtr(awaiting)
	ts.DueAt = timePtr(due)
	ts.DismissedAt = timePtr(dismissedAt)
	ts.UpdatedAt = fromMillis(updated)
	return ts, nil
}

// AddThreadToGroup associates a thread with a group (status done) if it isn't already.
func (s *Store) AddThreadToGroup(ctx context.Context, threadID, groupID int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO thread_group_status(thread_id, group_id, status, updated_at) VALUES (?, ?, 'done', ?)
		ON CONFLICT(thread_id, group_id) DO NOTHING`, threadID, groupID, toMillis(s.now()))
	return err
}

// RemoveThreadFromGroup drops a thread's association (and status) for a group.
func (s *Store) RemoveThreadFromGroup(ctx context.Context, threadID, groupID int64) error {
	return execOne(ctx, s.db,
		`DELETE FROM thread_group_status WHERE thread_id = ? AND group_id = ?`, threadID, groupID)
}

// ThreadGroupIDs returns the groups a thread belongs to.
func (s *Store) ThreadGroupIDs(ctx context.Context, threadID int64) ([]int64, error) {
	return s.queryIDs(ctx, `SELECT group_id FROM thread_group_status WHERE thread_id = ? ORDER BY group_id`, threadID)
}

// GroupThreadIDs returns the threads associated with a group.
func (s *Store) GroupThreadIDs(ctx context.Context, groupID int64) ([]int64, error) {
	return s.queryIDs(ctx, `SELECT thread_id FROM thread_group_status WHERE group_id = ? ORDER BY thread_id`, groupID)
}

// SetThreadStatus upserts the computed status, awaiting time and due time for
// a thread in a group. Dismissal fields are left unchanged.
func (s *Store) SetThreadStatus(ctx context.Context, ts ThreadStatus) error {
	switch ts.Status {
	case StatusNeedsReply, StatusWaitingOnThem, StatusDone, StatusDismissed:
	default:
		return fmt.Errorf("store: unknown status %q", ts.Status)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO thread_group_status(thread_id, group_id, status, awaiting_since, due_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, group_id) DO UPDATE SET
			status = excluded.status, awaiting_since = excluded.awaiting_since,
			due_at = excluded.due_at, updated_at = excluded.updated_at`,
		ts.ThreadID, ts.GroupID, ts.Status, nullMillis(ts.AwaitingSince), nullMillis(ts.DueAt), toMillis(s.now()))
	return err
}

// Dismiss marks a thread "no reply needed" in a group and sets its status to dismissed.
func (s *Store) Dismiss(ctx context.Context, threadID, groupID int64, by, note string) error {
	now := toMillis(s.now())
	return execOne(ctx, s.db, `
		UPDATE thread_group_status SET status = 'dismissed', dismissed_by = ?, dismissed_at = ?,
			dismiss_note = ?, updated_at = ?
		WHERE thread_id = ? AND group_id = ?`, by, now, note, now, threadID, groupID)
}

// ClearDismissal removes a dismissal. The status is left for the caller to
// recompute.
func (s *Store) ClearDismissal(ctx context.Context, threadID, groupID int64) error {
	return execOne(ctx, s.db, `
		UPDATE thread_group_status SET dismissed_by = '', dismissed_at = NULL, dismiss_note = '', updated_at = ?
		WHERE thread_id = ? AND group_id = ?`, toMillis(s.now()), threadID, groupID)
}

// GetThreadStatus returns a thread's status in one group.
func (s *Store) GetThreadStatus(ctx context.Context, threadID, groupID int64) (ThreadStatus, error) {
	return scanStatus(s.db.QueryRowContext(ctx,
		`SELECT `+statusCols+` FROM thread_group_status WHERE thread_id = ? AND group_id = ?`, threadID, groupID))
}

// StatusFilter selects thread status rows.
type StatusFilter struct {
	Scope    Scope
	Statuses []Status // empty means any
	// Since keeps threads whose last message is at or after this time.
	Since time.Time
	Limit int // <= 0 means no limit
}

// ListThreadStatuses returns status rows matching f, newest thread activity first.
func (s *Store) ListThreadStatuses(ctx context.Context, f StatusFilter) ([]ThreadStatus, error) {
	if f.Scope.empty() {
		return []ThreadStatus{}, nil
	}
	q := `SELECT s.thread_id, s.group_id, s.status, s.awaiting_since, s.due_at, s.dismissed_by,
			s.dismissed_at, s.dismiss_note, s.updated_at
		FROM thread_group_status s JOIN threads t ON t.id = s.thread_id WHERE 1 = 1`
	var args []any
	if !f.Scope.All {
		q += ` AND s.group_id IN (` + placeholders(len(f.Scope.GroupIDs)) + `)`
		args = append(args, int64Args(f.Scope.GroupIDs)...)
	}
	if len(f.Statuses) > 0 {
		q += ` AND s.status IN (` + placeholders(len(f.Statuses)) + `)`
		for _, st := range f.Statuses {
			args = append(args, string(st))
		}
	}
	if !f.Since.IsZero() {
		q += ` AND t.last_message_at >= ?`
		args = append(args, toMillis(f.Since))
	}
	q += ` ORDER BY t.last_message_at DESC, s.thread_id, s.group_id`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ThreadStatus{}
	for rows.Next() {
		ts, err := scanStatus(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}

func (s *Store) queryIDs(ctx context.Context, q string, args ...any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
