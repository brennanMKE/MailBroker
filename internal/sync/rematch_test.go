package sync

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// backfilled runs the initial Boat backfill (t1, t2, t3 stored) and clears
// the fake's call log.
func backfilled(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	if _, err := e.sy.Backfill(context.Background(), e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	e.fake.queries = nil
	return e
}

func (e *env) edit(t *testing.T, ed store.GroupEdit) {
	t.Helper()
	ed.GroupID = e.group.ID
	if _, err := e.st.EditGroup(context.Background(), ed); err != nil {
		t.Fatal(err)
	}
	g, err := e.st.GetGroup(context.Background(), e.group.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.group = g
}

func (e *env) process(t *testing.T) RematchResult {
	t.Helper()
	ctx := context.Background()
	res, err := e.sy.ProcessGroupChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("results = %+v, want one", res)
	}
	if left, err := e.st.PendingGroupChanges(ctx); err != nil || len(left) != 0 {
		t.Fatalf("queue after processing = %+v, %v", left, err)
	}
	return res[0]
}

func (e *env) groupThreads(t *testing.T, groupID int64) []int64 {
	t.Helper()
	ids, err := e.st.GroupThreadIDs(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// assertBackfillSkipped checks that 0013's progress was advanced, so the
// regular Backfill does not search again.
func (e *env) assertBackfillSkipped(t *testing.T) {
	t.Helper()
	before := len(e.fake.queries)
	res, err := e.sy.Backfill(context.Background(), e.acct, e.group)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || len(e.fake.queries) != before {
		t.Errorf("Backfill after re-match was not skipped: %+v, queries %q", res, e.fake.queries[before:])
	}
}

func TestEditGroupQueuesEffectiveChanges(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	changes, err := e.st.EditGroup(ctx, store.GroupEdit{
		GroupID:   e.group.ID,
		StartDate: "2026-08-01",
		Add: []store.Member{
			{Kind: store.MemberAddress, Value: "Bob@Shipyard.org"}, // already a member
			{Kind: store.MemberAddress, Value: " Stranger@Else.com "},
		},
		Remove: []store.Member{
			{Kind: store.MemberDomain, Value: "@client.com"},
			{Kind: store.MemberDomain, Value: "absent.com"}, // not a member
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := e.st.PendingGroupChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 3 || len(pending) != 3 {
		t.Fatalf("changes = %+v, pending = %+v", changes, pending)
	}
	want := []store.GroupChange{
		{Kind: store.GroupMemberAdded, MemberKind: store.MemberAddress, Value: "stranger@else.com"},
		{Kind: store.GroupMemberRemoved, MemberKind: store.MemberDomain, Value: "client.com"},
		{Kind: store.GroupStartDateChanged, OldStartDate: "2026-09-01", NewStartDate: "2026-08-01"},
	}
	for i, w := range want {
		p := pending[i]
		if p.ID != changes[i].ID || p.GroupID != e.group.ID || p.Kind != w.Kind || p.MemberKind != w.MemberKind ||
			p.Value != w.Value || p.OldStartDate != w.OldStartDate || p.NewStartDate != w.NewStartDate {
			t.Errorf("pending[%d] = %+v, want %+v", i, p, w)
		}
	}
	members, _ := e.st.ListMembers(ctx, e.group.ID)
	if len(members) != 2 || members[0].Value != "bob@shipyard.org" || members[1].Value != "stranger@else.com" {
		t.Errorf("members = %+v", members)
	}

	// A bad edit changes nothing.
	if _, err := e.st.EditGroup(ctx, store.GroupEdit{GroupID: e.group.ID,
		Add:    []store.Member{{Kind: store.MemberAddress, Value: "carol@x.com"}},
		Remove: []store.Member{{Kind: store.MemberAddress, Value: "not-an-address"}}}); err == nil {
		t.Fatal("EditGroup with an invalid member succeeded")
	}
	if p, _ := e.st.PendingGroupChanges(ctx); len(p) != 3 {
		t.Errorf("invalid edit queued changes: %+v", p)
	}

	if _, err := e.st.RecordGroupChange(ctx, store.GroupChange{GroupID: e.group.ID, Kind: "bogus"}); err == nil {
		t.Error("RecordGroupChange accepted an unknown kind")
	}
	if err := e.st.DeleteGroupChanges(ctx, []int64{changes[0].ID, changes[1].ID}); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.st.PendingGroupChanges(ctx); len(p) != 1 || p[0].ID != changes[2].ID {
		t.Errorf("after delete pending = %+v", p)
	}
	// Changes go with their group.
	if err := e.st.DeleteGroup(ctx, e.group.ID); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.st.PendingGroupChanges(ctx); len(p) != 0 {
		t.Errorf("changes of a deleted group remain: %+v", p)
	}
}

func TestRematchAddedMemberBackfillsOnlyNewMember(t *testing.T) {
	ctx := context.Background()
	e := backfilled(t)
	metaBefore := e.fake.metaCalls["t1"]
	e.edit(t, store.GroupEdit{Add: []store.Member{{Kind: store.MemberAddress, Value: "stranger@else.com"}}})
	res := e.process(t)

	if len(res.Added) != 1 || res.Added[0].Value != "stranger@else.com" || len(res.Removed) != 0 || res.FullBackfill {
		t.Fatalf("result = %+v", res)
	}
	if len(e.fake.queries) != 1 {
		t.Fatalf("queries = %q, want one", e.fake.queries)
	}
	q := e.fake.queries[0]
	if !strings.Contains(q, "stranger@else.com") || strings.Contains(q, "bob@shipyard.org") ||
		strings.Contains(q, "client.com") {
		t.Errorf("query %q is not scoped to the new member", q)
	}
	t5 := e.threadIDs(t, "t5")
	if !slices.Equal(res.Backfilled, t5) {
		t.Errorf("Backfilled = %v, want %v", res.Backfilled, t5)
	}
	if got, want := e.groupThreads(t, e.group.ID), e.threadIDs(t, "t1", "t2", "t3", "t5"); !slices.Equal(got, want) {
		t.Errorf("group threads = %v, want %v", got, want)
	}
	if e.fake.metaCalls["t1"] != metaBefore {
		t.Error("an already stored thread was fetched again")
	}
	// Status was computed for the new thread: a stranger wrote to you.
	ts, err := e.st.GetThreadStatus(ctx, t5[0], e.group.ID)
	if err != nil || ts.Status != store.StatusNeedsReply || ts.DueAt == nil {
		t.Errorf("t5 status = %+v, %v; want needs_reply with due_at", ts, err)
	}
	e.assertBackfillSkipped(t)
}

func TestRematchRemovedMemberDropsAndPurges(t *testing.T) {
	ctx := context.Background()
	e := backfilled(t)
	// A second group that also holds t3 (via the subdomain sender).
	other, err := e.st.CreateGroup(ctx, store.Group{Name: "Billing", StartDate: "2026-09-01"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AddMember(ctx, other.ID, store.MemberAddress, "alerts@mail.client.com"); err != nil {
		t.Fatal(err)
	}
	t1, t2, t3 := e.threadIDs(t, "t1")[0], e.threadIDs(t, "t2")[0], e.threadIDs(t, "t3")[0]
	if err := e.st.AddThreadToGroup(ctx, t3, other.ID); err != nil {
		t.Fatal(err)
	}
	// A wrong status, to show the group's status is recomputed.
	if err := e.st.SetThreadStatus(ctx, store.ThreadStatus{ThreadID: t1, GroupID: e.group.ID,
		Status: store.StatusNeedsReply}); err != nil {
		t.Fatal(err)
	}

	// Removing the domain drops t1 (Amy) and t3 (subdomain); t2 (Bob on
	// Cc) stays.
	e.edit(t, store.GroupEdit{Remove: []store.Member{{Kind: store.MemberDomain, Value: "client.com"}}})
	res := e.process(t)

	if len(e.fake.queries) != 0 {
		t.Errorf("removing a member searched Gmail: %q", e.fake.queries)
	}
	if got := sorted(res.ThreadsDissociated); !slices.Equal(got, sorted([]int64{t1, t3})) {
		t.Errorf("dissociated = %v, want %v", got, []int64{t1, t3})
	}
	if res.ThreadsPurged != 1 {
		t.Errorf("purged = %d, want 1 (t1)", res.ThreadsPurged)
	}
	if got := e.groupThreads(t, e.group.ID); !slices.Equal(got, []int64{t2}) {
		t.Errorf("group threads = %v, want [%d]", got, t2)
	}
	// t1 matched no group and is gone with its messages; t3 is still in
	// the other group.
	if _, ok := e.thread(t, "t1"); ok {
		t.Error("orphaned thread t1 was not purged")
	}
	if ok, _ := e.st.HasMessage(ctx, e.acct.ID, "m1b"); ok {
		t.Error("orphaned message m1b was not purged")
	}
	if got := e.groupThreads(t, other.ID); !slices.Equal(got, []int64{t3}) {
		t.Errorf("other group threads = %v, want [%d]", got, t3)
	}
	if hits, err := e.st.Search(ctx, "specs", store.Scope{All: true}, 10); err != nil || len(hits) != 0 {
		t.Errorf("search still finds purged mail: %+v, %v", hits, err)
	}
	// t2's status was recomputed: you wrote to Dan with Bob on Cc.
	ts, err := e.st.GetThreadStatus(ctx, t2, e.group.ID)
	if err != nil || ts.Status != store.StatusWaitingOnThem {
		t.Errorf("t2 status = %+v, %v; want waiting_on_them", ts, err)
	}
	e.assertBackfillSkipped(t)
}

func TestRematchStartDateEarlierBackfillsGap(t *testing.T) {
	e := backfilled(t)
	metaBefore := e.fake.metaCalls["t1"]
	e.edit(t, store.GroupEdit{StartDate: "2026-07-15"})
	res := e.process(t)

	if res.OldStartDate != "2026-09-01" || res.StartDate != "2026-07-15" || res.FullBackfill {
		t.Fatalf("result = %+v", res)
	}
	if len(e.fake.queries) != 1 {
		t.Fatalf("queries = %q, want one", e.fake.queries)
	}
	q := e.fake.queries[0]
	after := strconv.FormatInt(day(2026, 7, 15, 0).Unix(), 10)
	if !strings.Contains(q, "bob@shipyard.org") || !strings.Contains(q, "client.com") ||
		!strings.Contains(q, " after:"+after) {
		t.Errorf("gap query %q should cover every member from 2026-07-15", q)
	}
	// t6 (Bob, August) is now inside the window.
	t6 := e.threadIDs(t, "t6")
	if !slices.Equal(res.Backfilled, t6) {
		t.Errorf("Backfilled = %v, want %v", res.Backfilled, t6)
	}
	if got, want := e.groupThreads(t, e.group.ID), e.threadIDs(t, "t1", "t2", "t3", "t6"); !slices.Equal(got, want) {
		t.Errorf("group threads = %v, want %v", got, want)
	}
	if e.fake.metaCalls["t1"] != metaBefore {
		t.Error("an already stored thread was fetched again")
	}
	e.assertBackfillSkipped(t)
}

func TestRematchStartDateLaterDropsOlderThreads(t *testing.T) {
	ctx := context.Background()
	e := backfilled(t)
	t2, t3 := e.threadIDs(t, "t2")[0], e.threadIDs(t, "t3")[0]
	// t1's member messages are from 2 and 3 September.
	e.edit(t, store.GroupEdit{StartDate: "2026-09-04"})
	res := e.process(t)

	if len(e.fake.queries) != 0 {
		t.Errorf("a later start date searched Gmail: %q", e.fake.queries)
	}
	if len(res.ThreadsDissociated) != 1 || res.ThreadsPurged != 1 {
		t.Errorf("result = %+v, want t1 dropped and purged", res)
	}
	if _, ok := e.thread(t, "t1"); ok {
		t.Error("t1 is still stored")
	}
	if got, want := e.groupThreads(t, e.group.ID), sorted([]int64{t2, t3}); !slices.Equal(got, want) {
		t.Errorf("group threads = %v, want %v", got, want)
	}
	if _, err := e.st.GetThreadStatus(ctx, t2, e.group.ID); err != nil {
		t.Errorf("t2 status row: %v", err)
	}
	// The progress still covers the group (an earlier start date).
	e.assertBackfillSkipped(t)
}

func TestRematchAddedMemberAssociatesStoredThreads(t *testing.T) {
	ctx := context.Background()
	e := backfilled(t)
	// A second group, fully backfilled while it had no members.
	g, err := e.st.CreateGroup(ctx, store.Group{Name: "Mooring", StartDate: "2026-09-01"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.StartBackfill(ctx, e.acct.ID, g.ID, g.StartDate, membersKey(nil)); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CompleteBackfill(ctx, e.acct.ID, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.EditGroup(ctx, store.GroupEdit{GroupID: g.ID,
		Add: []store.Member{{Kind: store.MemberAddress, Value: "dan@other.com"}}}); err != nil {
		t.Fatal(err)
	}
	metaBefore := e.fake.metaCalls["t2"]
	res := e.process(t)

	// t2 (to Dan) was already stored for Boat: it is associated locally and
	// the scoped search skips it.
	t2 := e.threadIDs(t, "t2")
	if !slices.Equal(res.ThreadsAssociated, t2) || len(res.Backfilled) != 0 {
		t.Errorf("result = %+v, want t2 associated locally", res)
	}
	if len(e.fake.queries) != 1 || !strings.Contains(e.fake.queries[0], "dan@other.com") ||
		strings.Contains(e.fake.queries[0], "bob@shipyard.org") {
		t.Errorf("queries = %q", e.fake.queries)
	}
	if e.fake.metaCalls["t2"] != metaBefore {
		t.Error("t2 was fetched again")
	}
	if got := e.groupThreads(t, g.ID); !slices.Equal(got, t2) {
		t.Errorf("Mooring threads = %v, want %v", got, t2)
	}
	ts, err := e.st.GetThreadStatus(ctx, t2[0], g.ID)
	if err != nil || ts.Status != store.StatusWaitingOnThem {
		t.Errorf("t2 status in Mooring = %+v, %v; want waiting_on_them", ts, err)
	}
	p, err := e.st.GetBackfillProgress(ctx, e.acct.ID, g.ID)
	if err != nil || !p.Completed() {
		t.Fatalf("progress = %+v, %v", p, err)
	}
	members, _ := e.st.ListMembers(ctx, g.ID)
	if p.MembersKey != membersKey(members) {
		t.Error("progress does not cover the new member set")
	}
}

func TestRematchFallsBackToFullBackfill(t *testing.T) {
	// The group was never backfilled: adding a member runs the regular
	// backfill over every member.
	e := setup(t)
	e.edit(t, store.GroupEdit{Add: []store.Member{{Kind: store.MemberAddress, Value: "stranger@else.com"}}})
	res := e.process(t)
	if !res.FullBackfill {
		t.Fatalf("result = %+v, want a full backfill", res)
	}
	if len(e.fake.queries) != 1 || !strings.Contains(e.fake.queries[0], "bob@shipyard.org") ||
		!strings.Contains(e.fake.queries[0], "stranger@else.com") {
		t.Errorf("queries = %q", e.fake.queries)
	}
	if got, want := sorted(res.Backfilled), e.threadIDs(t, "t1", "t2", "t3", "t5"); !slices.Equal(got, want) {
		t.Errorf("Backfilled = %v, want %v", got, want)
	}
}

func TestRematchNetNoChange(t *testing.T) {
	e := backfilled(t)
	e.edit(t, store.GroupEdit{Add: []store.Member{{Kind: store.MemberAddress, Value: "stranger@else.com"}}})
	e.edit(t, store.GroupEdit{Remove: []store.Member{{Kind: store.MemberAddress, Value: "stranger@else.com"}}})
	res := e.process(t)
	if len(res.Added) != 0 || len(res.Removed) != 0 || len(e.fake.queries) != 0 ||
		len(res.ThreadsDissociated) != 0 || len(res.Backfilled) != 0 {
		t.Errorf("add then remove did work: %+v, queries %q", res, e.fake.queries)
	}
	if got := e.groupThreads(t, e.group.ID); len(got) != 3 {
		t.Errorf("group threads = %v", got)
	}
}

func TestMembersBefore(t *testing.T) {
	a := func(v string) store.Member { return store.Member{Kind: store.MemberAddress, Value: v} }
	cur := []store.Member{a("x@a.com"), a("new@a.com")}
	changes := []store.GroupChange{
		{Kind: store.GroupMemberRemoved, MemberKind: store.MemberAddress, Value: "gone@a.com"},
		{Kind: store.GroupMemberAdded, MemberKind: store.MemberAddress, Value: "new@a.com"},
		{Kind: store.GroupStartDateChanged, OldStartDate: "2026-01-01", NewStartDate: "2026-02-01"},
	}
	old := membersBefore(cur, changes)
	if membersKey(old) != membersKey([]store.Member{a("x@a.com"), a("gone@a.com")}) {
		t.Errorf("membersBefore = %+v", old)
	}
	if d := memberDiff(cur, old); len(d) != 1 || d[0].Value != "new@a.com" {
		t.Errorf("added = %+v", d)
	}
	if d := memberDiff(old, cur); len(d) != 1 || d[0].Value != "gone@a.com" {
		t.Errorf("removed = %+v", d)
	}
}
