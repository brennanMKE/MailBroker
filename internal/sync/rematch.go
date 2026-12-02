package sync

// Re-match after group edits (issue 0015). The web UI changes a group with
// store.EditGroup, which queues store.GroupChange rows; ProcessGroupChanges
// consumes the queue:
//
//   - Removed members, or a start date moved later: every thread in the group
//     is matched again on its stored From, To and Cc. Threads that no longer
//     match lose their thread_group_status row, and a thread left in no group
//     is deleted with its messages.
//   - Added members, or a start date moved earlier: stored threads in any
//     group that now match are associated locally, then Gmail is searched for
//     only the new members (or, for an earlier start date, for every member
//     from the new date) and the new threads are stored.
//   - Status is then recomputed for the group.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// RematchResult reports what re-matching one group did.
type RematchResult struct {
	GroupID int64
	// Added and Removed are the net member changes since the oldest queued
	// change (a member added and removed again appears in neither).
	Added   []store.Member
	Removed []store.Member
	// OldStartDate is the start date before the oldest queued change;
	// StartDate is the current one.
	OldStartDate string
	StartDate    string
	// ThreadsAssociated are stored threads newly associated with the group
	// by local re-matching.
	ThreadsAssociated []int64
	// ThreadsDissociated are threads removed from the group because they no
	// longer match it.
	ThreadsDissociated []int64
	// ThreadsPurged counts dissociated threads that matched no other group
	// and were deleted with their messages.
	ThreadsPurged int
	// Backfilled are the threads associated with the group by searching
	// Gmail, in any account.
	Backfilled []int64
	// FullBackfill is true when an account had no completed backfill for the
	// group's previous members, so the regular full Backfill ran instead of
	// one scoped to the change.
	FullBackfill bool
}

// ProcessGroupChanges handles every queued group change (see
// store.EditGroup), group by group, and deletes the changes it handled. On
// error it stops; the failed group's changes stay queued and are retried by
// the next call, which is safe because re-matching is idempotent.
func (s *Syncer) ProcessGroupChanges(ctx context.Context) ([]RematchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, err := s.Store.PendingGroupChanges(ctx)
	if err != nil {
		return nil, fmt.Errorf("sync: pending group changes: %w", err)
	}
	var order []int64
	byGroup := map[int64][]store.GroupChange{}
	for _, c := range pending {
		if _, ok := byGroup[c.GroupID]; !ok {
			order = append(order, c.GroupID)
		}
		byGroup[c.GroupID] = append(byGroup[c.GroupID], c)
	}
	var out []RematchResult
	for _, gid := range order {
		changes := byGroup[gid]
		ids := make([]int64, len(changes))
		for i, c := range changes {
			ids[i] = c.ID
		}
		g, err := s.Store.GetGroup(ctx, gid)
		if errors.Is(err, store.ErrNotFound) {
			// Deleted meanwhile; its rows normally go with it.
			if err := s.Store.DeleteGroupChanges(ctx, ids); err != nil {
				return out, err
			}
			continue
		}
		if err != nil {
			return out, err
		}
		res, err := s.rematchGroup(ctx, g, changes)
		if err != nil {
			return out, err
		}
		if err := s.Store.DeleteGroupChanges(ctx, ids); err != nil {
			return out, err
		}
		out = append(out, res)
	}
	return out, nil
}

// RematchGroup applies one group's queued changes (oldest first) to the
// stored mail, as described at the top of this file. group must be the
// group's current row; its members are read from the store. It does not
// delete the changes from the queue.
func (s *Syncer) RematchGroup(ctx context.Context, group store.Group, changes []store.GroupChange) (RematchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rematchGroup(ctx, group, changes)
}

func (s *Syncer) rematchGroup(ctx context.Context, group store.Group, changes []store.GroupChange) (RematchResult, error) {
	res := RematchResult{GroupID: group.ID, StartDate: group.StartDate, OldStartDate: group.StartDate}
	members, err := s.Store.ListMembers(ctx, group.ID)
	if err != nil {
		return res, fmt.Errorf("sync: members of group %d: %w", group.ID, err)
	}
	oldMembers := membersBefore(members, changes)
	for _, c := range changes {
		if c.Kind == store.GroupStartDateChanged {
			res.OldStartDate = c.OldStartDate
			break
		}
	}
	res.Added = memberDiff(members, oldMembers)
	res.Removed = memberDiff(oldMembers, members)

	start, err := s.startTime(ctx, group.StartDate)
	if err != nil {
		return res, err
	}
	mg := ModelGroup(group.Name, members)
	earlier := group.StartDate < res.OldStartDate
	later := group.StartDate > res.OldStartDate

	// Local re-match. Gaining members or an earlier start can only add
	// threads, so every stored thread is a candidate; losing members or a
	// later start can only drop threads already in the group.
	if len(res.Removed) > 0 || later || len(res.Added) > 0 || earlier {
		if err := s.rematchStored(ctx, group.ID, mg, start, len(res.Added) > 0 || earlier, &res); err != nil {
			return res, err
		}
	}

	// Backfill what the change added, and keep 0013's progress in step so
	// the regular Backfill does not search everything again.
	var backfillErr error
	if len(res.Added) > 0 || len(res.Removed) > 0 || earlier {
		backfillErr = s.backfillChange(ctx, group, members, oldMembers, mg, start, earlier, &res)
	}

	if err := RecomputeGroupStatus(ctx, s.Store, group.ID); err != nil {
		return res, err
	}
	if len(res.Backfilled) > 0 {
		// Backfill may have fetched messages of threads that are also in
		// other groups.
		if err := RecomputeStatus(ctx, s.Store, res.Backfilled); err != nil {
			return res, err
		}
	}
	if backfillErr != nil {
		return res, backfillErr
	}
	s.logf("sync: re-matched group %q: +%d -%d members, %d threads associated, %d dissociated (%d purged), %d backfilled",
		group.Name, len(res.Added), len(res.Removed), len(res.ThreadsAssociated), len(res.ThreadsDissociated),
		res.ThreadsPurged, len(res.Backfilled))
	return res, nil
}

// rematchStored matches stored threads against g from start. When all is
// set, every stored thread is checked and matching ones are associated;
// otherwise only the group's own threads are checked. Threads in the group
// that no longer match are dissociated, and deleted if no group is left.
func (s *Syncer) rematchStored(ctx context.Context, groupID int64, g model.Group, start time.Time,
	all bool, res *RematchResult) error {
	inGroup, err := s.Store.GroupThreadIDs(ctx, groupID)
	if err != nil {
		return err
	}
	member := map[int64]bool{}
	for _, id := range inGroup {
		member[id] = true
	}
	candidates := inGroup
	if all {
		if candidates, err = s.Store.ThreadIDs(ctx); err != nil {
			return err
		}
	}
	for _, id := range candidates {
		msgs, err := s.Store.ListThreadMessages(ctx, id)
		if err != nil {
			return fmt.Errorf("sync: messages of thread %d: %w", id, err)
		}
		matches := storedThreadMatches(msgs, g, start)
		switch {
		case matches && !member[id]:
			if err := s.Store.AddThreadToGroup(ctx, id, groupID); err != nil {
				return err
			}
			res.ThreadsAssociated = append(res.ThreadsAssociated, id)
		case !matches && member[id]:
			if err := s.Store.RemoveThreadFromGroup(ctx, id, groupID); err != nil {
				return err
			}
			res.ThreadsDissociated = append(res.ThreadsDissociated, id)
			left, err := s.Store.ThreadGroupIDs(ctx, id)
			if err != nil {
				return err
			}
			if len(left) == 0 {
				if err := s.Store.DeleteThread(ctx, id); err != nil {
					return fmt.Errorf("sync: purge thread %d: %w", id, err)
				}
				res.ThreadsPurged++
			}
		}
	}
	return nil
}

// backfillChange searches Gmail in every account for what the change added.
// It is scoped when the account's last completed backfill covered exactly
// the previous members: only the added members are searched from the start
// date, or, when the start date moved before what was covered, every member
// from the new start date. The progress is then advanced to the current
// members. Otherwise, when something was added, the regular full Backfill
// runs.
func (s *Syncer) backfillChange(ctx context.Context, group store.Group, members, oldMembers []store.Member,
	g model.Group, start time.Time, earlier bool, res *RematchResult) error {
	accts, err := s.Store.ListAccounts(ctx)
	if err != nil {
		return err
	}
	oldKey, newKey := membersKey(oldMembers), membersKey(members)
	for _, acct := range accts {
		p, err := s.Store.GetBackfillProgress(ctx, acct.ID, group.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		scoped := err == nil && p.Completed() && p.MembersKey == oldKey
		if !scoped {
			if len(res.Added) == 0 && !earlier {
				continue // nothing to search; Backfill decides later
			}
			br, err := s.backfill(ctx, acct, group)
			if err != nil {
				return err
			}
			res.FullBackfill = true
			res.Backfilled = append(res.Backfilled, br.ThreadIDs...)
			continue
		}

		covered := p.StartDate
		var search []store.Member
		switch {
		case group.StartDate < covered:
			search, covered = members, group.StartDate
		case len(res.Added) > 0:
			search = res.Added
		}
		if len(search) > 0 {
			ids, err := s.backfillMembers(ctx, acct, group.ID, g, search, start)
			if err != nil {
				return err
			}
			res.Backfilled = append(res.Backfilled, ids...)
		}
		if covered != p.StartDate || newKey != p.MembersKey {
			if _, err := s.Store.StartBackfill(ctx, acct.ID, group.ID, covered, newKey); err != nil {
				return err
			}
			if err := s.Store.CompleteBackfill(ctx, acct.ID, group.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// backfillMembers searches one account for threads involving search members
// since start, and stores and associates those that match g. Threads already
// in the group are skipped without a Gmail call. It returns the threads it
// associated.
func (s *Syncer) backfillMembers(ctx context.Context, acct store.Account, groupID int64, g model.Group,
	search []store.Member, start time.Time) ([]int64, error) {
	c, err := s.client(ctx, acct)
	if err != nil {
		return nil, err
	}
	var out []int64
	seen := map[string]bool{}
	for _, q := range gmailsrc.BuildQueries(gmailsrc.Members(addressesAndDomains(search)), start) {
		tids, err := c.SearchThreads(ctx, q)
		if err != nil {
			return out, fmt.Errorf("sync: search for group %q: %w", g.Name, err)
		}
		for _, tid := range tids {
			if seen[tid] {
				continue
			}
			seen[tid] = true
			if t, err := s.Store.GetThreadByGmailID(ctx, acct.ID, tid); err == nil {
				gids, err := s.Store.ThreadGroupIDs(ctx, t.ID)
				if err != nil {
					return out, err
				}
				if containsID(gids, groupID) {
					continue
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return out, err
			}
			id, _, err := s.backfillThread(ctx, c, acct, groupID, g, start, tid)
			if err != nil {
				return out, err
			}
			if id != 0 {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// storedThreadMatches is threadMatches for stored messages: whether any
// message (not a draft) dated on or after start involves a member of g.
func storedThreadMatches(msgs []store.Message, g model.Group, start time.Time) bool {
	for _, m := range msgs {
		if m.HasLabel(model.LabelDraft) || m.InternalDate.Before(start) {
			continue
		}
		if MessageMatches(g, m.From, m.To, m.Cc) {
			return true
		}
	}
	return false
}

// membersBefore undoes changes (oldest first) on the current members to get
// the member set before the oldest change.
func membersBefore(current []store.Member, changes []store.GroupChange) []store.Member {
	type key struct {
		kind  store.MemberKind
		value string
	}
	set := map[key]bool{}
	var order []key
	for _, m := range current {
		k := key{m.Kind, m.Value}
		set[k] = true
		order = append(order, k)
	}
	for i := len(changes) - 1; i >= 0; i-- {
		c := changes[i]
		k := key{c.MemberKind, c.Value}
		switch c.Kind {
		case store.GroupMemberAdded:
			delete(set, k)
		case store.GroupMemberRemoved:
			if !set[k] {
				set[k] = true
				order = append(order, k)
			}
		}
	}
	var out []store.Member
	for _, k := range order {
		if set[k] {
			out = append(out, store.Member{Kind: k.kind, Value: k.value})
			delete(set, k) // once
		}
	}
	return out
}

// memberDiff returns the members of a that are not in b (by kind and value).
func memberDiff(a, b []store.Member) []store.Member {
	in := map[string]bool{}
	for _, m := range b {
		in[string(m.Kind)+":"+m.Value] = true
	}
	var out []store.Member
	for _, m := range a {
		if !in[string(m.Kind)+":"+m.Value] {
			out = append(out, m)
		}
	}
	return out
}
