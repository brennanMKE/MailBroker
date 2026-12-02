package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SettingTimeZone is the settings key for the IANA time zone name.
const SettingTimeZone = "time_zone"

// GetSetting returns a setting's value, or ErrNotFound if it isn't set.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v, notFound(err)
}

// SetSetting stores a setting.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

// DeleteSetting removes a setting. Removing one that isn't set is not an error.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return err
}

// ClearTimeZone removes the configured time zone, so the server's own zone
// is used again (TimeZone returns "").
func (s *Store) ClearTimeZone(ctx context.Context) error {
	return s.DeleteSetting(ctx, SettingTimeZone)
}

// TimeZone returns the configured IANA time zone name, or "" if unset.
func (s *Store) TimeZone(ctx context.Context) (string, error) {
	v, err := s.GetSetting(ctx, SettingTimeZone)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return v, err
}

// SetTimeZone validates and stores the IANA time zone name.
func (s *Store) SetTimeZone(ctx context.Context, name string) error {
	if _, err := time.LoadLocation(name); err != nil || name == "" {
		return fmt.Errorf("store: unknown time zone %q", name)
	}
	return s.SetSetting(ctx, SettingTimeZone, name)
}

// Holiday is a non-business date.
type Holiday struct {
	Date  string // YYYY-MM-DD
	Label string
}

// AddHoliday adds or relabels a holiday.
func (s *Store) AddHoliday(ctx context.Context, h Holiday) error {
	if err := validDate(h.Date); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO holidays(date, label) VALUES (?, ?) ON CONFLICT(date) DO UPDATE SET label = excluded.label`,
		h.Date, strings.TrimSpace(h.Label))
	return err
}

// RemoveHoliday removes a holiday.
func (s *Store) RemoveHoliday(ctx context.Context, date string) error {
	return execOne(ctx, s.db, `DELETE FROM holidays WHERE date = ?`, date)
}

// ListHolidays returns holidays in date order.
func (s *Store) ListHolidays(ctx context.Context) ([]Holiday, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT date, label FROM holidays ORDER BY date`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Holiday{}
	for rows.Next() {
		var h Holiday
		if err := rows.Scan(&h.Date, &h.Label); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SyncState is an account's incremental-sync position.
type SyncState struct {
	AccountID int64
	// Cursor is the mail source's opaque change position (mailsrc.Profile).
	Cursor    string
	UpdatedAt time.Time
}

// GetSyncState returns an account's stored change cursor, or ErrNotFound.
func (s *Store) GetSyncState(ctx context.Context, accountID int64) (SyncState, error) {
	st := SyncState{AccountID: accountID}
	var updated int64
	err := s.db.QueryRowContext(ctx,
		`SELECT cursor, updated_at FROM sync_state WHERE account_id = ?`, accountID).Scan(&st.Cursor, &updated)
	if err != nil {
		return SyncState{}, notFound(err)
	}
	st.UpdatedAt = fromMillis(updated)
	return st, nil
}

// SetSyncCursor records an account's latest change cursor.
func (s *Store) SetSyncCursor(ctx context.Context, accountID int64, cursor string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sync_state(account_id, cursor, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET cursor = excluded.cursor, updated_at = excluded.updated_at`,
		accountID, cursor, toMillis(s.now()))
	return err
}

// ActorKind says who performed an audited action.
type ActorKind string

const (
	ActorAdmin  ActorKind = "admin"
	ActorAgent  ActorKind = "agent"
	ActorSystem ActorKind = "system"
)

// AuditEntry is one audit log row.
type AuditEntry struct {
	ID        int64
	At        time.Time
	ActorKind ActorKind
	KeyID     *int64 // agent key, for agent actions
	ActorName string
	Action    string // tool name, route or admin action
	Args      string // JSON-encoded arguments
	Outcome   string
}

// AppendAudit writes an audit entry. A zero At means now.
func (s *Store) AppendAudit(ctx context.Context, e AuditEntry) (int64, error) {
	if e.Action == "" {
		return 0, fmt.Errorf("store: audit action is required")
	}
	if e.At.IsZero() {
		e.At = s.now()
	}
	var key any
	if e.KeyID != nil {
		key = *e.KeyID
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_log(at, actor_kind, key_id, actor_name, action, args, outcome)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		toMillis(e.At), e.ActorKind, key, e.ActorName, e.Action, e.Args, e.Outcome)
	if err != nil {
		return 0, fmt.Errorf("store: append audit: %w", err)
	}
	return res.LastInsertId()
}

// ListAudit returns audit entries newest first. beforeID > 0 pages to entries
// older than that ID; limit <= 0 means 100.
func (s *Store) ListAudit(ctx context.Context, beforeID int64, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT id, at, actor_kind, key_id, actor_name, action, args, outcome FROM audit_log`
	var args []any
	if beforeID > 0 {
		q += ` WHERE id < ?`
		args = append(args, beforeID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		var kind string
		var key sql.NullInt64
		if err := rows.Scan(&e.ID, &at, &kind, &key, &e.ActorName, &e.Action, &e.Args, &e.Outcome); err != nil {
			return nil, err
		}
		e.At = fromMillis(at)
		e.ActorKind = ActorKind(kind)
		if key.Valid {
			k := key.Int64
			e.KeyID = &k
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LastAgentCall returns the time of the newest agent entry in the audit log.
// ok is false when no agent has made a call yet.
func (s *Store) LastAgentCall(ctx context.Context) (at time.Time, ok bool, err error) {
	var ms sql.NullInt64
	err = s.db.QueryRowContext(ctx,
		`SELECT MAX(at) FROM audit_log WHERE actor_kind = ?`, string(ActorAgent)).Scan(&ms)
	if err != nil || !ms.Valid {
		return time.Time{}, false, err
	}
	return fromMillis(ms.Int64), true, nil
}
