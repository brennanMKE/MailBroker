package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// BackfillResult reports what one Backfill did.
type BackfillResult struct {
	// Skipped is true when the group was already fully backfilled from its
	// start date with its current members, so nothing was searched.
	Skipped bool
	// ThreadIDs are the internal IDs of the threads associated with the
	// group in this run, whether newly stored or already present. 0014 and
	// 0016 recompute status for these.
	ThreadIDs []int64
	// ThreadsSearched counts the threads the source's search returned.
	ThreadsSearched int
	// MessagesFetched counts the full messages fetched and stored.
	MessagesFetched int
}

// Backfill stores the group's mail since its start date in the account:
// it searches the mail source (mailsrc.Source.Search) for mail from, to or
// cc any member, keeps the threads where a message on or after the start
// date matches the group locally, fetches the whole thread's messages that
// are not already stored, and associates the thread with the group.
//
// It is idempotent and resumable: finished threads are recorded per group, so
// an interrupted run continues where it stopped, and a completed run is
// skipped until the start date moves earlier or the members change. After
// the first backfill in an account it records the account's change cursor
// (read before searching, so incremental sync sees anything that arrives
// during the backfill); an existing cursor is never overwritten.
func (s *Syncer) Backfill(ctx context.Context, acct store.Account, group store.Group) (BackfillResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backfill(ctx, acct, group)
}

func (s *Syncer) backfill(ctx context.Context, acct store.Account, group store.Group) (BackfillResult, error) {
	var res BackfillResult
	members, err := s.Store.ListMembers(ctx, group.ID)
	if err != nil {
		return res, fmt.Errorf("sync: members of group %d: %w", group.ID, err)
	}
	start, err := s.startTime(ctx, group.StartDate)
	if err != nil {
		return res, err
	}
	mg := ModelGroup(group.Name, members)
	key := membersKey(members)

	c, err := s.source(ctx, acct)
	if err != nil {
		return res, err
	}
	s.refreshAliasesIfStale(ctx, c, acct)

	// Read the cursor before searching, but only for an account that has
	// none yet.
	var cursor string
	if _, err := s.Store.GetSyncState(ctx, acct.ID); errors.Is(err, store.ErrNotFound) {
		p, err := c.Profile(ctx)
		if err != nil {
			return res, fmt.Errorf("sync: profile of %s: %w", acct.Email, err)
		}
		cursor = p.Cursor
	} else if err != nil {
		return res, err
	}

	if p, err := s.Store.GetBackfillProgress(ctx, acct.ID, group.ID); err == nil &&
		p.Completed() && p.MembersKey == key && p.StartDate <= group.StartDate {
		res.Skipped = true
		return res, s.recordCursor(ctx, acct.ID, cursor)
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return res, err
	}

	if _, err := s.Store.StartBackfill(ctx, acct.ID, group.ID, group.StartDate, key); err != nil {
		return res, err
	}
	done, err := s.Store.BackfillThreadsDone(ctx, acct.ID, group.ID)
	if err != nil {
		return res, err
	}

	threads, merged, err := s.searchThreads(ctx, c, acct, members, start)
	if err != nil {
		return res, fmt.Errorf("sync: search for group %q: %w", group.Name, err)
	}
	res.ThreadsSearched = len(threads)
	// A thread merged into one the group already has needs its status
	// recomputed even if the search doesn't revisit it.
	for _, id := range merged {
		if gids, err := s.Store.ThreadGroupIDs(ctx, id); err == nil && containsID(gids, group.ID) {
			res.ThreadIDs = mergeIDs(res.ThreadIDs, []int64{id})
		}
	}

	for _, tid := range threads {
		if done[tid] {
			// Finished earlier in this run; it may still belong to the group.
			if t, err := s.Store.GetThreadBySourceID(ctx, acct.ID, tid); err == nil {
				if gids, err := s.Store.ThreadGroupIDs(ctx, t.ID); err == nil && containsID(gids, group.ID) {
					res.ThreadIDs = mergeIDs(res.ThreadIDs, []int64{t.ID})
				}
			}
			continue
		}
		id, fetched, err := s.backfillThread(ctx, c, acct, group.ID, mg, start, tid)
		if err != nil {
			return res, err
		}
		res.MessagesFetched += fetched
		if id != 0 {
			res.ThreadIDs = mergeIDs(res.ThreadIDs, []int64{id})
		}
		if err := s.Store.MarkBackfillThreadDone(ctx, acct.ID, group.ID, tid); err != nil {
			return res, err
		}
	}

	if err := s.Store.CompleteBackfill(ctx, acct.ID, group.ID); err != nil {
		return res, err
	}
	if err := s.recordCursor(ctx, acct.ID, cursor); err != nil {
		return res, err
	}
	s.logf("sync: backfilled group %q for %s: %d threads searched, %d matched, %d messages fetched",
		group.Name, acct.Email, res.ThreadsSearched, len(res.ThreadIDs), res.MessagesFetched)
	if s.OnThreadsChanged != nil && len(res.ThreadIDs) > 0 {
		if err := s.OnThreadsChanged(ctx, res.ThreadIDs); err != nil {
			return res, fmt.Errorf("sync: after backfill of group %q: %w", group.Name, err)
		}
	}
	return res, nil
}

// BackfillAccount backfills every group in the account and returns the
// internal IDs of all threads associated with any group, without duplicates.
// It stops at the first error.
func (s *Syncer) BackfillAccount(ctx context.Context, acct store.Account) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backfillAccount(ctx, acct)
}

func (s *Syncer) backfillAccount(ctx context.Context, acct store.Account) ([]int64, error) {
	groups, err := s.Store.ListGroups(ctx, nil)
	if err != nil {
		return nil, err
	}
	var out []int64
	seen := map[int64]bool{}
	for _, g := range groups {
		res, err := s.backfill(ctx, acct, g)
		if err != nil {
			return out, err
		}
		for _, id := range res.ThreadIDs {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// searchThreads runs the source search for members since start and returns
// the matching source thread IDs, each once, in the order found, and the
// internal IDs of stored threads the search merged (see applyMerges). With
// no members it searches nothing.
func (s *Syncer) searchThreads(ctx context.Context, c mailsrc.Source, acct store.Account, members []store.Member,
	start time.Time) ([]string, []int64, error) {
	addrs, domains := addressesAndDomains(members)
	q := mailsrc.Query{Addresses: addrs, Domains: domains, Since: start}
	if q.Empty() {
		return nil, nil, nil
	}
	refs, err := c.Search(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	merged, err := s.applyMerges(ctx, c, acct)
	if err != nil {
		return nil, nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range refs {
		if r.ThreadID == "" {
			// Every source assigns threads (the IMAP source from headers),
			// so such a message can't be stored.
			s.logf("sync: skipping message %q without a thread ID", r.ID)
			continue
		}
		if !seen[r.ThreadID] {
			seen[r.ThreadID] = true
			out = append(out, r.ThreadID)
		}
	}
	return out, merged, nil
}

// applyMerges moves the stored threads the source merged
// (mailsrc.ThreadMerger: a new message linked two threads stored
// separately) into their targets, and returns the internal IDs of the
// resulting threads, each once. Call it right after Search or Changes,
// before looking up the thread IDs they returned.
func (s *Syncer) applyMerges(ctx context.Context, c mailsrc.Source, acct store.Account) ([]int64, error) {
	m, ok := c.(mailsrc.ThreadMerger)
	if !ok {
		return nil, nil
	}
	var out []int64
	for _, mg := range m.TakeMerges() {
		id, err := s.Store.MergeThreads(ctx, acct.ID, mg.From, mg.Into)
		if err != nil {
			return out, err
		}
		if id != 0 {
			s.logf("sync: %s: merged thread %q into %q", acct.Email, mg.From, mg.Into)
			out = mergeIDs(out, []int64{id})
		}
	}
	return out, nil
}

// backfillThread loads one thread's messages (headers only), and if it
// matches the group, stores every message not yet stored, refreshes the
// flags of the rest and associates the thread with the group. It returns the
// internal thread ID (0 when the thread does not match) and how many
// messages it fetched.
func (s *Syncer) backfillThread(ctx context.Context, c mailsrc.Source, acct store.Account,
	groupID int64, g model.Group, start time.Time, sourceThreadID string) (int64, int, error) {
	msgs, err := c.Thread(ctx, sourceThreadID)
	if errors.Is(err, mailsrc.ErrNotFound) {
		return 0, 0, nil // deleted since the search
	}
	if err != nil {
		return 0, 0, fmt.Errorf("sync: thread %s: %w", sourceThreadID, err)
	}
	if !threadMatches(msgs, g, start) {
		return 0, 0, nil
	}
	threadID, err := s.Store.UpsertThread(ctx, acct.ID, sourceThreadID)
	if err != nil {
		return 0, 0, err
	}
	fetched := 0
	for _, meta := range msgs {
		stored, err := s.Store.HasMessage(ctx, acct.ID, meta.ID)
		if err != nil {
			return 0, fetched, err
		}
		if stored {
			if err := s.Store.UpdateMessageFlags(ctx, acct.ID, meta.ID, messageFlags(meta)); err != nil {
				return 0, fetched, err
			}
			continue
		}
		full, err := c.Message(ctx, meta.ID)
		if errors.Is(err, mailsrc.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, fetched, fmt.Errorf("sync: message %s: %w", meta.ID, err)
		}
		if _, err := s.Store.UpsertMessage(ctx, StoreMessage(acct.ID, threadID, full)); err != nil {
			return 0, fetched, err
		}
		fetched++
	}
	if err := s.Store.AddThreadToGroup(ctx, threadID, groupID); err != nil {
		return 0, fetched, err
	}
	return threadID, fetched, nil
}

// threadMatches reports whether any message (not a draft) dated on or after
// start has a group member in From, To or Cc.
func threadMatches(msgs []mailsrc.Message, g model.Group, start time.Time) bool {
	for _, m := range msgs {
		if m.Draft || m.Date.Before(start) {
			continue
		}
		if MessageMatches(g, m.From, m.To, m.Cc) {
			return true
		}
	}
	return false
}

// MessageMatches reports whether a message with these From, To and Cc header
// values involves a member of g.
func MessageMatches(g model.Group, from, to, cc string) bool {
	return g.MatchAny(AddressList(from)) || g.MatchAny(AddressList(to)) || g.MatchAny(AddressList(cc))
}

// StoreMessage converts a full message from the mail source into a store
// message: the headers model.Classify needs, FromMe and Draft, the
// provider's labels (display only), the trimmed plain-text body and
// attachment metadata.
func StoreMessage(accountID, threadID int64, m mailsrc.Message) store.Message {
	out := store.Message{
		AccountID:       accountID,
		SourceID:        m.ID,
		ThreadID:        threadID,
		From:            m.From,
		To:              m.To,
		Cc:              m.Cc,
		Subject:         m.Subject,
		Date:            m.DateHeader,
		MessageIDHeader: m.MessageID,
		InReplyTo:       m.InReplyTo,
		References:      m.References,
		ListUnsubscribe: m.ListUnsubscribe,
		AutoSubmitted:   m.AutoSubmitted,
		FromMe:          m.FromMe,
		Draft:           m.Draft,
		Labels:          append([]string(nil), m.Labels...),
		InternalDate:    m.Date,
		BodyText:        m.Text,
	}
	for _, a := range m.Attachments {
		out.Attachments = append(out.Attachments, store.Attachment{Name: a.Name, MIMEType: a.MIMEType, Size: a.Size})
	}
	out.Locations = storeLocations(m.Locations)
	return out
}

// storeLocations converts a source message's IMAP locations. Nil stays nil,
// so the stored ones are kept for sources that have none.
func storeLocations(locs []mailsrc.Location) []store.MessageLocation {
	if locs == nil {
		return nil
	}
	out := make([]store.MessageLocation, 0, len(locs))
	for _, l := range locs {
		out = append(out, store.MessageLocation{Mailbox: l.Mailbox, UIDValidity: l.UIDValidity, UID: l.UID})
	}
	return out
}

// messageFlags are the parts of a source message that change after it
// arrives.
func messageFlags(m mailsrc.Message) store.MessageFlags {
	return store.MessageFlags{FromMe: m.FromMe, Draft: m.Draft, Labels: append([]string(nil), m.Labels...),
		Locations: storeLocations(m.Locations)}
}

// ModelGroup builds the matcher for a stored group's members.
func ModelGroup(name string, members []store.Member) model.Group {
	addrs, domains := addressesAndDomains(members)
	return model.Group{Name: name, Addresses: addrs, Domains: domains}
}

func addressesAndDomains(members []store.Member) (addrs, domains []string) {
	for _, m := range members {
		switch m.Kind {
		case store.MemberAddress:
			addrs = append(addrs, m.Value)
		case store.MemberDomain:
			domains = append(domains, m.Value)
		}
	}
	return addrs, domains
}

// membersKey identifies a member set, independent of order.
func membersKey(members []store.Member) string {
	vals := make([]string, 0, len(members))
	for _, m := range members {
		vals = append(vals, string(m.Kind)+":"+m.Value)
	}
	sort.Strings(vals)
	sum := sha256.Sum256([]byte(strings.Join(vals, "\n")))
	return hex.EncodeToString(sum[:])
}

// startTime is midnight at the start of date in the configured time zone
// (the machine's local zone when none is set).
func (s *Syncer) startTime(ctx context.Context, date string) (time.Time, error) {
	loc := time.Local
	name, err := s.Store.TimeZone(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if name != "" {
		if loc, err = time.LoadLocation(name); err != nil {
			return time.Time{}, fmt.Errorf("sync: time zone %q: %w", name, err)
		}
	}
	t, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("sync: group start date %q: %w", date, err)
	}
	return t, nil
}

func (s *Syncer) recordCursor(ctx context.Context, accountID int64, cursor string) error {
	if cursor == "" {
		return nil
	}
	// Another sync may have stored one meanwhile; never overwrite it.
	if _, err := s.Store.GetSyncState(ctx, accountID); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return s.Store.SetSyncCursor(ctx, accountID, cursor)
}

func containsID(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
