package store

// Group change events (issue 0015).
//
// Contract for the web UI (0009): change a group's members or start date with
// EditGroup, which applies the change and queues one group_changes row per
// effective change in the same transaction. The sync engine consumes the
// queue with sync.Syncer.ProcessGroupChanges: it re-matches stored mail,
// backfills only what the change added, recomputes status and deletes the
// rows it handled. Code that changes members or the start date some other
// way (AddMember, RemoveMember, UpdateGroup) must queue the change itself
// with RecordGroupChange, or stored mail is not re-matched.

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// GroupChangeKind says what a group change did.
type GroupChangeKind string

const (
	// GroupMemberAdded: Member (MemberKind, Value) joined the group.
	GroupMemberAdded GroupChangeKind = "member_added"
	// GroupMemberRemoved: Member (MemberKind, Value) left the group.
	GroupMemberRemoved GroupChangeKind = "member_removed"
	// GroupStartDateChanged: the start date moved from OldStartDate to
	// NewStartDate.
	GroupStartDateChanged GroupChangeKind = "start_date"
)

// GroupChange is one queued change to a group.
type GroupChange struct {
	ID      int64
	GroupID int64
	Kind    GroupChangeKind
	// MemberKind and Value are set for member changes. Value is normalized.
	MemberKind MemberKind
	Value      string
	// OldStartDate and NewStartDate (YYYY-MM-DD) are set for start-date changes.
	OldStartDate string
	NewStartDate string
	CreatedAt    time.Time
}

// GroupEdit is a set of changes to one group, applied by EditGroup.
type GroupEdit struct {
	GroupID int64
	// StartDate, when not empty, is the new start date (YYYY-MM-DD).
	StartDate string
	// Add and Remove list members by Kind and Value (ID and GroupID are
	// ignored). Values are normalized as in AddMember.
	Add    []Member
	Remove []Member
}

// EditGroup applies e in one transaction and queues a GroupChange for each
// change that took effect: adding an existing member, removing a missing one
// or setting the current start date queues nothing. It returns the queued
// changes. A member in both Add and Remove is added, then removed.
func (s *Store) EditGroup(ctx context.Context, e GroupEdit) ([]GroupChange, error) {
	if e.StartDate != "" {
		if err := validDate(e.StartDate); err != nil {
			return nil, err
		}
	}
	type norm struct {
		kind  MemberKind
		value string
	}
	normalize := func(ms []Member) ([]norm, error) {
		out := make([]norm, 0, len(ms))
		for _, m := range ms {
			v, err := NormalizeMember(m.Kind, m.Value)
			if err != nil {
				return nil, err
			}
			out = append(out, norm{m.Kind, v})
		}
		return out, nil
	}
	add, err := normalize(e.Add)
	if err != nil {
		return nil, err
	}
	remove, err := normalize(e.Remove)
	if err != nil {
		return nil, err
	}

	var changes []GroupChange
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var oldStart string
		if err := tx.QueryRowContext(ctx, `SELECT start_date FROM groups WHERE id = ?`, e.GroupID).
			Scan(&oldStart); err != nil {
			return notFound(err)
		}
		now := s.now()
		record := func(c GroupChange) error {
			c.GroupID, c.CreatedAt = e.GroupID, now
			id, err := insertGroupChange(ctx, tx, c)
			if err != nil {
				return err
			}
			c.ID = id
			changes = append(changes, c)
			return nil
		}
		for _, m := range add {
			res, err := tx.ExecContext(ctx, `INSERT INTO group_members(group_id, kind, value) VALUES (?, ?, ?)
				ON CONFLICT(group_id, kind, value) DO NOTHING`, e.GroupID, m.kind, m.value)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if err := record(GroupChange{Kind: GroupMemberAdded, MemberKind: m.kind, Value: m.value}); err != nil {
					return err
				}
			}
		}
		for _, m := range remove {
			res, err := tx.ExecContext(ctx, `DELETE FROM group_members WHERE group_id = ? AND kind = ? AND value = ?`,
				e.GroupID, m.kind, m.value)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if err := record(GroupChange{Kind: GroupMemberRemoved, MemberKind: m.kind, Value: m.value}); err != nil {
					return err
				}
			}
		}
		if e.StartDate != "" && e.StartDate != oldStart {
			if _, err := tx.ExecContext(ctx, `UPDATE groups SET start_date = ? WHERE id = ?`,
				e.StartDate, e.GroupID); err != nil {
				return err
			}
			if err := record(GroupChange{Kind: GroupStartDateChanged,
				OldStartDate: oldStart, NewStartDate: e.StartDate}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: edit group %d: %w", e.GroupID, err)
	}
	return changes, nil
}

// RecordGroupChange queues a change that was already applied some other way
// (for example with AddMember or UpdateGroup). It returns the change's ID.
func (s *Store) RecordGroupChange(ctx context.Context, c GroupChange) (int64, error) {
	switch c.Kind {
	case GroupMemberAdded, GroupMemberRemoved:
		v, err := NormalizeMember(c.MemberKind, c.Value)
		if err != nil {
			return 0, err
		}
		c.Value = v
		c.OldStartDate, c.NewStartDate = "", ""
	case GroupStartDateChanged:
		if err := validDate(c.OldStartDate); err != nil {
			return 0, err
		}
		if err := validDate(c.NewStartDate); err != nil {
			return 0, err
		}
		c.MemberKind, c.Value = "", ""
	default:
		return 0, fmt.Errorf("store: unknown group change kind %q", c.Kind)
	}
	c.CreatedAt = s.now()
	id, err := insertGroupChange(ctx, s.db, c)
	if err != nil {
		return 0, fmt.Errorf("store: record group change: %w", err)
	}
	return id, nil
}

func insertGroupChange(ctx context.Context, db execer, c GroupChange) (int64, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO group_changes(group_id, kind, member_kind, member_value, old_start_date, new_start_date, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.GroupID, c.Kind, c.MemberKind, c.Value, c.OldStartDate, c.NewStartDate, toMillis(c.CreatedAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// PendingGroupChanges returns the queued changes, oldest first.
func (s *Store) PendingGroupChanges(ctx context.Context) ([]GroupChange, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, group_id, kind, member_kind, member_value, old_start_date, new_start_date, created_at
		FROM group_changes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GroupChange{}
	for rows.Next() {
		var c GroupChange
		var kind, mkind string
		var created int64
		if err := rows.Scan(&c.ID, &c.GroupID, &kind, &mkind, &c.Value, &c.OldStartDate, &c.NewStartDate,
			&created); err != nil {
			return nil, err
		}
		c.Kind, c.MemberKind, c.CreatedAt = GroupChangeKind(kind), MemberKind(mkind), fromMillis(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteGroupChanges removes handled changes from the queue. Missing IDs are
// ignored.
func (s *Store) DeleteGroupChanges(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM group_changes WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	return err
}

// ThreadIDs returns the internal IDs of every stored thread in every account.
func (s *Store) ThreadIDs(ctx context.Context) ([]int64, error) {
	return s.queryIDs(ctx, `SELECT id FROM threads ORDER BY id`)
}
