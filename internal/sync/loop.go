package sync

import (
	"context"
	"errors"
	gosync "sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// DefaultInterval is how often the background loop polls Gmail history.
const DefaultInterval = 5 * time.Minute

// Runner runs the background incremental sync: one loop per connected
// account, each running a pass immediately and then every Interval.
//
// A pass that fails with gmailsrc.ErrReauth marks the account as needing
// reconnect (see Syncer.Incremental) and stops that account's loop; call
// StartAccount again after it is reconnected. Other errors record the
// account state store.AccountError and the loop keeps going; the next
// successful pass sets it back to connected.
type Runner struct {
	Syncer *Syncer
	// Interval between passes; zero means DefaultInterval.
	Interval time.Duration
	// NewTicker, when set, replaces time.NewTicker. It returns the tick
	// channel and a stop function. Tests inject a manual ticker here.
	NewTicker func(d time.Duration) (<-chan time.Time, func())
	// OnPass, when set, is called after every pass with its result.
	OnPass func(acct store.Account, res IncrementalResult, err error)

	mu    gosync.Mutex
	loops map[int64]*accountLoop
	wg    gosync.WaitGroup
}

type accountLoop struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewRunner returns a Runner for s. Unless s already has an
// OnThreadsChanged hook, it sets one that recomputes thread status
// (RecomputeStatus) after every backfill and history pass.
func NewRunner(s *Syncer, interval time.Duration) *Runner {
	if s.OnThreadsChanged == nil {
		st := s.Store
		s.OnThreadsChanged = func(ctx context.Context, threadIDs []int64) error {
			return RecomputeStatus(ctx, st, threadIDs)
		}
	}
	return &Runner{Syncer: s, Interval: interval}
}

// Start starts a loop for every account in the connected or error state.
// Accounts that need reconnecting or are disconnected are skipped.
func (r *Runner) Start(ctx context.Context) error {
	accts, err := r.Syncer.Store.ListAccounts(ctx)
	if err != nil {
		return err
	}
	for _, a := range accts {
		if a.State == store.AccountConnected || a.State == store.AccountError {
			r.StartAccount(ctx, a.ID)
		}
	}
	return nil
}

// StartAccount starts the loop for one account, e.g. after it was connected
// or reconnected. It does nothing if the account's loop is already running.
// The loop stops when ctx is done, on StopAccount or Stop, or on ErrReauth.
func (r *Runner) StartAccount(ctx context.Context, accountID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loops == nil {
		r.loops = map[int64]*accountLoop{}
	}
	if _, ok := r.loops[accountID]; ok {
		return
	}
	lctx, cancel := context.WithCancel(ctx)
	l := &accountLoop{cancel: cancel, done: make(chan struct{})}
	r.loops[accountID] = l
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(l.done)
		defer cancel()
		r.run(lctx, accountID)
		r.mu.Lock()
		if r.loops[accountID] == l {
			delete(r.loops, accountID)
		}
		r.mu.Unlock()
	}()
}

// Running reports whether the account's loop is running.
func (r *Runner) Running(accountID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.loops[accountID]
	return ok
}

// StopAccount stops one account's loop and waits for it to exit.
func (r *Runner) StopAccount(accountID int64) {
	r.mu.Lock()
	l := r.loops[accountID]
	r.mu.Unlock()
	if l != nil {
		l.cancel()
		<-l.done
	}
}

// Stop stops every loop and waits for them to exit.
func (r *Runner) Stop() {
	r.mu.Lock()
	for _, l := range r.loops {
		l.cancel()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Runner) ticker() (<-chan time.Time, func()) {
	d := r.Interval
	if d <= 0 {
		d = DefaultInterval
	}
	if r.NewTicker != nil {
		return r.NewTicker(d)
	}
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// run is one account's loop.
func (r *Runner) run(ctx context.Context, accountID int64) {
	tick, stop := r.ticker()
	defer stop()
	for {
		if !r.pass(ctx, accountID) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

// pass runs one incremental pass and reports whether the loop should go on.
func (r *Runner) pass(ctx context.Context, accountID int64) bool {
	st := r.Syncer.Store
	acct, err := st.GetAccount(ctx, accountID)
	if err != nil {
		if ctx.Err() == nil {
			r.Syncer.logf("sync: account %d: %v", accountID, err)
		}
		return !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil
	}
	if acct.State == store.AccountNeedsReconnect || acct.State == store.AccountDisconnected {
		return false
	}
	res, err := r.Syncer.Incremental(ctx, acct)
	if ctx.Err() != nil {
		return false
	}
	switch {
	case errors.Is(err, gmailsrc.ErrReauth):
		// Incremental marked the account; pause until reconnected.
	case err != nil:
		r.Syncer.logf("sync: pass for %s failed: %v", acct.Email, err)
		if serr := st.SetAccountState(ctx, acct.ID, store.AccountError, err.Error()); serr != nil {
			r.Syncer.logf("sync: record error for %s: %v", acct.Email, serr)
		}
	case acct.State == store.AccountError:
		if serr := st.SetAccountState(ctx, acct.ID, store.AccountConnected, ""); serr != nil {
			r.Syncer.logf("sync: record recovery for %s: %v", acct.Email, serr)
		}
	}
	if r.OnPass != nil {
		r.OnPass(acct, res, err)
	}
	return !errors.Is(err, gmailsrc.ErrReauth)
}
