package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// AccountState is a connected account's health.
type AccountState string

const (
	AccountConnected      AccountState = "connected"
	AccountNeedsReconnect AccountState = "needs_reconnect"
	AccountError          AccountState = "error"
	AccountDisconnected   AccountState = "disconnected"
)

// Account is a connected mail account.
type Account struct {
	ID    int64
	Email string
	// Provider says how the account reads mail: mailsrc.ProviderIMAP. An
	// account an older version connected through the Gmail API is
	// mailsrc.ProviderGmailAPI; it no longer syncs until it is switched to
	// IMAP (SwitchToIMAP).
	Provider mailsrc.Provider
	// IMAP holds the connection settings of a mailsrc.ProviderIMAP account;
	// it is empty for other providers. The password is in the Keychain.
	IMAP      IMAPSettings
	State     AccountState
	LastError string
	CreatedAt time.Time
}

// IMAPTLS is how an IMAP connection is secured. Plaintext is not an option.
type IMAPTLS string

const (
	// IMAPTLSImplicit is TLS from the first byte, usually on port 993.
	IMAPTLSImplicit IMAPTLS = "tls"
	// IMAPTLSStartTLS upgrades a plain connection with STARTTLS, usually on
	// port 143.
	IMAPTLSStartTLS IMAPTLS = "starttls"
)

// IMAPSettings are what an IMAP account needs to connect, besides its
// password.
type IMAPSettings struct {
	Host     string
	Port     int
	Username string
	TLS      IMAPTLS
}

func (c IMAPSettings) validate() error {
	switch {
	case strings.TrimSpace(c.Host) == "":
		return fmt.Errorf("store: IMAP host is required")
	case c.Port <= 0 || c.Port > 65535:
		return fmt.Errorf("store: IMAP port %d is out of range", c.Port)
	case strings.TrimSpace(c.Username) == "":
		return fmt.Errorf("store: IMAP username is required")
	case c.TLS != IMAPTLSImplicit && c.TLS != IMAPTLSStartTLS:
		return fmt.Errorf("store: IMAP TLS mode %q must be %q or %q", c.TLS, IMAPTLSImplicit, IMAPTLSStartTLS)
	}
	return nil
}

const accountCols = `id, email, provider, imap_host, imap_port, imap_username, imap_tls,
	state, last_error, created_at`

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var created int64
	var state, provider, tls string
	if err := row.Scan(&a.ID, &a.Email, &provider, &a.IMAP.Host, &a.IMAP.Port, &a.IMAP.Username, &tls,
		&state, &a.LastError, &created); err != nil {
		return Account{}, notFound(err)
	}
	a.Provider = mailsrc.Provider(provider)
	a.IMAP.TLS = IMAPTLS(tls)
	a.State = AccountState(state)
	a.CreatedAt = fromMillis(created)
	return a, nil
}

// CreateAccount adds an account with the legacy Gmail API provider in the
// connected state. MailBroker no longer reads mail that way (issue 0038)
// and never creates one; tests use it for an account an older version
// connected, which SwitchToIMAP converts.
func (s *Store) CreateAccount(ctx context.Context, email string) (Account, error) {
	return s.createAccount(ctx, email, mailsrc.ProviderGmailAPI, IMAPSettings{})
}

// CreateIMAPAccount adds an IMAP account in the connected state. The caller
// stores its password in the Keychain.
func (s *Store) CreateIMAPAccount(ctx context.Context, email string, imap IMAPSettings) (Account, error) {
	if err := imap.validate(); err != nil {
		return Account{}, err
	}
	return s.createAccount(ctx, email, mailsrc.ProviderIMAP, imap)
}

func (s *Store) createAccount(ctx context.Context, email string, p mailsrc.Provider, imap IMAPSettings) (Account, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return Account{}, fmt.Errorf("store: account email is required")
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts(email, provider, imap_host, imap_port, imap_username, imap_tls, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		email, p, strings.TrimSpace(imap.Host), imap.Port, strings.TrimSpace(imap.Username), imap.TLS,
		AccountConnected, toMillis(s.now()))
	if err != nil {
		return Account{}, fmt.Errorf("store: create account: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetAccount(ctx, id)
}

// SetIMAPSettings replaces an IMAP account's connection settings. It fails
// for an account of another provider.
func (s *Store) SetIMAPSettings(ctx context.Context, id int64, imap IMAPSettings) error {
	if err := imap.validate(); err != nil {
		return err
	}
	return execOne(ctx, s.db, `
		UPDATE accounts SET imap_host = ?, imap_port = ?, imap_username = ?, imap_tls = ?
		WHERE id = ? AND provider = ?`,
		strings.TrimSpace(imap.Host), imap.Port, strings.TrimSpace(imap.Username), imap.TLS, id, mailsrc.ProviderIMAP)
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
