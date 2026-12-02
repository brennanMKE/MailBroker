package sync

// Aliases: the account's other addresses (Gmail's send-as addresses) count
// as "you" when classifying thread status, so mail a member sends only to an
// alias still needs a reply. Sync fetches them from the mail source
// (mailsrc.Source.Aliases), stores them per account and refreshes them every
// AliasRefreshInterval.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// AliasRefreshInterval is how old an account's stored aliases may get
// before a sync pass fetches them again.
const AliasRefreshInterval = 24 * time.Hour

// RefreshAliases fetches the account's aliases from its mail source and
// stores them. If the source refuses the call for lack of permission
// (mailsrc.ErrPermissionDenied), the stored aliases are cleared (the
// identity falls back to the primary address only); if the source can't
// list aliases at all (mailsrc.ErrUnsupported), the stored ones are kept.
// Either way the refresh is recorded, so it is retried only after
// AliasRefreshInterval, and no error is returned.
func (s *Syncer) RefreshAliases(ctx context.Context, acct store.Account) error {
	c, err := s.source(ctx, acct)
	if err != nil {
		return err
	}
	return s.refreshAliases(ctx, c, acct)
}

// RefreshAliasesIfStale refreshes the account's aliases when they were
// never fetched or were last fetched at least maxAge ago.
func (s *Syncer) RefreshAliasesIfStale(ctx context.Context, acct store.Account, maxAge time.Duration) error {
	stale, err := s.aliasesStale(ctx, acct, maxAge)
	if err != nil || !stale {
		return err
	}
	return s.RefreshAliases(ctx, acct)
}

func (s *Syncer) aliasesStale(ctx context.Context, acct store.Account, maxAge time.Duration) (bool, error) {
	at, ok, err := s.Store.AccountAliasesRefreshedAt(ctx, acct.ID)
	if err != nil {
		return false, err
	}
	return !ok || time.Since(at) >= maxAge, nil
}

// refreshAliasesIfStale is the sync-pass hook: it refreshes stale aliases
// with an existing client and only logs failures, so an alias problem never
// stops mail from syncing.
func (s *Syncer) refreshAliasesIfStale(ctx context.Context, c mailsrc.Source, acct store.Account) {
	stale, err := s.aliasesStale(ctx, acct, AliasRefreshInterval)
	if err == nil && stale {
		err = s.refreshAliases(ctx, c, acct)
	}
	if err != nil {
		s.logf("sync: aliases of %s: %v", acct.Email, err)
	}
}

func (s *Syncer) refreshAliases(ctx context.Context, c mailsrc.Source, acct store.Account) error {
	list, err := c.Aliases(ctx)
	switch {
	case errors.Is(err, mailsrc.ErrPermissionDenied):
		s.logf("sync: listing aliases of %s was refused, using the primary address only: %v", acct.Email, err)
		list, err = nil, nil
	case errors.Is(err, mailsrc.ErrUnsupported):
		// Nothing to fetch; keep what is stored, but record the refresh
		// so it isn't attempted on every pass.
		current, err := s.Store.AccountAliases(ctx, acct.ID)
		if err != nil {
			return err
		}
		return s.Store.SetAccountAliases(ctx, acct.ID, current)
	}
	if err != nil {
		return fmt.Errorf("sync: aliases of %s: %w", acct.Email, err)
	}
	return s.Store.SetAccountAliases(ctx, acct.ID, otherAddresses(acct.Email, list))
}

// otherAddresses drops the primary address and duplicates from list.
func otherAddresses(primary string, list []string) []string {
	var out []string
	seen := map[string]bool{model.NormalizeAddress(primary): true}
	for _, a := range list {
		n := model.NormalizeAddress(a)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, a)
	}
	return out
}

// AccountIdentity is "you" for an account: its primary email plus its
// stored aliases.
func AccountIdentity(ctx context.Context, st *store.Store, acct store.Account) (model.Identity, error) {
	aliases, err := st.AccountAliases(ctx, acct.ID)
	if err != nil {
		return model.Identity{}, fmt.Errorf("sync: aliases of account %d: %w", acct.ID, err)
	}
	return model.Identity{Addresses: append([]string{acct.Email}, aliases...)}, nil
}
