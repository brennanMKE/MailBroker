package sync

// Thread status: classify each thread per group, compute due_at in business
// days and persist the result to thread_group_status. Callers recompute after
// every sync pass (RecomputeStatus with the touched threads), after a group
// edit (RecomputeGroupStatus), after a settings change (RecomputeAllStatus),
// and on dismiss or undo (DismissThread, UndoDismissal). Overdue is not
// stored because it depends on now; read it with StatusOverdue.

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/bizdays"
	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// RecomputeStatus reclassifies each thread in every group it belongs to and
// upserts its status, awaiting time and due time.
//
// Dismissal rule: a dismissed thread stays dismissed until its messages make
// it needs_reply with an awaiting_since later than the one recorded when it
// was dismissed (or, if none was recorded, later than the dismissal itself).
// That clears the dismissal and stores the new needs_reply status.
func RecomputeStatus(ctx context.Context, st *store.Store, threadIDs []int64) error {
	r, err := newStatusRecomputer(ctx, st)
	if err != nil {
		return err
	}
	for _, id := range threadIDs {
		groupIDs, err := st.ThreadGroupIDs(ctx, id)
		if err != nil {
			return fmt.Errorf("sync: groups of thread %d: %w", id, err)
		}
		if err := r.thread(ctx, id, groupIDs); err != nil {
			return err
		}
	}
	return nil
}

// RecomputeGroupStatus recomputes every thread's status in one group, after
// the group's members or deadline change.
func RecomputeGroupStatus(ctx context.Context, st *store.Store, groupID int64) error {
	r, err := newStatusRecomputer(ctx, st)
	if err != nil {
		return err
	}
	threadIDs, err := st.GroupThreadIDs(ctx, groupID)
	if err != nil {
		return fmt.Errorf("sync: threads of group %d: %w", groupID, err)
	}
	for _, id := range threadIDs {
		if err := r.thread(ctx, id, []int64{groupID}); err != nil {
			return err
		}
	}
	return nil
}

// RecomputeAllStatus recomputes every thread in every group, after the time
// zone or holidays change.
func RecomputeAllStatus(ctx context.Context, st *store.Store) error {
	groups, err := st.ListGroups(ctx, nil)
	if err != nil {
		return fmt.Errorf("sync: list groups: %w", err)
	}
	for _, g := range groups {
		if err := RecomputeGroupStatus(ctx, st, g.ID); err != nil {
			return err
		}
	}
	return nil
}

// DismissThread marks a thread "no reply needed" in a group. The status is
// recomputed first so the dismissal records the current awaiting_since, which
// a later message must beat to clear it. by is free text such as "admin" or
// "key:<id>".
func DismissThread(ctx context.Context, st *store.Store, threadID, groupID int64, by, note string) error {
	if _, err := st.GetThreadStatus(ctx, threadID, groupID); err != nil {
		return fmt.Errorf("sync: dismiss thread %d in group %d: %w", threadID, groupID, err)
	}
	r, err := newStatusRecomputer(ctx, st)
	if err != nil {
		return err
	}
	if err := r.thread(ctx, threadID, []int64{groupID}); err != nil {
		return err
	}
	return st.Dismiss(ctx, threadID, groupID, by, note)
}

// UndoDismissal clears a thread's dismissal in a group and recomputes its
// status.
func UndoDismissal(ctx context.Context, st *store.Store, threadID, groupID int64) error {
	if err := st.ClearDismissal(ctx, threadID, groupID); err != nil {
		return fmt.Errorf("sync: undo dismissal of thread %d in group %d: %w", threadID, groupID, err)
	}
	r, err := newStatusRecomputer(ctx, st)
	if err != nil {
		return err
	}
	return r.thread(ctx, threadID, []int64{groupID})
}

// StatusCalendar builds the business-day calendar from the stored time zone
// and holidays. An unset time zone means the server's local zone.
func StatusCalendar(ctx context.Context, st *store.Store) (bizdays.Calendar, error) {
	name, err := st.TimeZone(ctx)
	if err != nil {
		return bizdays.Calendar{}, fmt.Errorf("sync: time zone: %w", err)
	}
	loc := time.Local
	if name != "" {
		if loc, err = time.LoadLocation(name); err != nil {
			return bizdays.Calendar{}, fmt.Errorf("sync: time zone %q: %w", name, err)
		}
	}
	hs, err := st.ListHolidays(ctx)
	if err != nil {
		return bizdays.Calendar{}, fmt.Errorf("sync: holidays: %w", err)
	}
	cal := bizdays.Calendar{Location: loc}
	for _, h := range hs {
		d, err := time.Parse("2006-01-02", h.Date)
		if err != nil {
			return bizdays.Calendar{}, fmt.Errorf("sync: holiday %q: %w", h.Date, err)
		}
		// Built in loc and never converted with In, so the date can't shift.
		cal.Holidays = append(cal.Holidays, time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc))
	}
	return cal, nil
}

// StatusOverdue reports whether a needs_reply thread is past its due time and
// by how many whole business days. It is computed at read time because it
// depends on now. Other statuses are never overdue. overdue can be true while
// days is still 0, until a full business day has passed.
func StatusOverdue(cal bizdays.Calendar, ts store.ThreadStatus, now time.Time) (overdue bool, days int) {
	if ts.Status != store.StatusNeedsReply || ts.DueAt == nil {
		return false, 0
	}
	return now.After(*ts.DueAt), cal.OverdueDays(*ts.DueAt, now)
}

// statusRecomputer caches what a recompute needs across threads.
type statusRecomputer struct {
	st       *store.Store
	cal      bizdays.Calendar
	groups   map[int64]statusGroup
	accounts map[int64]model.Identity
}

type statusGroup struct {
	g        model.Group
	deadline int
}

func newStatusRecomputer(ctx context.Context, st *store.Store) (*statusRecomputer, error) {
	cal, err := StatusCalendar(ctx, st)
	if err != nil {
		return nil, err
	}
	return &statusRecomputer{
		st:       st,
		cal:      cal,
		groups:   map[int64]statusGroup{},
		accounts: map[int64]model.Identity{},
	}, nil
}

func (r *statusRecomputer) group(ctx context.Context, id int64) (statusGroup, error) {
	if g, ok := r.groups[id]; ok {
		return g, nil
	}
	sg, err := r.st.GetGroup(ctx, id)
	if err != nil {
		return statusGroup{}, fmt.Errorf("sync: group %d: %w", id, err)
	}
	members, err := r.st.ListMembers(ctx, id)
	if err != nil {
		return statusGroup{}, fmt.Errorf("sync: members of group %d: %w", id, err)
	}
	g := statusGroup{g: model.Group{Name: sg.Name}, deadline: sg.DeadlineBusinessDays}
	for _, m := range members {
		switch m.Kind {
		case store.MemberAddress:
			g.g.Addresses = append(g.g.Addresses, m.Value)
		case store.MemberDomain:
			g.g.Domains = append(g.g.Domains, m.Value)
		}
	}
	r.groups[id] = g
	return g, nil
}

func (r *statusRecomputer) identity(ctx context.Context, accountID int64) (model.Identity, error) {
	if id, ok := r.accounts[accountID]; ok {
		return id, nil
	}
	a, err := r.st.GetAccount(ctx, accountID)
	if err != nil {
		return model.Identity{}, fmt.Errorf("sync: account %d: %w", accountID, err)
	}
	id, err := AccountIdentity(ctx, r.st, a)
	if err != nil {
		return model.Identity{}, err
	}
	r.accounts[accountID] = id
	return id, nil
}

// thread recomputes one thread's status in the given groups.
func (r *statusRecomputer) thread(ctx context.Context, threadID int64, groupIDs []int64) error {
	if len(groupIDs) == 0 {
		return nil
	}
	t, err := r.st.GetThread(ctx, threadID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted since it was queued
	}
	if err != nil {
		return fmt.Errorf("sync: thread %d: %w", threadID, err)
	}
	me, err := r.identity(ctx, t.AccountID)
	if err != nil {
		return err
	}
	stored, err := r.st.ListThreadMessages(ctx, threadID)
	if err != nil {
		return fmt.Errorf("sync: messages of thread %d: %w", threadID, err)
	}
	msgs := make([]model.Msg, len(stored))
	for i, m := range stored {
		msgs[i] = statusMsg(m)
	}
	for _, gid := range groupIDs {
		g, err := r.group(ctx, gid)
		if err != nil {
			return err
		}
		prev, err := r.st.GetThreadStatus(ctx, threadID, gid)
		if errors.Is(err, store.ErrNotFound) {
			continue // not (or no longer) in this group
		}
		if err != nil {
			return fmt.Errorf("sync: status of thread %d in group %d: %w", threadID, gid, err)
		}
		res := model.Classify(msgs, g.g, me)
		next := store.ThreadStatus{ThreadID: threadID, GroupID: gid, Status: store.Status(res.Status)}
		if !res.AwaitingSince.IsZero() {
			since := res.AwaitingSince
			next.AwaitingSince = &since
		}
		if res.Status == model.StatusNeedsReply {
			due := r.cal.DueAt(res.AwaitingSince, g.deadline)
			next.DueAt = &due
		}
		if prev.DismissedAt != nil {
			if !statusClearsDismissal(prev, res) {
				// Keep the dismissal and the awaiting time it recorded.
				next = prev
				next.Status = store.StatusDismissed
				if err := r.st.SetThreadStatus(ctx, next); err != nil {
					return fmt.Errorf("sync: set status of thread %d in group %d: %w", threadID, gid, err)
				}
				continue
			}
			if err := r.st.ClearDismissal(ctx, threadID, gid); err != nil {
				return fmt.Errorf("sync: clear dismissal of thread %d in group %d: %w", threadID, gid, err)
			}
		}
		if err := r.st.SetThreadStatus(ctx, next); err != nil {
			return fmt.Errorf("sync: set status of thread %d in group %d: %w", threadID, gid, err)
		}
	}
	return nil
}

// statusClearsDismissal reports whether a fresh classification clears a
// dismissal: it must be needs_reply, awaiting a message later than the one
// recorded at dismissal (or later than the dismissal, if none was recorded).
func statusClearsDismissal(prev store.ThreadStatus, res model.Result) bool {
	if res.Status != model.StatusNeedsReply {
		return false
	}
	threshold := prev.AwaitingSince
	if threshold == nil {
		threshold = prev.DismissedAt
	}
	return threshold == nil || res.AwaitingSince.After(*threshold)
}

// statusMsg maps a stored message onto the classifier's view of it.
func statusMsg(m store.Message) model.Msg {
	return model.Msg{
		ID:              m.SourceID,
		From:            m.From,
		To:              statusAddrList(m.To),
		Cc:              statusAddrList(m.Cc),
		FromMe:          m.FromMe,
		Draft:           m.Draft,
		Date:            m.InternalDate,
		ListUnsubscribe: m.ListUnsubscribe,
		AutoSubmitted:   m.AutoSubmitted,
	}
}

// statusAddrList splits an address header into its addresses. If the header
// doesn't parse, it falls back to splitting on commas.
func statusAddrList(h string) []string {
	h = strings.TrimSpace(h)
	if h == "" {
		return nil
	}
	if list, err := mail.ParseAddressList(h); err == nil {
		out := make([]string, len(list))
		for i, a := range list {
			out[i] = a.Address
		}
		return out
	}
	var out []string
	for _, p := range strings.Split(h, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
