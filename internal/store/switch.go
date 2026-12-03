package store

// Switching an account from the Gmail API to IMAP (issue 0038). MailBroker
// no longer reads mail through the Gmail API; an account connected that way
// by an older version keeps its row, threads, statuses and group membership
// and is converted in place. Thread status, dismissals and group membership
// hang off the internal thread ID, and agent keys off groups, so keeping
// the rows keeps all of them. Only the source IDs change, to the ones the
// IMAP source gives the same mail, so the IMAP re-sync finds every stored
// message and thread instead of storing them again.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// IMAPSwitch says how to convert an account. The ID functions come from the
// IMAP source (imapsrc.MessageSourceID and imapsrc.GmailAPIThreadSourceID),
// so the store doesn't depend on its ID format.
type IMAPSwitch struct {
	// IMAP are the new connection settings.
	IMAP IMAPSettings
	// MessageID returns a message's IMAP source ID from its Message-ID
	// header, or "" when it has none.
	MessageID func(messageIDHeader string) string
	// ThreadID returns a thread's IMAP source ID from its Gmail API thread
	// ID, or "" when it can't be converted.
	ThreadID func(gmailThreadID string) string
}

// IMAPSwitchResult counts what SwitchToIMAP changed.
type IMAPSwitchResult struct {
	// Messages were re-keyed to their Message-ID.
	Messages int
	// Duplicates were stored twice under the Gmail API (e.g. a message you
	// sent to yourself) with the same Message-ID; IMAP sees one message, so
	// the extra rows were removed.
	Duplicates int
	// NoMessageID messages have no Message-ID header and keep their Gmail
	// ID. If the IMAP sync finds them again they are stored a second time.
	NoMessageID int
	// Threads were re-keyed to Gmail's thread ID as IMAP reports it.
	Threads int
}

// ErrNotGmailAPI is returned by SwitchToIMAP for an account that doesn't
// read through the Gmail API.
var ErrNotGmailAPI = errors.New("store: the account isn't a Gmail API account")

// SwitchToIMAP converts a Gmail API account to IMAP in place, in one
// transaction:
//
//   - the account row gets provider imap, the IMAP settings and the
//     connected state; its ID, email and creation time stay;
//   - each message's source ID becomes sw.MessageID of its Message-ID
//     header (duplicates are merged; see IMAPSwitchResult), and its Gmail
//     labels become IMAP flags (\Seen unless it was UNREAD), until the sync
//     refreshes them;
//   - each thread's source ID becomes sw.ThreadID of its Gmail thread ID;
//   - the sync cursor and backfill progress are cleared, so the next sync
//     pass backfills every group over IMAP;
//   - the Gmail send-as aliases become manual aliases, since IMAP can't
//     list them and they would otherwise never be refreshed.
//
// Thread rows, their group membership and status (dismissals included) and
// message rows keep their internal IDs. The caller saves the IMAP password
// first and removes the OAuth token after.
func (s *Store) SwitchToIMAP(ctx context.Context, accountID int64, sw IMAPSwitch) (IMAPSwitchResult, error) {
	var res IMAPSwitchResult
	if sw.MessageID == nil || sw.ThreadID == nil {
		return res, errors.New("store: IMAPSwitch needs MessageID and ThreadID")
	}
	if err := sw.IMAP.validate(); err != nil {
		return res, err
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		acct, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE id = ?`, accountID))
		if err != nil {
			return err
		}
		if !isGmailAPI(acct.Provider) {
			return ErrNotGmailAPI
		}
		if err := execOne(ctx, tx, `
			UPDATE accounts SET provider = ?, imap_host = ?, imap_port = ?, imap_username = ?, imap_tls = ?,
				state = ?, last_error = ''
			WHERE id = ?`,
			mailsrc.ProviderIMAP, strings.TrimSpace(sw.IMAP.Host), sw.IMAP.Port, strings.TrimSpace(sw.IMAP.Username),
			sw.IMAP.TLS, AccountConnected, accountID); err != nil {
			return err
		}
		if res.Messages, res.Duplicates, res.NoMessageID, err = rekeyMessages(ctx, tx, accountID, sw.MessageID); err != nil {
			return err
		}
		if res.Threads, err = rekeyThreads(ctx, tx, accountID, sw.ThreadID); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM sync_state WHERE account_id = ?`,
			`DELETE FROM backfill_progress WHERE account_id = ?`, // and backfill_threads
			`DELETE FROM account_alias_refresh WHERE account_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, accountID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE account_aliases SET origin = ? WHERE account_id = ?`, AliasManual, accountID)
		return err
	})
	if err != nil {
		return IMAPSwitchResult{}, fmt.Errorf("store: switch account %d to IMAP: %w", accountID, err)
	}
	return res, nil
}

// rekeyMessages gives every message of the account its IMAP source ID.
// Messages are taken oldest first, so of two rows with one Message-ID the
// older is kept; it takes FromMe from either.
func rekeyMessages(ctx context.Context, tx *sql.Tx, accountID int64, newID func(string) string) (moved, dups, noID int, err error) {
	type row struct {
		id, threadID int64
		header       string
		fromMe       bool
		labels       string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, thread_id, message_id_header, from_me, labels FROM messages
		WHERE account_id = ? ORDER BY internal_date, id`, accountID)
	if err != nil {
		return 0, 0, 0, err
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.threadID, &r.header, &r.fromMe, &r.labels); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}

	kept := map[string]int64{} // new source ID -> the row that has it
	for _, r := range all {
		flags, err := gmailLabelsToFlags(r.labels)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("labels of message %d: %w", r.id, err)
		}
		sid := newID(r.header)
		if sid == "" {
			noID++
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET labels = ? WHERE id = ?`, flags, r.id); err != nil {
				return 0, 0, 0, err
			}
			continue
		}
		if keep, ok := kept[sid]; ok {
			if r.fromMe {
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET from_me = 1 WHERE id = ?`, keep); err != nil {
					return 0, 0, 0, err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, r.id); err != nil {
				return 0, 0, 0, err
			}
			if err := refreshThread(ctx, tx, r.threadID); err != nil {
				return 0, 0, 0, err
			}
			dups++
			continue
		}
		kept[sid] = r.id
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET source_id = ?, labels = ? WHERE id = ?`,
			sid, flags, r.id); err != nil {
			return 0, 0, 0, err
		}
		moved++
	}
	return moved, dups, noID, nil
}

// gmailLabelsToFlags turns stored Gmail label IDs into the IMAP flags
// store.Unread reads for an IMAP account: \Seen unless the message was
// UNREAD. The next sync replaces them with the server's flags.
func gmailLabelsToFlags(labelsJSON string) (string, error) {
	var labels []string
	if labelsJSON != "" {
		if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
			return "", err
		}
	}
	if slices.Contains(labels, "UNREAD") {
		return "[]", nil
	}
	return `["\\Seen"]`, nil
}

// rekeyThreads gives every thread of the account its IMAP source ID.
func rekeyThreads(ctx context.Context, tx *sql.Tx, accountID int64, newID func(string) string) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, source_id FROM threads WHERE account_id = ?`, accountID)
	if err != nil {
		return 0, err
	}
	ids := map[int64]string{}
	for rows.Next() {
		var id int64
		var sid string
		if err := rows.Scan(&id, &sid); err != nil {
			rows.Close()
			return 0, err
		}
		ids[id] = sid
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for id, old := range ids {
		sid := newID(old)
		if sid == "" || sid == old {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET source_id = ? WHERE id = ?`, sid, id); err != nil {
			return n, fmt.Errorf("thread %d: %w", id, err)
		}
		n++
	}
	return n, nil
}
