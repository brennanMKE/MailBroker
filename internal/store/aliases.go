package store

// Aliases: an account's other addresses, which count as "you" for thread
// status. Each has an origin: AliasProvider aliases come from the mail
// source (Gmail's send-as list) and are replaced on every refresh;
// AliasManual aliases are ones you added or confirmed in the admin and are
// never touched by a refresh.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"
)

// AliasOrigin says where an alias came from.
type AliasOrigin string

const (
	// AliasProvider: listed by the mail source; replaced on refresh.
	AliasProvider AliasOrigin = "provider"
	// AliasManual: added or confirmed by you; kept across refreshes.
	AliasManual AliasOrigin = "manual"
)

// Alias is one of an account's stored aliases.
type Alias struct {
	Address string
	Origin  AliasOrigin
}

// SetAccountAliases replaces an account's provider aliases (the ones its
// mail source lists) and records the refresh time. Manual aliases are kept;
// an address that is already a manual alias stays manual. Blank and
// duplicate (case-insensitive) addresses are dropped. An empty list clears
// the provider aliases but still records the refresh.
func (s *Store) SetAccountAliases(ctx context.Context, accountID int64, aliases []string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM account_aliases WHERE account_id = ? AND origin = ?`, accountID, AliasProvider); err != nil {
			return fmt.Errorf("store: clear aliases of account %d: %w", accountID, err)
		}
		for _, a := range aliases {
			a = strings.TrimSpace(a)
			if a == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO account_aliases(account_id, address, origin) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
				accountID, a, AliasProvider); err != nil {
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

// AccountAliases returns every stored alias of an account (provider and
// manual), sorted. Together with the account's email they are its status
// identity.
func (s *Store) AccountAliases(ctx context.Context, accountID int64) ([]string, error) {
	list, err := s.ListAccountAliases(ctx, accountID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range list {
		out = append(out, a.Address)
	}
	return out, nil
}

// ListAccountAliases returns an account's stored aliases with their
// origin, sorted by address.
func (s *Store) ListAccountAliases(ctx context.Context, accountID int64) ([]Alias, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT address, origin FROM account_aliases WHERE account_id = ? ORDER BY address`, accountID)
	if err != nil {
		return nil, fmt.Errorf("store: aliases of account %d: %w", accountID, err)
	}
	defer rows.Close()
	var out []Alias
	for rows.Next() {
		var a Alias
		if err := rows.Scan(&a.Address, &a.Origin); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AddManualAlias adds address as a manual alias of the account. If the
// address is already a provider alias it becomes manual, so a later refresh
// keeps it. added is false when it already was a manual alias.
func (s *Store) AddManualAlias(ctx context.Context, accountID int64, address string) (added bool, err error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return false, errors.New("store: empty alias")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO account_aliases(account_id, address, origin) VALUES (?, ?, ?)
		 ON CONFLICT(account_id, address) DO UPDATE SET origin = excluded.origin
		 WHERE account_aliases.origin <> excluded.origin`,
		accountID, address, AliasManual)
	if err != nil {
		return false, fmt.Errorf("store: add alias of account %d: %w", accountID, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemoveManualAlias removes a manual alias. Provider aliases can't be
// removed here (the next refresh would bring them back); it returns
// ErrNotFound for them and for unknown addresses.
func (s *Store) RemoveManualAlias(ctx context.Context, accountID int64, address string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM account_aliases WHERE account_id = ? AND address = ? AND origin = ?`,
		accountID, strings.TrimSpace(address), AliasManual)
	if err != nil {
		return fmt.Errorf("store: remove alias of account %d: %w", accountID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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

// AliasSuggestion is an address you have sent mail from that isn't yet one
// of the account's addresses.
type AliasSuggestion struct {
	Address  string // lowercased
	Messages int    // stored messages you sent from it
	LastSent time.Time
}

// AliasSuggestions lists the addresses in the From header of the account's
// stored messages that you sent (from_me, not drafts) that are neither the
// account's email nor a stored alias, most-used first. Nothing is added:
// you confirm a suggestion with AddManualAlias.
func (s *Store) AliasSuggestions(ctx context.Context, accountID int64) ([]AliasSuggestion, error) {
	acct, err := s.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{normalizeAddr(acct.Email): true}
	aliases, err := s.AccountAliases(ctx, accountID)
	if err != nil {
		return nil, err
	}
	for _, a := range aliases {
		known[normalizeAddr(a)] = true
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_header, COUNT(*), MAX(internal_date) FROM messages
		 WHERE account_id = ? AND from_me = 1 AND draft = 0 AND from_header <> ''
		 GROUP BY from_header`, accountID)
	if err != nil {
		return nil, fmt.Errorf("store: sent addresses of account %d: %w", accountID, err)
	}
	defer rows.Close()
	byAddr := map[string]*AliasSuggestion{}
	for rows.Next() {
		var from string
		var n int
		var last int64
		if err := rows.Scan(&from, &n, &last); err != nil {
			return nil, err
		}
		addr := normalizeAddr(from)
		if addr == "" || known[addr] || !strings.Contains(addr, "@") {
			continue
		}
		sg := byAddr[addr]
		if sg == nil {
			sg = &AliasSuggestion{Address: addr}
			byAddr[addr] = sg
		}
		sg.Messages += n
		if t := fromMillis(last); t.After(sg.LastSent) {
			sg.LastSent = t
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]AliasSuggestion, 0, len(byAddr))
	for _, sg := range byAddr {
		out = append(out, *sg)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Messages != out[j].Messages {
			return out[i].Messages > out[j].Messages
		}
		return out[i].Address < out[j].Address
	})
	return out, nil
}

// normalizeAddr returns the bare, lowercased address of a header value
// (like model.NormalizeAddress, which store doesn't import).
func normalizeAddr(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if a, err := mail.ParseAddress(s); err == nil {
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(s)
}
