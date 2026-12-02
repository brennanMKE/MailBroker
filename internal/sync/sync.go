// Package sync keeps the encrypted store current with group mail from Gmail:
// the initial per-group backfill (this file and backfill.go), and later the
// incremental history sync, re-matching and status recompute.
//
// Gmail search is only a coarse prefilter. Whether a thread belongs to a
// group is always decided locally with model.Group.Match on From, To and Cc.
package sync

import (
	"context"
	"fmt"
	"log"
	gosync "sync"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// ClientFunc returns the Gmail client for an account.
type ClientFunc func(ctx context.Context, acct store.Account) (gmailsrc.Client, error)

// Syncer moves mail from Gmail into the store.
//
// Its Gmail work is serialized: Incremental, Backfill, BackfillAccount,
// ProcessGroupChanges and RematchGroup hold one lock for their whole run, so
// a group save that backfills inside an admin request never overlaps the
// background Runner's pass over the same account. RefreshAliases is not
// covered: it only replaces the alias list.
type Syncer struct {
	Store  *store.Store
	Client ClientFunc
	// OnThreadsChanged, when set, is called after each backfill with the
	// internal IDs of the threads it associated with the group (new or
	// already stored). Status recompute (0016) hooks in here. Its error is
	// returned from Backfill, after the backfill itself has been saved.
	OnThreadsChanged func(ctx context.Context, threadIDs []int64) error
	// Logf logs progress; nil uses log.Printf.
	Logf func(format string, args ...any)

	mu gosync.Mutex // serializes the sync entry points listed above
}

// New returns a Syncer for st that gets account clients from client.
func New(st *store.Store, client ClientFunc) *Syncer {
	return &Syncer{Store: st, Client: client}
}

func (s *Syncer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *Syncer) client(ctx context.Context, acct store.Account) (gmailsrc.Client, error) {
	if s.Client == nil {
		return nil, fmt.Errorf("sync: no Gmail client configured")
	}
	c, err := s.Client(ctx, acct)
	if err != nil {
		return nil, fmt.Errorf("sync: Gmail client for %s: %w", acct.Email, err)
	}
	return c, nil
}
