package sync

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

type env struct {
	st    *store.Store
	acct  store.Account
	group store.Group
	fake  *fakeSource
	sy    *Syncer
	hook  [][]int64
}

func day(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }

// mailbox is a realistic thread set for a "Boat" group with members
// bob@shipyard.org and the domain client.com, starting 2026-09-01.
func mailbox() []fakeMsg {
	return []fakeMsg{
		// t6: member mail, but only before the start date.
		{id: "m6", thread: "t6", from: "bob@shipyard.org", to: "me@mine.com", subject: "Old quote",
			body: "Quote from last year.", labels: []string{"INBOX"}, date: day(2026, 8, 1, 9)},
		// t1: a reply chain. Your first message predates the start date and
		// is kept as context because the thread matches.
		{id: "m1a", thread: "t1", from: "Me <me@mine.com>", to: "Amy <amy@client.com>", subject: "Hull specs",
			body: "Could you send the hull specs?", labels: []string{"SENT"}, date: day(2026, 8, 20, 10)},
		{id: "m1b", thread: "t1", from: "Amy <amy@client.com>", to: "me@mine.com", subject: "Re: Hull specs",
			body:   "Here are the specs.\n\nOn Thu, Aug 20, 2026 at 10:00 AM Me <me@mine.com> wrote:\n> Could you send the hull specs?\n",
			labels: []string{"INBOX", "UNREAD"}, date: day(2026, 9, 2, 9), attachment: "specs.pdf", attachmentSize: 12345},
		{id: "m1c", thread: "t1", from: "me@mine.com", to: "Amy <amy@client.com>", subject: "Re: Hull specs",
			body: "Thanks!", labels: []string{"SENT"}, date: day(2026, 9, 3, 11)},
		// t2: you wrote to an outsider with a member only on Cc.
		{id: "m2", thread: "t2", from: "me@mine.com", to: "dan@other.com", cc: "Bob <bob@shipyard.org>",
			subject: "Mooring", body: "Dan, Bob is cc'd.", labels: []string{"SENT"}, date: day(2026, 9, 5, 8)},
		// t3: a subdomain of a member domain, automated.
		{id: "m3", thread: "t3", from: "alerts@mail.client.com", to: "me@mine.com", subject: "Invoice",
			body: "Your invoice.", labels: []string{"INBOX"}, date: day(2026, 9, 6, 7),
			listUnsub: "<mailto:unsub@mail.client.com>", autoSub: "auto-generated"},
		// t4: the bare "client.com" term also hits notclient.com; it must
		// be dropped by local matching.
		{id: "m4", thread: "t4", from: "eve@notclient.com", to: "me@mine.com", subject: "Spam",
			body: "Not a member.", labels: []string{"INBOX"}, date: day(2026, 9, 7, 7)},
		// t5: unrelated.
		{id: "m5", thread: "t5", from: "stranger@else.com", to: "me@mine.com", subject: "Hello",
			body: "Hi.", labels: []string{"INBOX"}, date: day(2026, 9, 8, 7)},
		// t7: only an unsent draft to a member.
		{id: "m7", thread: "t7", from: "me@mine.com", to: "bob@shipyard.org", subject: "Draft",
			body: "Unsent.", labels: []string{"DRAFT"}, date: day(2026, 9, 9, 7)},
	}
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	key := make([]byte, store.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mb.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetTimeZone(ctx, "UTC"); err != nil {
		t.Fatal(err)
	}
	acct, err := st.CreateAccount(ctx, "me@mine.com")
	if err != nil {
		t.Fatal(err)
	}
	g, err := st.CreateGroup(ctx, store.Group{Name: "Boat", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		k store.MemberKind
		v string
	}{{store.MemberAddress, "bob@shipyard.org"}, {store.MemberDomain, "client.com"}} {
		if _, err := st.AddMember(ctx, g.ID, m.k, m.v); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{st: st, acct: acct, group: g, fake: newFake(mailbox()...)}
	e.sy = New(st, func(context.Context, store.Account) (mailsrc.Source, error) { return e.fake, nil })
	e.sy.Logf = t.Logf
	e.sy.OnThreadsChanged = func(_ context.Context, ids []int64) error {
		e.hook = append(e.hook, ids)
		return nil
	}
	return e
}

func (e *env) thread(t *testing.T, gmailID string) (store.Thread, bool) {
	t.Helper()
	th, err := e.st.GetThreadBySourceID(context.Background(), e.acct.ID, gmailID)
	if errors.Is(err, store.ErrNotFound) {
		return th, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return th, true
}

func (e *env) messages(t *testing.T, gmailThreadID string) []store.Message {
	t.Helper()
	th, ok := e.thread(t, gmailThreadID)
	if !ok {
		t.Fatalf("thread %s not stored", gmailThreadID)
	}
	msgs, err := e.st.ListThreadMessages(context.Background(), th.ID)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func (e *env) threadIDs(t *testing.T, gmailIDs ...string) []int64 {
	var out []int64
	for _, g := range gmailIDs {
		th, ok := e.thread(t, g)
		if !ok {
			t.Fatalf("thread %s not stored", g)
		}
		out = append(out, th.ID)
	}
	slices.Sort(out)
	return out
}

func sorted(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

func TestBackfillStoresMatchingThreads(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	res, err := e.sy.Backfill(ctx, e.acct, e.group)
	if err != nil {
		t.Fatal(err)
	}

	// One search covers every member and starts at the group's start date.
	if len(e.fake.searches) != 1 {
		t.Fatalf("queries = %q", e.fake.queries)
	}
	q := e.fake.searches[0]
	if !slices.Equal(q.Addresses, []string{"bob@shipyard.org"}) || !slices.Equal(q.Domains, []string{"client.com"}) ||
		q.Since.Unix() != 1788220800 {
		t.Errorf("query = %+v", q)
	}

	// t1 (reply chain), t2 (member on Cc only) and t3 (subdomain) match.
	want := e.threadIDs(t, "t1", "t2", "t3")
	if got := sorted(res.ThreadIDs); !slices.Equal(got, want) {
		t.Fatalf("ThreadIDs = %v, want %v", got, want)
	}
	for _, g := range []string{"t4", "t5", "t6", "t7"} {
		if _, ok := e.thread(t, g); ok {
			t.Errorf("thread %s must not be stored", g)
		}
	}
	if e.fake.fullCalls["m4"] != 0 || e.fake.fullCalls["m7"] != 0 {
		t.Errorf("non-matching threads were fetched in full: %v", e.fake.fullCalls)
	}
	if res.MessagesFetched != 5 || res.ThreadsSearched != 5 {
		t.Errorf("fetched %d messages from %d searched threads, want 5 from 5 (t1,t2,t3,t4,t7)",
			res.MessagesFetched, res.ThreadsSearched)
	}

	// The whole thread is stored, including your earlier message.
	t1 := e.messages(t, "t1")
	if len(t1) != 3 || t1[0].SourceID != "m1a" || !t1[0].FromMe || t1[1].FromMe || !t1[0].HasLabel("SENT") {
		t.Fatalf("t1 messages = %+v", t1)
	}
	m1b := t1[1]
	if m1b.BodyText != "Here are the specs." {
		t.Errorf("m1b body not trimmed: %q", m1b.BodyText)
	}
	if m1b.From != "Amy <amy@client.com>" || m1b.To != "me@mine.com" || m1b.Subject != "Re: Hull specs" ||
		m1b.MessageIDHeader != "<m1b@fake>" || !m1b.InternalDate.Equal(day(2026, 9, 2, 9)) {
		t.Errorf("m1b headers = %+v", m1b)
	}
	if len(m1b.Attachments) != 1 || m1b.Attachments[0] != (store.Attachment{Name: "specs.pdf",
		MIMEType: "application/pdf", Size: 12345}) {
		t.Errorf("m1b attachments = %+v", m1b.Attachments)
	}
	if !slices.Equal(m1b.Labels, []string{"INBOX", "UNREAD"}) {
		t.Errorf("m1b labels = %v", m1b.Labels)
	}
	if m2 := e.messages(t, "t2")[0]; m2.Cc != "Bob <bob@shipyard.org>" {
		t.Errorf("m2 Cc = %q", m2.Cc)
	}
	if m3 := e.messages(t, "t3")[0]; m3.ListUnsubscribe == "" || m3.AutoSubmitted != "auto-generated" {
		t.Errorf("m3 automation headers = %q / %q", m3.ListUnsubscribe, m3.AutoSubmitted)
	}

	// Each thread is associated with the group, so group-scoped queries find it.
	for _, id := range want {
		gids, err := e.st.ThreadGroupIDs(ctx, id)
		if err != nil || !slices.Equal(gids, []int64{e.group.ID}) {
			t.Errorf("thread %d groups = %v, %v", id, gids, err)
		}
	}
	hits, err := e.st.Search(ctx, "specs", store.GroupScope(e.group.ID), 10)
	if err != nil || len(hits) == 0 {
		t.Errorf("group-scoped search for specs: %v, %v", hits, err)
	}

	// The cursor was recorded, progress is complete, and the hook saw
	// the matched threads.
	ss, err := e.st.GetSyncState(ctx, e.acct.ID)
	if err != nil || ss.Cursor != "4242" {
		t.Errorf("sync state = %+v, %v", ss, err)
	}
	p, err := e.st.GetBackfillProgress(ctx, e.acct.ID, e.group.ID)
	if err != nil || !p.Completed() || p.StartDate != "2026-09-01" || p.ThreadsDone != 5 {
		t.Errorf("progress = %+v, %v", p, err)
	}
	if len(e.hook) != 1 || !slices.Equal(sorted(e.hook[0]), want) {
		t.Errorf("hook calls = %v", e.hook)
	}
}

func TestBackfillIsIdempotent(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	full := len(e.fake.fullCalls)

	// Same start date and members: nothing is searched or fetched.
	res, err := e.sy.Backfill(ctx, e.acct, e.group)
	if err != nil || !res.Skipped {
		t.Fatalf("second run: %+v, %v; want skipped", res, err)
	}
	if len(e.fake.queries) != 1 || len(e.fake.fullCalls) != full || e.fake.profileCalls != 1 {
		t.Fatalf("second run touched Gmail: queries %d, full %v, profile %d",
			len(e.fake.queries), e.fake.fullCalls, e.fake.profileCalls)
	}

	// A later start date is already covered.
	later := e.group
	later.StartDate = "2026-09-04"
	if res, err := e.sy.Backfill(ctx, e.acct, later); err != nil || !res.Skipped {
		t.Fatalf("later start: %+v, %v; want skipped", res, err)
	}

	// Moving the start date earlier runs again: only t6 is new, nothing is
	// duplicated, and stored labels are refreshed.
	e.fake.msgs[2].labels = []string{"INBOX"} // m1b was read
	earlier := e.group
	earlier.StartDate = "2026-07-01"
	if err := e.st.UpdateGroup(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	res, err = e.sy.Backfill(ctx, e.acct, earlier)
	if err != nil || res.Skipped {
		t.Fatalf("earlier start: %+v, %v", res, err)
	}
	if res.MessagesFetched != 1 || e.fake.fullCalls["m6"] != 1 {
		t.Fatalf("earlier start fetched %d messages (%v), want just m6", res.MessagesFetched, e.fake.fullCalls)
	}
	for id, n := range e.fake.fullCalls {
		if n != 1 {
			t.Errorf("message %s fetched %d times", id, n)
		}
	}
	if got := sorted(res.ThreadIDs); !slices.Equal(got, e.threadIDs(t, "t1", "t2", "t3", "t6")) {
		t.Errorf("ThreadIDs = %v", got)
	}
	t1 := e.messages(t, "t1")
	if len(t1) != 3 {
		t.Fatalf("t1 has %d messages after rerun, want 3", len(t1))
	}
	if !slices.Equal(t1[1].Labels, []string{"INBOX"}) {
		t.Errorf("m1b labels not refreshed: %v", t1[1].Labels)
	}

	// New members also trigger a run.
	if _, err := e.st.AddMember(ctx, e.group.ID, store.MemberAddress, "dan@other.com"); err != nil {
		t.Fatal(err)
	}
	if res, err := e.sy.Backfill(ctx, e.acct, earlier); err != nil || res.Skipped {
		t.Fatalf("after adding a member: %+v, %v; want a run", res, err)
	}
}

func TestBackfillResumesAfterFailure(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	// Threads come newest first, so t1 (oldest matching) is reached last.
	e.fake.failFull["m1c"] = errors.New("network down")
	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("first run err = %v", err)
	}
	p, err := e.st.GetBackfillProgress(ctx, e.acct.ID, e.group.ID)
	if err != nil || p.Completed() {
		t.Fatalf("progress after failure = %+v, %v; want in progress", p, err)
	}
	if _, err := e.st.GetSyncState(ctx, e.acct.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cursor recorded by a failed backfill: %v", err)
	}
	if len(e.hook) != 0 {
		t.Fatalf("hook called on failure: %v", e.hook)
	}

	res, err := e.sy.Backfill(ctx, e.acct, e.group)
	if err != nil || res.Skipped {
		t.Fatalf("second run: %+v, %v", res, err)
	}
	// Finished threads are not loaded again; t1 is retried.
	for _, tid := range []string{"t2", "t3", "t4", "t7"} {
		if n := e.fake.metaCalls[tid]; n != 1 {
			t.Errorf("thread %s loaded %d times, want 1", tid, n)
		}
	}
	if e.fake.metaCalls["t1"] != 2 || e.fake.fullCalls["m1a"] != 1 || e.fake.fullCalls["m1b"] != 1 ||
		e.fake.fullCalls["m1c"] != 2 {
		t.Errorf("t1 retry: meta %d, full %v", e.fake.metaCalls["t1"], e.fake.fullCalls)
	}
	if len(e.messages(t, "t1")) != 3 {
		t.Error("t1 incomplete after resume")
	}
	want := e.threadIDs(t, "t1", "t2", "t3")
	if got := sorted(res.ThreadIDs); !slices.Equal(got, want) {
		t.Errorf("ThreadIDs after resume = %v, want %v (including threads done before)", got, want)
	}
	if ss, err := e.st.GetSyncState(ctx, e.acct.ID); err != nil || ss.Cursor != "4242" {
		t.Errorf("sync state = %+v, %v", ss, err)
	}
	if p, _ := e.st.GetBackfillProgress(ctx, e.acct.ID, e.group.ID); !p.Completed() {
		t.Error("progress not completed after resume")
	}
}

func TestBackfillKeepsExistingCursor(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	if err := e.st.SetSyncCursor(ctx, e.acct.ID, "9999"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	if e.fake.profileCalls != 0 {
		t.Errorf("Profile called %d times with a cursor already stored", e.fake.profileCalls)
	}
	if ss, _ := e.st.GetSyncState(ctx, e.acct.ID); ss.Cursor != "9999" {
		t.Errorf("cursor overwritten: %q", ss.Cursor)
	}
}

func TestBackfillGroupWithoutMembersSearchesNothing(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	empty, err := e.st.CreateGroup(ctx, store.Group{Name: "Empty", StartDate: "2026-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.sy.Backfill(ctx, e.acct, empty)
	if err != nil || len(res.ThreadIDs) != 0 || len(e.fake.queries) != 0 {
		t.Fatalf("res %+v, err %v, queries %q", res, err, e.fake.queries)
	}
}

func TestBackfillAccountCoversAllGroups(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	other, err := e.st.CreateGroup(ctx, store.Group{Name: "Strangers", StartDate: "2026-09-01"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AddMember(ctx, other.ID, store.MemberAddress, "stranger@else.com"); err != nil {
		t.Fatal(err)
	}
	ids, err := e.sy.BackfillAccount(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if got := sorted(ids); !slices.Equal(got, e.threadIDs(t, "t1", "t2", "t3", "t5")) {
		t.Fatalf("ids = %v", got)
	}
	t5, _ := e.thread(t, "t5")
	if gids, _ := e.st.ThreadGroupIDs(ctx, t5.ID); !slices.Equal(gids, []int64{other.ID}) {
		t.Errorf("t5 groups = %v", gids)
	}
}

func TestAddressList(t *testing.T) {
	cases := map[string][]string{
		"":                                  nil,
		"a@x.com":                           {"a@x.com"},
		`"Doe, Jane" <jane@x.com>, b@y.com`: {"jane@x.com", "b@y.com"},
		"broken <a@x.com, also@y.com":       {"broken <a@x.com", "also@y.com"},
		"Undisclosed recipients:;":          {},
	}
	for in, want := range cases {
		got := AddressList(in)
		if len(got) != len(want) || (len(want) > 0 && !slices.Equal(got, want)) {
			t.Errorf("AddressList(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBackfillSkipsMessagesWithoutThreadID: until header threading lands
// (issues 0032, 0033), a source message without a thread ID can't be stored;
// the backfill skips it and still stores the rest.
func TestBackfillSkipsMessagesWithoutThreadID(t *testing.T) {
	e := setup(t)
	e.fake.msgs = append(e.fake.msgs, fakeMsg{id: "m-loose", from: "bob@shipyard.org", to: "me@mine.com",
		subject: "No thread", body: "Hi.", labels: []string{"INBOX"}, date: day(2026, 9, 12, 9)})
	res, err := e.sy.Backfill(context.Background(), e.acct, e.group)
	if err != nil {
		t.Fatal(err)
	}
	if e.stored(t, "m-loose") || e.fake.fullCalls["m-loose"] != 0 {
		t.Error("message without a thread ID was stored or fetched")
	}
	if got, want := sorted(res.ThreadIDs), e.threadIDs(t, "t1", "t2", "t3"); !slices.Equal(got, want) {
		t.Errorf("ThreadIDs = %v, want %v", got, want)
	}
}
