// Package sync keeps the encrypted store current with group mail: the
// initial per-group backfill (backfill.go), the incremental sync from a
// stored change cursor (incremental.go), re-matching after group edits
// (rematch.go) and status recompute (status.go).
//
// Every account is read through a provider-neutral mailsrc.Source (the Gmail
// API today, IMAP next), so nothing here depends on a provider's IDs, labels
// or query syntax. Source search is only a coarse prefilter: whether a thread
// belongs to a group is always decided locally with model.Group.Match on
// From, To and Cc.
package sync

import (
	"context"
	"fmt"
	"log"
	gosync "sync"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// SourceFunc returns the mail source for an account, according to its
// provider.
type SourceFunc func(ctx context.Context, acct store.Account) (mailsrc.Source, error)

// Syncer moves mail from each account's mail source into the store.
//
// Its source work is serialized: Incremental, Backfill, BackfillAccount,
// ProcessGroupChanges and RematchGroup hold one lock for their whole run, so
// a group save that backfills inside an admin request never overlaps the
// background Runner's pass over the same account. RefreshAliases is not
// covered: it only replaces the alias list.
type Syncer struct {
	Store  *store.Store
	Source SourceFunc
	// OnThreadsChanged, when set, is called after each backfill with the
	// internal IDs of the threads it associated with the group (new or
	// already stored). Status recompute (0016) hooks in here. Its error is
	// returned from Backfill, after the backfill itself has been saved.
	OnThreadsChanged func(ctx context.Context, threadIDs []int64) error
	// Logf logs progress; nil uses log.Printf.
	Logf func(format string, args ...any)

	mu gosync.Mutex // serializes the sync entry points listed above
}

// New returns a Syncer for st that gets each account's mail source from
// source.
func New(st *store.Store, source SourceFunc) *Syncer {
	return &Syncer{Store: st, Source: source}
}

func (s *Syncer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *Syncer) source(ctx context.Context, acct store.Account) (mailsrc.Source, error) {
	if s.Source == nil {
		return nil, fmt.Errorf("sync: no mail source configured")
	}
	c, err := s.Source(ctx, acct)
	if err != nil {
		return nil, fmt.Errorf("sync: mail source for %s: %w", acct.Email, err)
	}
	return c, nil
}
