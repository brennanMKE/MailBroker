package sync

import (
	"context"
	"fmt"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// overlapClient wraps a Source and records whether two source calls were
// ever in flight at once. Each call sleeps briefly so overlapping sync work
// would be caught.
type overlapClient struct {
	mailsrc.Source
	inflight atomic.Int32
	overlap  atomic.Bool
	calls    atomic.Int32
}

func (c *overlapClient) enter() func() {
	if c.inflight.Add(1) > 1 {
		c.overlap.Store(true)
	}
	c.calls.Add(1)
	time.Sleep(200 * time.Microsecond)
	return func() { c.inflight.Add(-1) }
}

func (c *overlapClient) Search(ctx context.Context, q mailsrc.Query) ([]mailsrc.Ref, error) {
	defer c.enter()()
	return c.Source.Search(ctx, q)
}

func (c *overlapClient) Thread(ctx context.Context, id string) ([]mailsrc.Message, error) {
	defer c.enter()()
	return c.Source.Thread(ctx, id)
}

func (c *overlapClient) Message(ctx context.Context, id string) (mailsrc.Message, error) {
	defer c.enter()()
	return c.Source.Message(ctx, id)
}

func (c *overlapClient) Changes(ctx context.Context, cursor string) (mailsrc.Changes, error) {
	defer c.enter()()
	return c.Source.Changes(ctx, cursor)
}

func (c *overlapClient) Profile(ctx context.Context) (mailsrc.Profile, error) {
	defer c.enter()()
	return c.Source.Profile(ctx)
}

func (c *overlapClient) Aliases(ctx context.Context) ([]string, error) {
	defer c.enter()()
	return c.Source.Aliases(ctx)
}

// TestSyncWorkIsSerialized runs the background pass (Incremental), group
// saves (EditGroup + ProcessGroupChanges, which backfill added members) and
// explicit backfills at the same time against one account. The Syncer's
// lock must keep their source work from overlapping. The fake mailbox is not
// safe for concurrent use, so under -race any overlap is also a data race.
func TestSyncWorkIsSerialized(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	oc := &overlapClient{Source: hf}
	e.sy.Source = func(context.Context, store.Account) (mailsrc.Source, error) { return oc, nil }

	const rounds = 8
	errs := make(chan error, 3*rounds)
	var wg gosync.WaitGroup
	wg.Add(3)
	go func() { // the Runner's passes
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if _, err := e.sy.Incremental(ctx, e.acct); err != nil {
				errs <- fmt.Errorf("incremental: %w", err)
			}
		}
	}()
	go func() { // admin group saves that add, then remove, a member
		defer wg.Done()
		dan := []store.Member{{Kind: store.MemberAddress, Value: "dan@other.com"}}
		for i := 0; i < rounds; i++ {
			ed := store.GroupEdit{GroupID: e.group.ID, Add: dan}
			if i%2 == 1 {
				ed = store.GroupEdit{GroupID: e.group.ID, Remove: dan}
			}
			if _, err := e.st.EditGroup(ctx, ed); err != nil {
				errs <- fmt.Errorf("edit: %w", err)
				continue
			}
			if _, err := e.sy.ProcessGroupChanges(ctx); err != nil {
				errs <- fmt.Errorf("process: %w", err)
			}
		}
	}()
	go func() { // forced full backfills (the expired-history path)
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := e.st.ResetBackfill(ctx, e.group.ID); err != nil {
				errs <- fmt.Errorf("reset: %w", err)
				continue
			}
			if _, err := e.sy.BackfillAccount(ctx, e.acct); err != nil {
				errs <- fmt.Errorf("backfill: %w", err)
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if oc.calls.Load() == 0 {
		t.Fatal("no source calls were made")
	}
	if oc.overlap.Load() {
		t.Fatal("sync work overlapped: two source calls were in flight at once")
	}
	if left, err := e.st.PendingGroupChanges(ctx); err != nil || len(left) != 0 {
		t.Fatalf("queue after processing = %+v, %v", left, err)
	}
}
