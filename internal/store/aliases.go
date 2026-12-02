package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SetAccountAliases replaces an account's send-as aliases and records the
// refresh time. Blank and duplicate (case-insensitive) addresses are dropped.
// An empty list clears the aliases but still records the refresh.
func (s *Store) SetAccountAliases(ctx context.Context, accountID int64, aliases []string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_aliases WHERE account_id = ?`, accountID); err != nil {
			return fmt.Errorf("store: clear aliases of account %d: %w", accountID, err)
		}
		for _, a := range aliases {
			a = strings.TrimSpace(a)
			if a == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO account_aliases(account_id, address) VALUES (?, ?) ON CONFLICT DO NOTHING`,
				accountID, a); err != nil {
				return fmt.Errorf("store: add alias of account %d: %w", accountID, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO account_alias_refresh(account_id, refreshed_at) VALUES (?, ?)
			 ON CONFLICT(account_id) DO UPDATE SET refreshed_at = excluded.refreshed_at`,
			accountID, toMillis(s.now())); err != nil {
			return fmt.Errorf("store: record alias refresh of account %d: %w", accountID, err)
		}
		return nil
	})
}

// AccountAliases returns an account's stored send-as aliases, sorted.
func (s *Store) AccountAliases(ctx context.Context, accountID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT address FROM account_aliases WHERE account_id = ? ORDER BY address`, accountID)
	if err != nil {
		return nil, fmt.Errorf("store: aliases of account %d: %w", accountID, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AccountAliasesRefreshedAt returns when an account's aliases were last
// stored with SetAccountAliases. ok is false if they never were.
func (s *Store) AccountAliasesRefreshedAt(ctx context.Context, accountID int64) (at time.Time, ok bool, err error) {
	var ms int64
	err = s.db.QueryRowContext(ctx,
		`SELECT refreshed_at FROM account_alias_refresh WHERE account_id = ?`, accountID).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: alias refresh of account %d: %w", accountID, err)
	}
	return fromMillis(ms), true, nil
}
