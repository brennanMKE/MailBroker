package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ThreadingMessage is what header threading (model.AssignThreads) needs to
// know about a stored message: its IDs, its thread's source ID and the
// headers that link it to other messages.
type ThreadingMessage struct {
	SourceID       string // the message's source ID
	ThreadSourceID string // its thread's source ID
	MessageID      string // raw Message-ID header
	InReplyTo      string
	References     string
	Subject        string
	From, To, Cc   string
	InternalDate   time.Time
}

// ThreadingMessages returns every stored message of the account with its
// threading headers, oldest first. The IMAP source threads new mail against
// them (issue 0033).
func (s *Store) ThreadingMessages(ctx context.Context, accountID int64) ([]ThreadingMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.source_id, t.source_id, m.message_id_header, m.in_reply_to, m.references_header,
			m.subject, m.from_header, m.to_header, m.cc_header, m.internal_date
		FROM messages m JOIN threads t ON t.id = m.thread_id
		WHERE m.account_id = ?
		ORDER BY m.internal_date, m.id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("store: threading messages: %w", err)
	}
	defer rows.Close()
	var out []ThreadingMessage
	for rows.Next() {
		var m ThreadingMessage
		var at int64
		if err := rows.Scan(&m.SourceID, &m.ThreadSourceID, &m.MessageID, &m.InReplyTo, &m.References,
			&m.Subject, &m.From, &m.To, &m.Cc, &at); err != nil {
			return nil, err
		}
		m.InternalDate = fromMillis(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// MergeThreads moves the account's thread fromSourceID into intoSourceID:
// its messages, its group associations (a group the target already has
// keeps the target's status row; others keep their status, including a
// dismissal) and its finished-backfill records. The emptied thread is
// deleted. If the target doesn't exist yet, the thread is simply renamed.
// It returns the internal ID of the resulting thread, or 0 when neither
// thread exists.
func (s *Store) MergeThreads(ctx context.Context, accountID int64, fromSourceID, intoSourceID string) (int64, error) {
	if fromSourceID == "" || intoSourceID == "" {
		return 0, fmt.Errorf("store: merge threads needs two source ids")
	}
	var into int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		lookup := func(sid string) (int64, error) {
			var id int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM threads WHERE account_id = ? AND source_id = ?`,
				accountID, sid).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, nil
			}
			return id, err
		}
		from, err := lookup(fromSourceID)
		if err != nil {
			return err
		}
		if into, err = lookup(intoSourceID); err != nil {
			return err
		}
		if from == 0 || from == into {
			return nil
		}
		if into == 0 {
			into = from
			if _, err := tx.ExecContext(ctx, `UPDATE threads SET source_id = ? WHERE id = ?`, intoSourceID, from); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE OR IGNORE backfill_threads SET source_thread_id = ?
				WHERE account_id = ? AND source_thread_id = ?`, intoSourceID, accountID, fromSourceID)
			return err
		}
		for _, q := range []string{
			`UPDATE messages SET thread_id = ? WHERE thread_id = ?`,
			`INSERT OR IGNORE INTO thread_group_status(thread_id, group_id, status, awaiting_since, due_at,
				dismissed_by, dismissed_at, dismiss_note, updated_at)
			SELECT ?, group_id, status, awaiting_since, due_at, dismissed_by, dismissed_at, dismiss_note, updated_at
			FROM thread_group_status WHERE thread_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, into, from); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE backfill_threads SET source_thread_id = ?
			WHERE account_id = ? AND source_thread_id = ?`, intoSourceID, accountID, fromSourceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM backfill_threads WHERE account_id = ? AND source_thread_id = ?`,
			accountID, fromSourceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE id = ?`, from); err != nil {
			return err
		}
		return refreshThread(ctx, tx, into)
	})
	if err != nil {
		return 0, fmt.Errorf("store: merge thread %s into %s: %w", fromSourceID, intoSourceID, err)
	}
	return into, nil
}
