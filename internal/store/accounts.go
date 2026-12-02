package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// AccountState is a connected Gmail account's health.
type AccountState string

const (
	AccountConnected      AccountState = "connected"
	AccountNeedsReconnect AccountState = "needs_reconnect"
	AccountError          AccountState = "error"
	AccountDisconnected   AccountState = "disconnected"
)

// Account is a connected Gmail account.
type Account struct {
	ID        int64
	Email     string
	State     AccountState
	LastError string
	CreatedAt time.Time
}

const accountCols = `id, email, state, last_error, created_at`

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var created int64
	var state string
	if err := row.Scan(&a.ID, &a.Email, &state, &a.LastError, &created); err != nil {
		return Account{}, notFound(err)
	}
	a.State = AccountState(state)
	a.CreatedAt = fromMillis(created)
	return a, nil
}

// CreateAccount adds an account in the connected state.
func (s *Store) CreateAccount(ctx context.Context, email string) (Account, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return Account{}, fmt.Errorf("store: account email is required")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO accounts(email, state, created_at) VALUES (?, ?, ?)`,
		email, AccountConnected, toMillis(s.now()))
	if err != nil {
		return Account{}, fmt.Errorf("store: create account: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetAccount(ctx, id)
}

// GetAccount returns an account by ID.
func (s *Store) GetAccount(ctx context.Context, id int64) (Account, error) {
	return scanAccount(s.db.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE id = ?`, id))
}

// GetAccountByEmail returns an account by email (case-insensitive).
func (s *Store) GetAccountByEmail(ctx context.Context, email string) (Account, error) {
	return scanAccount(s.db.QueryRowContext(ctx,
		`SELECT `+accountCols+` FROM accounts WHERE email = ?`, strings.TrimSpace(email)))
}

// ListAccounts returns all accounts ordered by ID.
func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+accountCols+` FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetAccountState records an account's state and last error message.
func (s *Store) SetAccountState(ctx context.Context, id int64, state AccountState, lastError string) error {
	return execOne(ctx, s.db, `UPDATE accounts SET state = ?, last_error = ? WHERE id = ?`, state, lastError, id)
}

// DeleteAccount removes an account and all of its threads, messages and sync state.
func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	return execOne(ctx, s.db, `DELETE FROM accounts WHERE id = ?`, id)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// execOne runs a statement that must affect exactly one row.
func execOne(ctx context.Context, db execer, query string, args ...any) error {
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
