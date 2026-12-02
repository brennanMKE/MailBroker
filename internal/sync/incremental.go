package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	gmail "google.golang.org/api/gmail/v1"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// IncrementalResult reports what one incremental pass did.
type IncrementalResult struct {
	// FullResync is true when the pass ran a backfill of every group
	// instead of reading history: the stored history ID had expired, or
	// the account had none yet.
	FullResync bool
	// ThreadIDs are the internal IDs of the threads the pass touched, each
	// once. Status is recomputed for these through OnThreadsChanged.
	ThreadIDs []int64
	// Added counts new messages stored, Deleted the messages removed and
	// LabelsUpdated the stored messages whose labels were refreshed.
	Added, Deleted, LabelsUpdated int
	// HistoryID is the history ID stored for the next pass.
	HistoryID uint64
	// AliasesChanged is true when the pass refreshed the account's send-as
	// aliases and the list changed. Every stored thread of the account is
	// then included in ThreadIDs, since "you" changed for all of them.
	AliasesChanged bool
}

// Incremental runs one incremental sync pass for an account. It reads the
// changes since the stored history ID (users.history.list) and applies them:
//
//   - messagesAdded: the message is fetched and stored when it matches a
//     group locally (the whole thread is then stored, as in Backfill), or
//     when its thread is already stored.
//   - labelsAdded/labelsRemoved: a stored message's labels are refreshed.
//   - messagesDeleted: a stored message is removed.
//
// The new history ID is stored only after every change was applied, so a
// failed pass is retried from the same point. Then OnThreadsChanged is
// called with the touched threads.
//
// When the history ID has expired (gmailsrc.ErrHistoryExpired), or the
// account has none yet, every group's backfill progress is reset and the
// account is backfilled from the group start dates instead.
//
// When Gmail authorization fails (gmailsrc.ErrReauth), the account is marked
// store.AccountNeedsReconnect and the error is returned; callers should stop
// syncing the account until it is reconnected.
func (s *Syncer) Incremental(ctx context.Context, acct store.Account) (IncrementalResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.incremental(ctx, acct)
	if err != nil && errors.Is(err, gmailsrc.ErrReauth) {
		if serr := s.Store.SetAccountState(ctx, acct.ID, store.AccountNeedsReconnect, err.Error()); serr != nil {
			return res, errors.Join(err, serr)
		}
		s.logf("sync: %s needs to be reconnected: %v", acct.Email, err)
	}
	return res, err
}

func (s *Syncer) incremental(ctx context.Context, acct store.Account) (IncrementalResult, error) {
	var res IncrementalResult
	c, err := s.client(ctx, acct)
	if err != nil {
		return res, err
	}

	aliasesChanged := s.refreshAliasesForPass(ctx, c, acct)
	resync := func() (IncrementalResult, error) {
		res, err := s.fullResync(ctx, c, acct)
		res.AliasesChanged = aliasesChanged
		if err != nil || !aliasesChanged {
			return res, err
		}
		// Backfill recomputed the matched threads; the rest of the
		// account's threads need it too, because "you" changed.
		ids, err := s.accountThreadIDs(ctx, acct.ID)
		if err != nil {
			return res, err
		}
		res.ThreadIDs = mergeIDs(res.ThreadIDs, ids)
		if s.OnThreadsChanged != nil && len(ids) > 0 {
			if err := s.OnThreadsChanged(ctx, ids); err != nil {
				return res, fmt.Errorf("sync: after alias change for %s: %w", acct.Email, err)
			}
		}
		return res, nil
	}

	state, err := s.Store.GetSyncState(ctx, acct.ID)
	if errors.Is(err, store.ErrNotFound) {
		return resync()
	}
	if err != nil {
		return res, err
	}
	start, err := strconv.ParseUint(state.HistoryID, 10, 64)
	if err != nil {
		return res, fmt.Errorf("sync: stored history ID %q for %s: %w", state.HistoryID, acct.Email, err)
	}

	changes, newID, err := c.History(ctx, start)
	if errors.Is(err, gmailsrc.ErrHistoryExpired) {
		s.logf("sync: history for %s expired; running a full resync", acct.Email)
		return resync()
	}
	if err != nil {
		return res, fmt.Errorf("sync: history of %s: %w", acct.Email, err)
	}

	p := &historyPass{s: s, c: c, acct: acct, seen: map[int64]bool{}}
	if err := p.apply(ctx, changes); err != nil {
		return res, err
	}
	if aliasesChanged {
		ids, err := s.accountThreadIDs(ctx, acct.ID)
		if err != nil {
			return res, err
		}
		for _, id := range ids {
			p.touch(id)
		}
		res.AliasesChanged = true
	}
	res.ThreadIDs, res.Added, res.Deleted, res.LabelsUpdated = p.threads, p.added, p.deleted, p.labels

	if newID != start {
		if err := s.Store.SetHistoryID(ctx, acct.ID, strconv.FormatUint(newID, 10)); err != nil {
			return res, err
		}
	}
	res.HistoryID = newID
	if p.added+p.deleted+p.labels > 0 {
		s.logf("sync: %s: %d added, %d deleted, %d label changes in %d threads",
			acct.Email, p.added, p.deleted, p.labels, len(p.threads))
	}
	if s.OnThreadsChanged != nil && len(res.ThreadIDs) > 0 {
		if err := s.OnThreadsChanged(ctx, res.ThreadIDs); err != nil {
			return res, fmt.Errorf("sync: after history pass for %s: %w", acct.Email, err)
		}
	}
	return res, nil
}

// fullResync backfills every group from its start date, ignoring earlier
// progress, and stores the history ID read before the backfill started.
// Backfill calls OnThreadsChanged per group.
func (s *Syncer) fullResync(ctx context.Context, c gmailsrc.Client, acct store.Account) (IncrementalResult, error) {
	res := IncrementalResult{FullResync: true}
	// Read the history ID first so changes made during the backfill are
	// replayed by the next pass.
	prof, err := c.Profile(ctx)
	if err != nil {
		return res, fmt.Errorf("sync: profile of %s: %w", acct.Email, err)
	}
	groups, err := s.Store.ListGroups(ctx, nil)
	if err != nil {
		return res, err
	}
	for _, g := range groups {
		if err := s.Store.ResetBackfill(ctx, g.ID); err != nil {
			return res, fmt.Errorf("sync: reset backfill of group %q: %w", g.Name, err)
		}
	}
	ids, err := s.backfillAccount(ctx, acct)
	res.ThreadIDs = ids
	if err != nil {
		return res, err
	}
	// Backfill never overwrites an existing history ID, so store it here.
	if err := s.Store.SetHistoryID(ctx, acct.ID, strconv.FormatUint(prof.HistoryId, 10)); err != nil {
		return res, err
	}
	res.HistoryID = prof.HistoryId
	return res, nil
}

// refreshAliasesForPass refreshes the account's send-as aliases when they
// are stale (0025) and reports whether the stored list changed. Failures are
// only logged, so an alias problem never stops mail from syncing.
func (s *Syncer) refreshAliasesForPass(ctx context.Context, c gmailsrc.Client, acct store.Account) bool {
	before, err := s.Store.AccountAliases(ctx, acct.ID)
	if err != nil {
		s.logf("sync: send-as aliases of %s: %v", acct.Email, err)
		return false
	}
	s.refreshAliasesIfStale(ctx, c, acct)
	after, err := s.Store.AccountAliases(ctx, acct.ID)
	if err != nil {
		s.logf("sync: send-as aliases of %s: %v", acct.Email, err)
		return false
	}
	before, after = slices.Clone(before), slices.Clone(after)
	slices.Sort(before)
	slices.Sort(after)
	return !slices.Equal(before, after)
}

// accountThreadIDs returns the internal IDs of the account's threads that
// belong to any group.
func (s *Syncer) accountThreadIDs(ctx context.Context, accountID int64) ([]int64, error) {
	groups, err := s.Store.ListGroups(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []int64
	seen := map[int64]bool{}
	for _, g := range groups {
		ids, err := s.Store.GroupThreadIDs(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			t, err := s.Store.GetThread(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if t.AccountID == accountID {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// mergeIDs appends the IDs of b not already in a.
func mergeIDs(a, b []int64) []int64 {
	for _, id := range b {
		if !containsID(a, id) {
			a = append(a, id)
		}
	}
	return a
}

// historyPass applies one batch of history changes to the store.
type historyPass struct {
	s    *Syncer
	c    gmailsrc.Client
	acct store.Account

	groups []matchGroup // loaded on first use

	threads []int64
	seen    map[int64]bool

	added, deleted, labels int
}

// matchGroup is a group ready for local matching.
type matchGroup struct {
	id    int64
	name  string
	g     model.Group
	start time.Time
}

func (p *historyPass) touch(threadID int64) {
	if threadID != 0 && !p.seen[threadID] {
		p.seen[threadID] = true
		p.threads = append(p.threads, threadID)
	}
}

func (p *historyPass) apply(ctx context.Context, ch *gmailsrc.HistoryChanges) error {
	if ch == nil {
		return nil
	}
	for _, id := range ch.Deleted {
		if err := p.deleteMessage(ctx, id); err != nil {
			return err
		}
	}
	for _, id := range ch.Added {
		if err := p.addMessage(ctx, id); err != nil {
			return err
		}
	}
	return p.refreshLabels(ctx, ch.LabelsChanged)
}

func (p *historyPass) deleteMessage(ctx context.Context, gmailID string) error {
	m, err := p.s.Store.GetMessageByGmailID(ctx, p.acct.ID, gmailID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // never stored
	}
	if err != nil {
		return err
	}
	if err := p.s.Store.DeleteMessage(ctx, p.acct.ID, gmailID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	p.deleted++
	p.touch(m.ThreadID)
	return nil
}

// addMessage stores a new message if it matches a group or belongs to a
// thread that is already stored.
func (p *historyPass) addMessage(ctx context.Context, gmailID string) error {
	stored, err := p.s.Store.HasMessage(ctx, p.acct.ID, gmailID)
	if err != nil {
		return err
	}
	if stored {
		// Already stored (e.g. by a backfill during the same window): only
		// its labels may have changed.
		return p.refreshLabels(ctx, []string{gmailID})
	}
	full, err := p.c.GetFull(ctx, gmailID)
	if gmailsrc.IsNotFound(err) {
		return nil // deleted since it was listed
	}
	if err != nil {
		return fmt.Errorf("sync: message %s: %w", gmailID, err)
	}

	groups, err := p.matchGroups(ctx)
	if err != nil {
		return err
	}
	var matched []matchGroup
	if !hasLabel(full.LabelIds, model.LabelDraft) {
		from, to, cc := header(full, "From"), header(full, "To"), header(full, "Cc")
		date := time.UnixMilli(full.InternalDate)
		for _, g := range groups {
			if !date.Before(g.start) && MessageMatches(g.g, from, to, cc) {
				matched = append(matched, g)
			}
		}
	}

	thread, err := p.s.Store.GetThreadByGmailID(ctx, p.acct.ID, full.ThreadId)
	threadStored := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var threadGroups []int64
	if threadStored {
		if threadGroups, err = p.s.Store.ThreadGroupIDs(ctx, thread.ID); err != nil {
			return err
		}
	}
	if len(matched) == 0 && len(threadGroups) == 0 {
		return nil // not group mail
	}

	threadID := thread.ID
	if !threadStored {
		if threadID, err = p.s.Store.UpsertThread(ctx, p.acct.ID, full.ThreadId); err != nil {
			return err
		}
	}
	if _, err := p.s.Store.UpsertMessage(ctx, StoreMessage(p.acct.ID, threadID, full)); err != nil {
		return err
	}
	p.added++
	p.touch(threadID)

	for i, g := range matched {
		if containsID(threadGroups, g.id) {
			continue
		}
		if i == 0 && len(threadGroups) == 0 {
			// A thread that is new to every group: store the rest of it,
			// as backfill would, so the classifier sees full context.
			id, fetched, err := p.s.backfillThread(ctx, p.c, p.acct, g.id, g.g, g.start, full.ThreadId)
			if err != nil {
				return err
			}
			p.added += fetched
			if id != 0 {
				continue
			}
		}
		if err := p.s.Store.AddThreadToGroup(ctx, threadID, g.id); err != nil {
			return err
		}
	}
	return nil
}

// refreshLabels updates the labels of the stored messages among ids. It
// reads each affected thread's metadata once.
func (p *historyPass) refreshLabels(ctx context.Context, ids []string) error {
	byThread := map[string][]string{} // Gmail thread ID -> Gmail message IDs
	var order []string
	threadIDs := map[string]int64{}
	for _, id := range ids {
		m, err := p.s.Store.GetMessageByGmailID(ctx, p.acct.ID, id)
		if errors.Is(err, store.ErrNotFound) {
			continue // not group mail
		}
		if err != nil {
			return err
		}
		t, err := p.s.Store.GetThread(ctx, m.ThreadID)
		if err != nil {
			return err
		}
		if _, ok := byThread[t.GmailID]; !ok {
			order = append(order, t.GmailID)
			threadIDs[t.GmailID] = t.ID
		}
		byThread[t.GmailID] = append(byThread[t.GmailID], id)
	}
	for _, tid := range order {
		th, err := p.c.GetThreadMetadata(ctx, tid)
		if gmailsrc.IsNotFound(err) {
			continue // deleted; history reports the deletions
		}
		if err != nil {
			return fmt.Errorf("sync: thread %s: %w", tid, err)
		}
		labels := map[string]*gmail.Message{}
		for _, m := range th.Messages {
			if m != nil {
				labels[m.Id] = m
			}
		}
		for _, id := range byThread[tid] {
			m, ok := labels[id]
			if !ok {
				continue // no longer in the thread
			}
			if err := p.s.Store.UpdateMessageLabels(ctx, p.acct.ID, id, m.LabelIds); err != nil &&
				!errors.Is(err, store.ErrNotFound) {
				return err
			}
			p.labels++
			p.touch(threadIDs[tid])
		}
	}
	return nil
}

// matchGroups loads every group with its members and start time once per
// pass.
func (p *historyPass) matchGroups(ctx context.Context) ([]matchGroup, error) {
	if p.groups != nil {
		return p.groups, nil
	}
	groups, err := p.s.Store.ListGroups(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]matchGroup, 0, len(groups))
	for _, g := range groups {
		members, err := p.s.Store.ListMembers(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("sync: members of group %d: %w", g.ID, err)
		}
		start, err := p.s.startTime(ctx, g.StartDate)
		if err != nil {
			return nil, err
		}
		out = append(out, matchGroup{id: g.ID, name: g.Name, g: ModelGroup(g.Name, members), start: start})
	}
	p.groups = out
	return out, nil
}
