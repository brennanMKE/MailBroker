package sync

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

const statusMe = "me@example.com"

var statusLA = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return loc
}()

// statusAt returns a Los Angeles wall-clock time in late 2026.
func statusAt(month time.Month, day, hour int) time.Time {
	return time.Date(2026, month, day, hour, 0, 0, 0, statusLA)
}

type statusFixture struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	account int64
	group   int64
	msgN    int
}

func newStatusFixture(t *testing.T) *statusFixture {
	t.Helper()
	ctx := context.Background()
	key := make([]byte, store.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mb.db"), key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetTimeZone(ctx, "America/Los_Angeles"); err != nil {
		t.Fatal(err)
	}
	acct, err := st.CreateAccount(ctx, statusMe)
	if err != nil {
		t.Fatal(err)
	}
	f := &statusFixture{t: t, ctx: ctx, st: st, account: acct.ID}
	f.group = f.newGroup("Boat Project", 1, "boat.example")
	return f
}

func (f *statusFixture) newGroup(name string, deadline int, domain string) int64 {
	f.t.Helper()
	g, err := f.st.CreateGroup(f.ctx, store.Group{Name: name, StartDate: "2026-09-01", DeadlineBusinessDays: deadline})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.st.AddMember(f.ctx, g.ID, store.MemberDomain, domain); err != nil {
		f.t.Fatal(err)
	}
	return g.ID
}

func (f *statusFixture) newThread(groups ...int64) int64 {
	f.t.Helper()
	f.msgN++
	id, err := f.st.UpsertThread(f.ctx, f.account, fmt.Sprintf("t%d", f.msgN))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, g := range groups {
		if err := f.st.AddThreadToGroup(f.ctx, id, g); err != nil {
			f.t.Fatal(err)
		}
	}
	return id
}

// add stores a message. A from of statusMe marks it SENT.
func (f *statusFixture) add(thread int64, from, to string, at time.Time) {
	f.t.Helper()
	f.msgN++
	m := store.Message{
		AccountID: f.account, GmailID: fmt.Sprintf("m%d", f.msgN), ThreadID: thread,
		From: from, To: to, Subject: "Hull", InternalDate: at, Labels: []string{"INBOX"},
	}
	if from == statusMe {
		m.Labels = []string{"SENT"}
	}
	if _, err := f.st.UpsertMessage(f.ctx, m); err != nil {
		f.t.Fatal(err)
	}
}

func (f *statusFixture) recompute(threads ...int64) {
	f.t.Helper()
	if err := RecomputeStatus(f.ctx, f.st, threads); err != nil {
		f.t.Fatalf("RecomputeStatus: %v", err)
	}
}

func (f *statusFixture) status(thread, group int64) store.ThreadStatus {
	f.t.Helper()
	ts, err := f.st.GetThreadStatus(f.ctx, thread, group)
	if err != nil {
		f.t.Fatal(err)
	}
	return ts
}

func statusExpect(t *testing.T, ts store.ThreadStatus, status store.Status, since, due *time.Time) {
	t.Helper()
	if ts.Status != status {
		t.Errorf("status = %q, want %q", ts.Status, status)
	}
	if !statusSameTime(ts.AwaitingSince, since) {
		t.Errorf("awaiting_since = %v, want %v", ts.AwaitingSince, since)
	}
	if !statusSameTime(ts.DueAt, due) {
		t.Errorf("due_at = %v, want %v", ts.DueAt, due)
	}
}

func statusSameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func statusPtr(t time.Time) *time.Time { return &t }

func TestRecomputeStatusTransitions(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)

	// No messages yet: done.
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusDone, nil, nil)

	// A member writes to me on Monday: needs_reply, due one business day later.
	in1 := statusAt(11, 30, 10)
	f.add(th, "Ann <ann@boat.example>", statusMe, in1)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in1, statusPtr(statusAt(12, 1, 10)))

	// I reply to the member: waiting_on_them, no due time.
	out1 := statusAt(11, 30, 15)
	f.add(th, statusMe, "ann@boat.example", out1)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusWaitingOnThem, &out1, nil)

	// The member answers but only to someone else: done.
	f.add(th, "ann@boat.example", "bob@elsewhere.example", statusAt(12, 1, 9))
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusDone, nil, nil)
}

func TestRecomputeStatusDueSkipsWeekendAndHoliday(t *testing.T) {
	f := newStatusFixture(t)
	if err := f.st.AddHoliday(f.ctx, store.Holiday{Date: "2026-12-07", Label: "Office closed"}); err != nil {
		t.Fatal(err)
	}
	th := f.newThread(f.group)
	// Friday 4pm: Saturday, Sunday and the Monday holiday are skipped.
	in := statusAt(12, 4, 16)
	f.add(th, "ann@boat.example", statusMe, in)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 8, 16)))
}

func TestRecomputeStatusPerGroup(t *testing.T) {
	f := newStatusFixture(t)
	other := f.newGroup("Dock", 2, "dock.example")
	th := f.newThread(f.group, other)
	in := statusAt(11, 30, 10)
	f.add(th, "ann@boat.example", statusMe+", pat@dock.example", in)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 1, 10)))
	statusExpect(t, f.status(th, other), store.StatusDone, nil, nil)
}

func TestDismissalPersistsAndIsClearedByNewMessage(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	in1 := statusAt(11, 30, 10)
	f.add(th, "ann@boat.example", statusMe, in1)
	f.recompute(th)

	if err := DismissThread(f.ctx, f.st, th, f.group, "admin", "FYI only"); err != nil {
		t.Fatalf("DismissThread: %v", err)
	}
	ts := f.status(th, f.group)
	if ts.Status != store.StatusDismissed || ts.DismissedBy != "admin" || ts.DismissNote != "FYI only" {
		t.Fatalf("after dismiss: %+v", ts)
	}

	// Recomputing with no new mail keeps the dismissal.
	f.recompute(th)
	if ts := f.status(th, f.group); ts.Status != store.StatusDismissed || ts.DismissedAt == nil {
		t.Fatalf("dismissal lost on recompute: %+v", ts)
	}

	// My reply and the member's answer not addressed to me don't clear it.
	f.add(th, statusMe, "ann@boat.example", statusAt(11, 30, 12))
	f.recompute(th)
	if ts := f.status(th, f.group); ts.Status != store.StatusDismissed {
		t.Fatalf("my reply cleared dismissal: %+v", ts)
	}
	f.add(th, "ann@boat.example", "bob@elsewhere.example", statusAt(11, 30, 13))
	f.recompute(th)
	if ts := f.status(th, f.group); ts.Status != store.StatusDismissed {
		t.Fatalf("done-making message cleared dismissal: %+v", ts)
	}

	// A new member message to me makes it needs_reply with a later
	// awaiting_since, which clears the dismissal.
	in2 := statusAt(12, 2, 9)
	f.add(th, "ann@boat.example", statusMe, in2)
	f.recompute(th)
	ts = f.status(th, f.group)
	statusExpect(t, ts, store.StatusNeedsReply, &in2, statusPtr(statusAt(12, 3, 9)))
	if ts.DismissedAt != nil || ts.DismissedBy != "" || ts.DismissNote != "" {
		t.Errorf("dismissal fields not cleared: %+v", ts)
	}
}

func TestDismissalOfDoneThreadNotClearedByOlderMessage(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	// Dismissed while done (no awaiting_since): the threshold is the dismissal time.
	if err := DismissThread(f.ctx, f.st, th, f.group, "key:1", ""); err != nil {
		t.Fatal(err)
	}
	// A message dated long before the dismissal shows up later.
	f.add(th, "ann@boat.example", statusMe, statusAt(9, 1, 10))
	f.recompute(th)
	if ts := f.status(th, f.group); ts.Status != store.StatusDismissed {
		t.Fatalf("older message cleared dismissal: %+v", ts)
	}
}

func TestUndoDismissalRecomputes(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	in := statusAt(11, 30, 10)
	f.add(th, "ann@boat.example", statusMe, in)
	f.recompute(th)
	if err := DismissThread(f.ctx, f.st, th, f.group, "admin", ""); err != nil {
		t.Fatal(err)
	}
	if err := UndoDismissal(f.ctx, f.st, th, f.group); err != nil {
		t.Fatalf("UndoDismissal: %v", err)
	}
	ts := f.status(th, f.group)
	statusExpect(t, ts, store.StatusNeedsReply, &in, statusPtr(statusAt(12, 1, 10)))
	if ts.DismissedAt != nil {
		t.Errorf("dismissed_at still set: %+v", ts)
	}
}

func TestDismissUnknownThread(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread() // in no group
	if err := DismissThread(f.ctx, f.st, th, f.group, "admin", ""); err == nil {
		t.Fatal("DismissThread on a thread outside the group succeeded")
	}
}

func TestRecomputeGroupStatusAfterDeadlineChange(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	in := statusAt(11, 30, 10)
	f.add(th, "ann@boat.example", statusMe, in)
	f.recompute(th)

	g, err := f.st.GetGroup(f.ctx, f.group)
	if err != nil {
		t.Fatal(err)
	}
	g.DeadlineBusinessDays = 3
	if err := f.st.UpdateGroup(f.ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := RecomputeGroupStatus(f.ctx, f.st, f.group); err != nil {
		t.Fatalf("RecomputeGroupStatus: %v", err)
	}
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 3, 10)))

	// Removing the member that wrote makes the thread done in that group.
	if err := f.st.RemoveMember(f.ctx, f.group, store.MemberDomain, "boat.example"); err != nil {
		t.Fatal(err)
	}
	if err := RecomputeGroupStatus(f.ctx, f.st, f.group); err != nil {
		t.Fatal(err)
	}
	statusExpect(t, f.status(th, f.group), store.StatusDone, nil, nil)
}

func TestRecomputeAllStatusAfterSettingsChange(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	in := statusAt(11, 30, 10)
	f.add(th, "ann@boat.example", statusMe, in)
	f.recompute(th)

	if err := f.st.AddHoliday(f.ctx, store.Holiday{Date: "2026-12-01"}); err != nil {
		t.Fatal(err)
	}
	if err := RecomputeAllStatus(f.ctx, f.st); err != nil {
		t.Fatalf("RecomputeAllStatus: %v", err)
	}
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 2, 10)))

	// Changing the time zone moves the deadline's wall clock with it.
	if err := f.st.SetTimeZone(f.ctx, "America/New_York"); err != nil {
		t.Fatal(err)
	}
	if err := RecomputeAllStatus(f.ctx, f.st); err != nil {
		t.Fatal(err)
	}
	ny, _ := time.LoadLocation("America/New_York")
	// 10:00 PT Monday is 13:00 ET; Tuesday is still a holiday.
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in,
		statusPtr(time.Date(2026, 12, 2, 13, 0, 0, 0, ny)))
}

func TestStatusCalendarHolidaysKeepDate(t *testing.T) {
	f := newStatusFixture(t)
	if err := f.st.AddHoliday(f.ctx, store.Holiday{Date: "2026-12-25"}); err != nil {
		t.Fatal(err)
	}
	cal, err := StatusCalendar(f.ctx, f.st)
	if err != nil {
		t.Fatal(err)
	}
	if cal.Location.String() != "America/Los_Angeles" || len(cal.Holidays) != 1 {
		t.Fatalf("calendar = %+v", cal)
	}
	if y, m, d := cal.Holidays[0].Date(); y != 2026 || m != 12 || d != 25 {
		t.Errorf("holiday = %v", cal.Holidays[0])
	}
}

func TestStatusOverdueComputedAtRead(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	f.add(th, "ann@boat.example", statusMe, statusAt(11, 30, 10))
	f.recompute(th)
	ts := f.status(th, f.group)
	cal, err := StatusCalendar(f.ctx, f.st)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		now     time.Time
		overdue bool
		days    int
	}{
		{statusAt(12, 1, 9), false, 0},
		{statusAt(12, 1, 11), true, 0},
		{statusAt(12, 2, 10), true, 1},
		{statusAt(12, 7, 11), true, 4}, // Wed, Thu, Fri, Mon
	} {
		overdue, days := StatusOverdue(cal, ts, c.now)
		if overdue != c.overdue || days != c.days {
			t.Errorf("at %v: overdue=%v days=%d, want %v %d", c.now, overdue, days, c.overdue, c.days)
		}
	}
	// Non-needs_reply statuses are never overdue.
	ts.Status = store.StatusDismissed
	if overdue, days := StatusOverdue(cal, ts, statusAt(12, 31, 0)); overdue || days != 0 {
		t.Errorf("dismissed overdue=%v days=%d", overdue, days)
	}
}
