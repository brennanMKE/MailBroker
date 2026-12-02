package store

// Deleting a group (issue 0009). Deleting the groups row cascades to its
// members, status rows, key scopes and queued changes, but threads that were
// only in that group would keep their messages with no group. Only mail that
// matches some group is stored, so DeleteGroupAndPurge also deletes those
// threads. The purge is limited to the deleted group's own threads, so it
// can't race with a backfill that has stored a new thread (UpsertThread) but
// not yet associated it (AddThreadToGroup).

import (
	"context"
	"database/sql"
	"fmt"
)

// GroupOnlyThreadCount returns how many threads are in groupID and in no
// other group: the threads DeleteGroupAndPurge would delete.
func (s *Store) GroupOnlyThreadCount(ctx context.Context, groupID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM thread_group_status t
		WHERE t.group_id = ? AND NOT EXISTS (
			SELECT 1 FROM thread_group_status o WHERE o.thread_id = t.thread_id AND o.group_id <> t.group_id)`,
		groupID).Scan(&n)
	return n, err
}

// DeleteGroupAndPurge deletes a group with its members, status rows, key
// scopes and queued changes, and, in the same transaction, the threads (with
// their messages) that were in no other group. It returns the number of
// threads deleted, or ErrNotFound if there is no such group.
func (s *Store) DeleteGroupAndPurge(ctx context.Context, id int64) (int, error) {
	var purged int
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT thread_id FROM thread_group_status WHERE group_id = ?`, id)
		if err != nil {
			return err
		}
		var threads []int64
		for rows.Next() {
			var t int64
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return err
			}
			threads = append(threads, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := execOne(ctx, tx, `DELETE FROM groups WHERE id = ?`, id); err != nil {
			return err
		}
		if len(threads) == 0 {
			return nil
		}
		res, err := tx.ExecContext(ctx, `
			DELETE FROM threads WHERE id IN (`+placeholders(len(threads))+`)
			AND NOT EXISTS (SELECT 1 FROM thread_group_status WHERE thread_id = threads.id)`,
			int64Args(threads)...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		purged = int(n)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("store: delete group %d: %w", id, err)
	}
	return purged, nil
}
