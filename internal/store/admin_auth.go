package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Passkey is a registered WebAuthn credential for the web admin. Credential is
// the go-webauthn Credential record as JSON; this package doesn't interpret it.
type Passkey struct {
	ID           int64
	CredentialID []byte
	Name         string
	Credential   []byte
	CreatedAt    time.Time
	LastUsed     *time.Time
}

const passkeyCols = `id, credential_id, name, credential, created_at, last_used`

func scanPasskey(row interface{ Scan(...any) error }) (Passkey, error) {
	var p Passkey
	var cred string
	var created int64
	var used sql.NullInt64
	if err := row.Scan(&p.ID, &p.CredentialID, &p.Name, &cred, &created, &used); err != nil {
		return Passkey{}, notFound(err)
	}
	p.Credential = []byte(cred)
	p.CreatedAt = fromMillis(created)
	p.LastUsed = timePtr(used)
	return p, nil
}

// AddPasskey stores a new passkey and returns it.
func (s *Store) AddPasskey(ctx context.Context, credentialID []byte, name string, credential []byte) (Passkey, error) {
	if len(credentialID) == 0 || len(credential) == 0 {
		return Passkey{}, fmt.Errorf("store: passkey credential is required")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO passkeys(credential_id, name, credential, created_at) VALUES (?, ?, ?, ?)`,
		credentialID, strings.TrimSpace(name), string(credential), toMillis(s.now()))
	if err != nil {
		return Passkey{}, fmt.Errorf("store: add passkey: %w", err)
	}
	id, _ := res.LastInsertId()
	return scanPasskey(s.db.QueryRowContext(ctx, `SELECT `+passkeyCols+` FROM passkeys WHERE id = ?`, id))
}

// CountPasskeys returns how many passkeys are registered.
func (s *Store) CountPasskeys(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM passkeys`).Scan(&n)
	return n, err
}

// ListPasskeys returns all passkeys, oldest first.
func (s *Store) ListPasskeys(ctx context.Context) ([]Passkey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+passkeyCols+` FROM passkeys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passkey{}
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdatePasskeyCredential replaces a passkey's credential record (after a
// sign-in updates its sign count) and records when it was used.
func (s *Store) UpdatePasskeyCredential(ctx context.Context, credentialID, credential []byte, used time.Time) error {
	return execOne(ctx, s.db,
		`UPDATE passkeys SET credential = ?, last_used = ? WHERE credential_id = ?`,
		string(credential), toMillis(used), credentialID)
}

// AdminSession is a signed-in web admin session. Only the hash of the cookie
// token is stored.
type AdminSession struct {
	TokenHash []byte
	CSRFToken string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreateAdminSession stores a session.
func (s *Store) CreateAdminSession(ctx context.Context, sess AdminSession) error {
	if len(sess.TokenHash) == 0 || sess.CSRFToken == "" {
		return fmt.Errorf("store: session token and CSRF token are required")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_sessions(token_hash, csrf_token, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		sess.TokenHash, sess.CSRFToken, toMillis(sess.CreatedAt), toMillis(sess.ExpiresAt))
	if err != nil {
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// GetAdminSession returns the session with this token hash if it hasn't
// expired at now, or ErrNotFound.
func (s *Store) GetAdminSession(ctx context.Context, tokenHash []byte, now time.Time) (AdminSession, error) {
	var sess AdminSession
	var created, expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT token_hash, csrf_token, created_at, expires_at FROM admin_sessions
		 WHERE token_hash = ? AND expires_at > ?`, tokenHash, toMillis(now)).
		Scan(&sess.TokenHash, &sess.CSRFToken, &created, &expires)
	if err != nil {
		return AdminSession{}, notFound(err)
	}
	sess.CreatedAt = fromMillis(created)
	sess.ExpiresAt = fromMillis(expires)
	return sess, nil
}

// DeleteAdminSession removes a session (sign out). Missing sessions are not an error.
func (s *Store) DeleteAdminSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteExpiredAdminSessions removes sessions that expired at or before now.
func (s *Store) DeleteExpiredAdminSessions(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at <= ?`, toMillis(now))
	return err
}
