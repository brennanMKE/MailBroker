package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Thread is a Gmail thread in one account. ID is MailBroker's internal ID;
// GmailID is Gmail's thread ID (unique per account).
type Thread struct {
	ID            int64
	AccountID     int64
	GmailID       string
	Subject       string
	LastMessageAt time.Time
}

// Attachment records an attachment's metadata only; content is never stored.
type Attachment struct {
	Name     string
	MIMEType string
	Size     int64
}

// Message is a stored Gmail message. ID is internal; GmailID is Gmail's
// message ID (unique per account). ThreadID is the internal thread ID.
type Message struct {
	ID              int64
	AccountID       int64
	GmailID         string
	ThreadID        int64
	From            string
	To              string
	Cc              string
	Subject         string
	Date            string // raw Date header
	MessageIDHeader string
	InReplyTo       string // raw In-Reply-To header
	References      string // raw References header
	ListUnsubscribe string
	AutoSubmitted   string
	Labels          []string
	InternalDate    time.Time
	BodyText        string
	Attachments     []Attachment
}

// HasLabel reports whether the message carries the Gmail label ID.
func (m Message) HasLabel(label string) bool {
	for _, l := range m.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// UpsertThread creates the thread (account, Gmail ID) if it doesn't exist and
// returns its internal ID. Subject and LastMessageAt are kept up to date by
// UpsertMessage.
func (s *Store) UpsertThread(ctx context.Context, accountID int64, gmailThreadID string) (int64, error) {
	if gmailThreadID == "" {
		return 0, fmt.Errorf("store: thread gmail id is required")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO threads(account_id, gmail_id) VALUES (?, ?) ON CONFLICT(account_id, gmail_id) DO NOTHING`,
		accountID, gmailThreadID); err != nil {
		return 0, fmt.Errorf("store: upsert thread: %w", err)
	}
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM threads WHERE account_id = ? AND gmail_id = ?`, accountID, gmailThreadID).Scan(&id)
	return id, notFound(err)
}

const threadCols = `id, account_id, gmail_id, subject, last_message_at`

func scanThread(row interface{ Scan(...any) error }) (Thread, error) {
	var t Thread
	var last int64
	if err := row.Scan(&t.ID, &t.AccountID, &t.GmailID, &t.Subject, &last); err != nil {
		return Thread{}, notFound(err)
	}
	t.LastMessageAt = fromMillis(last)
	return t, nil
}

// GetThread returns a thread by internal ID.
func (s *Store) GetThread(ctx context.Context, id int64) (Thread, error) {
	return scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadCols+` FROM threads WHERE id = ?`, id))
}

// GetThreadByGmailID returns a thread by account and Gmail thread ID.
func (s *Store) GetThreadByGmailID(ctx context.Context, accountID int64, gmailID string) (Thread, error) {
	return scanThread(s.db.QueryRowContext(ctx,
		`SELECT `+threadCols+` FROM threads WHERE account_id = ? AND gmail_id = ?`, accountID, gmailID))
}

// DeleteThread removes a thread with its messages and status rows.
func (s *Store) DeleteThread(ctx context.Context, id int64) error {
	return execOne(ctx, s.db, `DELETE FROM threads WHERE id = ?`, id)
}

// UpsertMessage inserts or replaces a message identified by (AccountID,
// GmailID), with its attachments, and refreshes the thread summary. m.ThreadID
// must be an internal thread ID from UpsertThread. It returns the message ID.
func (s *Store) UpsertMessage(ctx context.Context, m Message) (int64, error) {
	if m.GmailID == "" || m.ThreadID == 0 {
		return 0, fmt.Errorf("store: message needs a gmail id and thread id")
	}
	labels, err := json.Marshal(nonNil(m.Labels))
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO messages(account_id, gmail_id, thread_id, from_header, to_header, cc_header,
				subject, date_header, message_id_header, in_reply_to, references_header,
				list_unsubscribe, auto_submitted, labels, internal_date, body_text)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, gmail_id) DO UPDATE SET
				thread_id = excluded.thread_id, from_header = excluded.from_header,
				to_header = excluded.to_header, cc_header = excluded.cc_header,
				subject = excluded.subject, date_header = excluded.date_header,
				message_id_header = excluded.message_id_header,
				in_reply_to = excluded.in_reply_to, references_header = excluded.references_header,
				list_unsubscribe = excluded.list_unsubscribe, auto_submitted = excluded.auto_submitted,
				labels = excluded.labels, internal_date = excluded.internal_date,
				body_text = excluded.body_text`,
			m.AccountID, m.GmailID, m.ThreadID, m.From, m.To, m.Cc, m.Subject, m.Date,
			m.MessageIDHeader, m.InReplyTo, m.References, m.ListUnsubscribe, m.AutoSubmitted, string(labels),
			toMillis(m.InternalDate), m.BodyText)
		if err != nil {
			return err
		}
		// SQLite 3.33 (bundled by the driver) has no RETURNING.
		if err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE account_id = ? AND gmail_id = ?`,
			m.AccountID, m.GmailID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE message_id = ?`, id); err != nil {
			return err
		}
		for _, a := range m.Attachments {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO attachments(message_id, name, mime_type, size) VALUES (?, ?, ?, ?)`,
				id, a.Name, a.MIMEType, a.Size); err != nil {
				return err
			}
		}
		return refreshThread(ctx, tx, m.ThreadID)
	})
	if err != nil {
		return 0, fmt.Errorf("store: upsert message: %w", err)
	}
	return id, nil
}

// refreshThread sets a thread's subject (from its first message) and
// last_message_at (from its newest message).
func refreshThread(ctx context.Context, tx *sql.Tx, threadID int64) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE threads SET
			subject = COALESCE((SELECT subject FROM messages WHERE thread_id = threads.id
				ORDER BY internal_date ASC, id ASC LIMIT 1), ''),
			last_message_at = COALESCE((SELECT max(internal_date) FROM messages WHERE thread_id = threads.id), 0)
		WHERE id = ?`, threadID)
	return err
}

// UpdateMessageLabels replaces a message's Gmail labels.
func (s *Store) UpdateMessageLabels(ctx context.Context, accountID int64, gmailID string, labels []string) error {
	b, err := json.Marshal(nonNil(labels))
	if err != nil {
		return err
	}
	return execOne(ctx, s.db,
		`UPDATE messages SET labels = ? WHERE account_id = ? AND gmail_id = ?`, string(b), accountID, gmailID)
}

// DeleteMessage removes a message by account and Gmail ID, and refreshes its
// thread. The thread row is kept even if it becomes empty.
func (s *Store) DeleteMessage(ctx context.Context, accountID int64, gmailID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var threadID int64
		err := tx.QueryRowContext(ctx,
			`SELECT thread_id FROM messages WHERE account_id = ? AND gmail_id = ?`,
			accountID, gmailID).Scan(&threadID)
		if err != nil {
			return notFound(err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM messages WHERE account_id = ? AND gmail_id = ?`, accountID, gmailID); err != nil {
			return err
		}
		return refreshThread(ctx, tx, threadID)
	})
}

// HasMessage reports whether a message is already stored.
func (s *Store) HasMessage(ctx context.Context, accountID int64, gmailID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE account_id = ? AND gmail_id = ?`, accountID, gmailID).Scan(&n)
	return n > 0, err
}

const messageCols = `id, account_id, gmail_id, thread_id, from_header, to_header, cc_header, subject,
	date_header, message_id_header, in_reply_to, references_header, list_unsubscribe, auto_submitted, labels, internal_date, body_text`

func scanMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var labels string
	var internal int64
	if err := row.Scan(&m.ID, &m.AccountID, &m.GmailID, &m.ThreadID, &m.From, &m.To, &m.Cc,
		&m.Subject, &m.Date, &m.MessageIDHeader, &m.InReplyTo, &m.References, &m.ListUnsubscribe, &m.AutoSubmitted,
		&labels, &internal, &m.BodyText); err != nil {
		return Message{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(labels), &m.Labels); err != nil {
		return Message{}, fmt.Errorf("store: message %d labels: %w", m.ID, err)
	}
	m.Labels = nonNil(m.Labels)
	m.InternalDate = fromMillis(internal)
	m.Attachments = []Attachment{}
	return m, nil
}

// GetMessage returns a message with attachments by internal ID.
func (s *Store) GetMessage(ctx context.Context, id int64) (Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageCols+` FROM messages WHERE id = ?`, id))
	if err != nil {
		return Message{}, err
	}
	return m, s.loadAttachments(ctx, []*Message{&m})
}

// GetMessageByGmailID returns a message with attachments by account and Gmail ID.
func (s *Store) GetMessageByGmailID(ctx context.Context, accountID int64, gmailID string) (Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageCols+` FROM messages WHERE account_id = ? AND gmail_id = ?`, accountID, gmailID))
	if err != nil {
		return Message{}, err
	}
	return m, s.loadAttachments(ctx, []*Message{&m})
}

// ListThreadMessages returns a thread's messages, oldest first, with attachments.
func (s *Store) ListThreadMessages(ctx context.Context, threadID int64) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+messageCols+` FROM messages WHERE thread_id = ? ORDER BY internal_date, id`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ptrs := make([]*Message, len(out))
	for i := range out {
		ptrs[i] = &out[i]
	}
	return out, s.loadAttachments(ctx, ptrs)
}

func (s *Store) loadAttachments(ctx context.Context, msgs []*Message) error {
	if len(msgs) == 0 {
		return nil
	}
	byID := make(map[int64]*Message, len(msgs))
	ids := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		byID[m.ID] = m
		ids = append(ids, m.ID)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT message_id, name, mime_type, size FROM attachments WHERE message_id IN (`+
			placeholders(len(ids))+`) ORDER BY id`, int64Args(ids)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid int64
		var a Attachment
		if err := rows.Scan(&mid, &a.Name, &a.MIMEType, &a.Size); err != nil {
			return err
		}
		byID[mid].Attachments = append(byID[mid].Attachments, a)
	}
	return rows.Err()
}

// Scope limits a query to groups. The zero value matches nothing; set All for
// unrestricted (admin) access. Agent queries pass the key's group IDs.
type Scope struct {
	All      bool
	GroupIDs []int64
}

// AllGroups is the unrestricted scope.
var AllGroups = Scope{All: true}

// GroupScope restricts to the given groups (none if empty).
func GroupScope(ids ...int64) Scope { return Scope{GroupIDs: ids} }

func (sc Scope) empty() bool { return !sc.All && len(sc.GroupIDs) == 0 }

// SearchHit is one message matching a full-text search.
type SearchHit struct {
	MessageID    int64
	ThreadID     int64
	AccountID    int64
	Subject      string
	From         string
	InternalDate time.Time
	// Snippet is an excerpt with matches wrapped in [ and ].
	Snippet string
}

// Search runs an FTS4 MATCH query over message subjects and bodies, newest
// first. In a group scope only threads associated with those groups (via
// thread_group_status) are searched. limit <= 0 means 50.
func (s *Store) Search(ctx context.Context, text string, scope Scope, limit int) ([]SearchHit, error) {
	text = strings.TrimSpace(text)
	if text == "" || scope.empty() {
		return []SearchHit{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT m.id, m.thread_id, m.account_id, m.subject, m.from_header, m.internal_date,
			snippet(messages_fts, '[', ']', '…', -1, 16)
		FROM messages_fts JOIN messages m ON m.id = messages_fts.docid
		WHERE messages_fts MATCH ?`
	args := []any{text}
	if !scope.All {
		q += ` AND m.thread_id IN (SELECT thread_id FROM thread_group_status WHERE group_id IN (` +
			placeholders(len(scope.GroupIDs)) + `))`
		args = append(args, int64Args(scope.GroupIDs)...)
	}
	q += ` ORDER BY m.internal_date DESC, m.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	defer rows.Close()
	out := []SearchHit{}
	for rows.Next() {
		var h SearchHit
		var at int64
		if err := rows.Scan(&h.MessageID, &h.ThreadID, &h.AccountID, &h.Subject, &h.From, &at, &h.Snippet); err != nil {
			return nil, err
		}
		h.InternalDate = fromMillis(at)
		out = append(out, h)
	}
	return out, rows.Err()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
