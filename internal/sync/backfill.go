package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	gmail "google.golang.org/api/gmail/v1"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/mimetext"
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
	// ThreadsSearched counts the threads Gmail search returned.
	ThreadsSearched int
	// MessagesFetched counts the full messages fetched and stored.
	MessagesFetched int
}

// Backfill stores the group's mail since its start date in the account:
// it searches Gmail (gmailsrc.BuildQueries) for threads from, to or cc any
// member, keeps those where a message on or after the start date matches the
// group locally, fetches the whole thread's messages that are not already
// stored, and associates the thread with the group.
//
// It is idempotent and resumable: finished threads are recorded per group, so
// an interrupted run continues where it stopped, and a completed run is
// skipped until the start date moves earlier or the members change. After
// the first backfill in an account it records the account's history ID (read
// before searching, so incremental sync sees anything that arrives during
// the backfill); an existing history ID is never overwritten.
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

	c, err := s.client(ctx, acct)
	if err != nil {
		return res, err
	}
	s.refreshAliasesIfStale(ctx, c, acct)

	// Read the history ID before searching, but only for an account that
	// has none yet.
	var historyID uint64
	if _, err := s.Store.GetSyncState(ctx, acct.ID); errors.Is(err, store.ErrNotFound) {
		p, err := c.Profile(ctx)
		if err != nil {
			return res, fmt.Errorf("sync: profile of %s: %w", acct.Email, err)
		}
		historyID = p.HistoryId
	} else if err != nil {
		return res, err
	}

	if p, err := s.Store.GetBackfillProgress(ctx, acct.ID, group.ID); err == nil &&
		p.Completed() && p.MembersKey == key && p.StartDate <= group.StartDate {
		res.Skipped = true
		return res, s.recordHistoryID(ctx, acct.ID, historyID)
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

	var threads []string
	seen := map[string]bool{}
	for _, q := range gmailsrc.BuildQueries(gmailsrc.Members(addressesAndDomains(members)), start) {
		ids, err := c.SearchThreads(ctx, q)
		if err != nil {
			return res, fmt.Errorf("sync: search for group %q: %w", group.Name, err)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				threads = append(threads, id)
			}
		}
	}
	res.ThreadsSearched = len(threads)

	for _, tid := range threads {
		if done[tid] {
			// Finished earlier in this run; it may still belong to the group.
			if t, err := s.Store.GetThreadByGmailID(ctx, acct.ID, tid); err == nil {
				if gids, err := s.Store.ThreadGroupIDs(ctx, t.ID); err == nil && containsID(gids, group.ID) {
					res.ThreadIDs = append(res.ThreadIDs, t.ID)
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
			res.ThreadIDs = append(res.ThreadIDs, id)
		}
		if err := s.Store.MarkBackfillThreadDone(ctx, acct.ID, group.ID, tid); err != nil {
			return res, err
		}
	}

	if err := s.Store.CompleteBackfill(ctx, acct.ID, group.ID); err != nil {
		return res, err
	}
	if err := s.recordHistoryID(ctx, acct.ID, historyID); err != nil {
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

// backfillThread loads one thread's metadata, and if it matches the group,
// stores every message not yet stored, refreshes the labels of the rest and
// associates the thread with the group. It returns the internal thread ID
// (0 when the thread does not match) and how many messages it fetched.
func (s *Syncer) backfillThread(ctx context.Context, c gmailsrc.Client, acct store.Account,
	groupID int64, g model.Group, start time.Time, gmailThreadID string) (int64, int, error) {
	th, err := c.GetThreadMetadata(ctx, gmailThreadID)
	if gmailsrc.IsNotFound(err) {
		return 0, 0, nil // deleted since the search
	}
	if err != nil {
		return 0, 0, fmt.Errorf("sync: thread %s: %w", gmailThreadID, err)
	}
	if !threadMatches(th.Messages, g, start) {
		return 0, 0, nil
	}
	threadID, err := s.Store.UpsertThread(ctx, acct.ID, gmailThreadID)
	if err != nil {
		return 0, 0, err
	}
	fetched := 0
	for _, meta := range th.Messages {
		stored, err := s.Store.HasMessage(ctx, acct.ID, meta.Id)
		if err != nil {
			return 0, fetched, err
		}
		if stored {
			if err := s.Store.UpdateMessageLabels(ctx, acct.ID, meta.Id, meta.LabelIds); err != nil {
				return 0, fetched, err
			}
			continue
		}
		full, err := c.GetFull(ctx, meta.Id)
		if gmailsrc.IsNotFound(err) {
			continue
		}
		if err != nil {
			return 0, fetched, fmt.Errorf("sync: message %s: %w", meta.Id, err)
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
func threadMatches(msgs []*gmail.Message, g model.Group, start time.Time) bool {
	for _, m := range msgs {
		if m == nil || hasLabel(m.LabelIds, model.LabelDraft) {
			continue
		}
		if time.UnixMilli(m.InternalDate).Before(start) {
			continue
		}
		if MessageMatches(g, header(m, "From"), header(m, "To"), header(m, "Cc")) {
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

// StoreMessage converts a Gmail message in "full" format into a store
// message: the headers model.Classify needs, all labels (SENT and DRAFT
// included), the trimmed plain-text body and attachment metadata.
func StoreMessage(accountID, threadID int64, m *gmail.Message) store.Message {
	text, atts := mimetext.Extract(m)
	out := store.Message{
		AccountID:       accountID,
		GmailID:         m.Id,
		ThreadID:        threadID,
		From:            header(m, "From"),
		To:              header(m, "To"),
		Cc:              header(m, "Cc"),
		Subject:         header(m, "Subject"),
		Date:            header(m, "Date"),
		MessageIDHeader: header(m, "Message-ID"),
		InReplyTo:       header(m, "In-Reply-To"),
		References:      header(m, "References"),
		ListUnsubscribe: header(m, "List-Unsubscribe"),
		AutoSubmitted:   header(m, "Auto-Submitted"),
		Labels:          append([]string(nil), m.LabelIds...),
		InternalDate:    time.UnixMilli(m.InternalDate),
		BodyText:        text,
	}
	for _, a := range atts {
		out.Attachments = append(out.Attachments, store.Attachment{Name: a.Filename, MIMEType: a.MimeType, Size: a.Size})
	}
	return out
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

func (s *Syncer) recordHistoryID(ctx context.Context, accountID int64, id uint64) error {
	if id == 0 {
		return nil
	}
	// Another sync may have stored one meanwhile; never overwrite it.
	if _, err := s.Store.GetSyncState(ctx, accountID); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return s.Store.SetHistoryID(ctx, accountID, strconv.FormatUint(id, 10))
}

func header(m *gmail.Message, name string) string {
	if m == nil || m.Payload == nil {
		return ""
	}
	for _, h := range m.Payload.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func hasLabel(labels []string, l string) bool {
	for _, x := range labels {
		if x == l {
			return true
		}
	}
	return false
}

func containsID(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
