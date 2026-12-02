package sync

import (
	"context"
	"fmt"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	gmail "google.golang.org/api/gmail/v1"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// overlapClient wraps a Client and records whether two Gmail calls were
// ever in flight at once. Each call sleeps briefly so overlapping sync work
// would be caught.
type overlapClient struct {
	gmailsrc.Client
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

func (c *overlapClient) Search(ctx context.Context, q string) ([]string, error) {
	defer c.enter()()
	return c.Client.Search(ctx, q)
}

func (c *overlapClient) SearchThreads(ctx context.Context, q string) ([]string, error) {
	defer c.enter()()
	return c.Client.SearchThreads(ctx, q)
}

func (c *overlapClient) GetThreadMetadata(ctx context.Context, id string) (*gmail.Thread, error) {
	defer c.enter()()
	return c.Client.GetThreadMetadata(ctx, id)
}

func (c *overlapClient) GetFull(ctx context.Context, id string) (*gmail.Message, error) {
	defer c.enter()()
	return c.Client.GetFull(ctx, id)
}

func (c *overlapClient) History(ctx context.Context, start uint64) (*gmailsrc.HistoryChanges, uint64, error) {
	defer c.enter()()
	return c.Client.History(ctx, start)
}

func (c *overlapClient) Profile(ctx context.Context) (*gmail.Profile, error) {
	defer c.enter()()
	return c.Client.Profile(ctx)
}

func (c *overlapClient) ListSendAs(ctx context.Context) ([]*gmail.SendAs, error) {
	defer c.enter()()
	return c.Client.ListSendAs(ctx)
}

// TestSyncWorkIsSerialized runs the background pass (Incremental), group
// saves (EditGroup + ProcessGroupChanges, which backfill added members) and
// explicit backfills at the same time against one account. The Syncer's
// lock must keep their Gmail work from overlapping. The fake mailbox is not
// safe for concurrent use, so under -race any overlap is also a data race.
func TestSyncWorkIsSerialized(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	oc := &overlapClient{Client: hf}
	e.sy.Client = func(context.Context, store.Account) (gmailsrc.Client, error) { return oc, nil }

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
		t.Fatal("no Gmail calls were made")
	}
	if oc.overlap.Load() {
		t.Fatal("sync work overlapped: two Gmail calls were in flight at once")
	}
	if left, err := e.st.PendingGroupChanges(ctx); err != nil || len(left) != 0 {
		t.Fatalf("queue after processing = %+v, %v", left, err)
	}
}
