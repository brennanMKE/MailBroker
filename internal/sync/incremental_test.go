package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// histStep is one scripted answer to History.
type histStep struct {
	changes *gmailsrc.HistoryChanges
	newID   uint64
	err     error
}

// histFake adds a scripted History to the fake mailbox. Each History call
// takes the next step; with no steps left it reports no changes.
type histFake struct {
	*fakeGmail
	steps  []histStep
	starts []uint64 // start IDs History was called with
}

func (f *histFake) History(ctx context.Context, start uint64) (*gmailsrc.HistoryChanges, uint64, error) {
	f.starts = append(f.starts, start)
	if len(f.steps) == 0 {
		return &gmailsrc.HistoryChanges{}, start, nil
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.changes, s.newID, nil
}

// incSetup is setup plus a completed backfill (history ID 4242) and a
// History-capable fake.
func incSetup(t *testing.T) (*env, *histFake) {
	t.Helper()
	e := setup(t)
	hf := &histFake{fakeGmail: e.fake}
	e.sy.Client = func(context.Context, store.Account) (gmailsrc.Client, error) { return hf, nil }
	if _, err := e.sy.Backfill(context.Background(), e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	e.hook = nil
	return e, hf
}

func (e *env) historyID(t *testing.T) string {
	t.Helper()
	s, err := e.st.GetSyncState(context.Background(), e.acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s.HistoryID
}

func (e *env) stored(t *testing.T, gmailID string) bool {
	t.Helper()
	ok, err := e.st.HasMessage(context.Background(), e.acct.ID, gmailID)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func (f *histFake) setLabels(id string, labels ...string) {
	for i := range f.msgs {
		if f.msgs[i].id == id {
			f.msgs[i].labels = labels
		}
	}
}

func (f *histFake) remove(id string) {
	f.msgs = slices.DeleteFunc(f.msgs, func(m fakeMsg) bool { return m.id == id })
}

func TestIncrementalAppliesHistory(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	if got := e.historyID(t); got != "4242" {
		t.Fatalf("history ID after backfill = %q", got)
	}

	hf.msgs = append(hf.msgs,
		// t8: a new thread. Its first message (an outsider) does not match,
		// the member's reply does; the whole thread is stored.
		fakeMsg{id: "m8a", thread: "t8", from: "dan@other.com", to: "me@mine.com", subject: "Dock",
			body: "Dock question.", labels: []string{"INBOX"}, date: day(2026, 10, 1, 9)},
		fakeMsg{id: "m8b", thread: "t8", from: "Amy <amy@client.com>", to: "me@mine.com", subject: "Re: Dock",
			body: "Answering Dan.", labels: []string{"INBOX", "UNREAD"}, date: day(2026, 10, 1, 10)},
		// An outsider's message in the already-stored thread t1.
		fakeMsg{id: "m9", thread: "t1", from: "dan@other.com", to: "me@mine.com", subject: "Re: Hull specs",
			body: "Me too.", labels: []string{"INBOX"}, date: day(2026, 10, 2, 9)},
		// Unrelated mail: not stored.
		fakeMsg{id: "m10", thread: "t10", from: "stranger@else.com", to: "me@mine.com", subject: "Hi",
			body: "Hi.", labels: []string{"INBOX"}, date: day(2026, 10, 3, 9)},
		// A look-alike domain: not stored.
		fakeMsg{id: "m11", thread: "t11", from: "eve@notclient.com", to: "me@mine.com", subject: "Spam",
			body: "No.", labels: []string{"INBOX"}, date: day(2026, 10, 3, 10)},
	)
	hf.setLabels("m1b", "INBOX")           // read
	hf.setLabels("m5", "INBOX", "STARRED") // label change on unstored mail
	hf.remove("m3")
	hf.steps = []histStep{{newID: 5000, changes: &gmailsrc.HistoryChanges{
		Added:         []string{"m8b", "m9", "m10", "m11", "gone"},
		Deleted:       []string{"m3", "m4"},
		LabelsChanged: []string{"m1b", "m5"},
	}}}

	res, err := e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if res.FullResync || res.HistoryID != 5000 {
		t.Fatalf("res = %+v", res)
	}
	if hf.starts[0] != 4242 {
		t.Errorf("History started at %d, want 4242", hf.starts[0])
	}
	if got := e.historyID(t); got != "5000" {
		t.Errorf("stored history ID = %q, want 5000", got)
	}

	// messagesAdded
	t8 := e.messages(t, "t8")
	if len(t8) != 2 || t8[0].GmailID != "m8a" || t8[1].GmailID != "m8b" {
		t.Fatalf("t8 messages = %+v", t8)
	}
	if !e.stored(t, "m9") {
		t.Error("m9 in a stored thread was not stored")
	}
	for _, id := range []string{"m10", "m11"} {
		if e.stored(t, id) {
			t.Errorf("%s must not be stored", id)
		}
	}
	th8, _ := e.thread(t, "t8")
	if gids, _ := e.st.ThreadGroupIDs(ctx, th8.ID); !slices.Equal(gids, []int64{e.group.ID}) {
		t.Errorf("t8 groups = %v", gids)
	}

	// labelsAdded/labelsRemoved
	m1b, err := e.st.GetMessageByGmailID(ctx, e.acct.ID, "m1b")
	if err != nil {
		t.Fatal(err)
	}
	if m1b.HasLabel("UNREAD") || !m1b.HasLabel("INBOX") {
		t.Errorf("m1b labels = %v", m1b.Labels)
	}

	// messagesDeleted
	if e.stored(t, "m3") {
		t.Error("m3 was not deleted")
	}

	if res.Added != 3 || res.Deleted != 1 || res.LabelsUpdated != 1 {
		t.Errorf("counts: added %d deleted %d labels %d, want 3 1 1", res.Added, res.Deleted, res.LabelsUpdated)
	}
	want := e.threadIDs(t, "t1", "t8")
	th3, _ := e.thread(t, "t3")
	want = sorted(append(want, th3.ID))
	if got := sorted(res.ThreadIDs); !slices.Equal(got, want) {
		t.Errorf("ThreadIDs = %v, want %v", got, want)
	}
	if len(e.hook) != 1 || !slices.Equal(sorted(e.hook[0]), want) {
		t.Errorf("hook calls = %v, want one with %v", e.hook, want)
	}

	// A pass with no changes stores nothing and calls no hook.
	res, err = e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ThreadIDs) != 0 || len(e.hook) != 1 || hf.starts[1] != 5000 {
		t.Errorf("empty pass: res %+v, hook %v, starts %v", res, e.hook, hf.starts)
	}
}

func TestIncrementalFailedPassKeepsHistoryID(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	hf.msgs = append(hf.msgs, fakeMsg{id: "m8", thread: "t8", from: "bob@shipyard.org", to: "me@mine.com",
		subject: "New", body: "New.", labels: []string{"INBOX"}, date: day(2026, 10, 1, 9)})
	hf.failFull["m8"] = errors.New("boom")
	step := histStep{newID: 5000, changes: &gmailsrc.HistoryChanges{Added: []string{"m8"}}}
	hf.steps = []histStep{step, step}
	if _, err := e.sy.Incremental(ctx, e.acct); err == nil {
		t.Fatal("want error")
	}
	if got := e.historyID(t); got != "4242" {
		t.Fatalf("history ID after failed pass = %q, want 4242", got)
	}
	if _, err := e.sy.Incremental(ctx, e.acct); err != nil {
		t.Fatal(err)
	}
	if !e.stored(t, "m8") || e.historyID(t) != "5000" || hf.starts[1] != 4242 {
		t.Errorf("retry: stored %v, history %q, starts %v", e.stored(t, "m8"), e.historyID(t), hf.starts)
	}
}

func TestIncrementalExpiredHistoryRunsFullBackfill(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	searches := len(hf.queries)
	hf.historyID = 6000
	hf.msgs = append(hf.msgs, fakeMsg{id: "m8", thread: "t8", from: "bob@shipyard.org", to: "me@mine.com",
		subject: "Missed", body: "Sent while history was lost.", labels: []string{"INBOX"},
		date: day(2026, 10, 1, 9)})
	hf.steps = []histStep{{err: fmt.Errorf("%w (start 4242): 404", gmailsrc.ErrHistoryExpired)}}

	res, err := e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FullResync || res.HistoryID != 6000 {
		t.Fatalf("res = %+v", res)
	}
	if len(hf.queries) != searches+1 {
		t.Errorf("searches = %d, want one more than %d (the completed backfill must not be skipped)",
			len(hf.queries), searches)
	}
	if !e.stored(t, "m8") {
		t.Error("m8 was not stored by the fallback backfill")
	}
	if got := e.historyID(t); got != "6000" {
		t.Errorf("history ID = %q, want 6000 (overwritten after the backfill)", got)
	}
	want := e.threadIDs(t, "t1", "t2", "t3", "t8")
	if got := sorted(res.ThreadIDs); !slices.Equal(got, want) {
		t.Errorf("ThreadIDs = %v, want %v", got, want)
	}
	if len(e.hook) != 1 || !slices.Equal(sorted(e.hook[0]), want) {
		t.Errorf("hook = %v", e.hook)
	}
	p, err := e.st.GetBackfillProgress(ctx, e.acct.ID, e.group.ID)
	if err != nil || !p.Completed() {
		t.Errorf("backfill progress = %+v, %v", p, err)
	}
}

func TestIncrementalWithoutHistoryIDBackfills(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	hf := &histFake{fakeGmail: e.fake}
	e.sy.Client = func(context.Context, store.Account) (gmailsrc.Client, error) { return hf, nil }
	res, err := e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FullResync || len(hf.starts) != 0 || e.historyID(t) != "4242" {
		t.Errorf("res %+v, History calls %v, history ID %q", res, hf.starts, e.historyID(t))
	}
	if !e.stored(t, "m1b") {
		t.Error("backfill did not run")
	}
}

func TestIncrementalReauthMarksAccount(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	hf.steps = []histStep{{err: fmt.Errorf("%w (oauth2: invalid_grant)", gmailsrc.ErrReauth)}}
	_, err := e.sy.Incremental(ctx, e.acct)
	if !errors.Is(err, gmailsrc.ErrReauth) {
		t.Fatalf("err = %v, want ErrReauth", err)
	}
	a, err := e.st.GetAccount(ctx, e.acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != store.AccountNeedsReconnect || a.LastError == "" {
		t.Errorf("account = %+v, want needs_reconnect with an error", a)
	}
	if e.historyID(t) != "4242" {
		t.Errorf("history ID changed to %q", e.historyID(t))
	}
}

// manualTicker is an injected ticker that the test fires by hand.
type manualTicker struct {
	c       chan time.Time
	periods chan time.Duration
}

func newManualTicker() *manualTicker {
	return &manualTicker{c: make(chan time.Time), periods: make(chan time.Duration, 10)}
}

func (m *manualTicker) new(d time.Duration) (<-chan time.Time, func()) {
	m.periods <- d
	return m.c, func() {}
}

type passResult struct {
	acct store.Account
	res  IncrementalResult
	err  error
}

func incRunner(e *env, interval time.Duration) (*Runner, *manualTicker, chan passResult) {
	mt := newManualTicker()
	passes := make(chan passResult, 10)
	r := NewRunner(e.sy, interval)
	r.NewTicker = mt.new
	r.OnPass = func(a store.Account, res IncrementalResult, err error) { passes <- passResult{a, res, err} }
	return r, mt, passes
}

func waitPass(t *testing.T, passes chan passResult) passResult {
	t.Helper()
	select {
	case p := <-passes:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a sync pass")
		return passResult{}
	}
}

func TestRunnerRecomputesStatusEachPass(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	e.sy.OnThreadsChanged = nil // NewRunner wires RecomputeStatus
	r, mt, passes := incRunner(e, 0)
	defer r.Stop()
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// One pass runs immediately on start, without a tick.
	if p := waitPass(t, passes); p.err != nil || p.acct.ID != e.acct.ID {
		t.Fatalf("first pass = %+v", p)
	}
	if d := <-mt.periods; d != DefaultInterval {
		t.Errorf("interval = %v, want %v", d, DefaultInterval)
	}

	hf.msgs = append(hf.msgs, fakeMsg{id: "m8", thread: "t8", from: "Bob <bob@shipyard.org>", to: "me@mine.com",
		subject: "Question", body: "Can you call?", labels: []string{"INBOX"}, date: day(2026, 10, 1, 9)})
	hf.steps = []histStep{{newID: 5000, changes: &gmailsrc.HistoryChanges{Added: []string{"m8"}}}}
	mt.c <- time.Now()
	if p := waitPass(t, passes); p.err != nil || len(p.res.ThreadIDs) != 1 {
		t.Fatalf("second pass = %+v", p)
	}
	th, ok := e.thread(t, "t8")
	if !ok {
		t.Fatal("t8 not stored")
	}
	ts, err := e.st.GetThreadStatus(ctx, th.ID, e.group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ts.Status != store.StatusNeedsReply || ts.DueAt == nil {
		t.Errorf("t8 status = %+v, want needs_reply with a due time", ts)
	}
}

func TestRunnerUsesConfiguredInterval(t *testing.T) {
	e, _ := incSetup(t)
	r, mt, passes := incRunner(e, 90*time.Second)
	defer r.Stop()
	r.StartAccount(context.Background(), e.acct.ID)
	r.StartAccount(context.Background(), e.acct.ID) // already running: no second loop
	waitPass(t, passes)
	if d := <-mt.periods; d != 90*time.Second {
		t.Errorf("interval = %v", d)
	}
	r.Stop()
	if len(mt.periods) != 0 || len(passes) != 0 {
		t.Errorf("a second loop ran: %d tickers, %d passes", len(mt.periods), len(passes))
	}
}

func TestRunnerPausesOnReauth(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	hf.steps = []histStep{{err: fmt.Errorf("%w (invalid_grant)", gmailsrc.ErrReauth)}}
	r, _, passes := incRunner(e, 0)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if p := waitPass(t, passes); !errors.Is(p.err, gmailsrc.ErrReauth) {
		t.Fatalf("pass err = %v", p.err)
	}
	r.Stop() // returns once the loop has exited on its own
	if r.Running(e.acct.ID) {
		t.Error("loop still registered after reauth")
	}
	a, _ := e.st.GetAccount(ctx, e.acct.ID)
	if a.State != store.AccountNeedsReconnect {
		t.Errorf("state = %q", a.State)
	}

	// Start skips accounts that need reconnecting.
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if r.Running(e.acct.ID) {
		t.Error("Start resumed an account that needs reconnecting")
	}
	r.Stop()
	if len(hf.starts) != 1 {
		t.Errorf("History called %d times, want 1", len(hf.starts))
	}
}

func TestRunnerRecordsErrorAndRecovers(t *testing.T) {
	ctx := context.Background()
	e, hf := incSetup(t)
	hf.steps = []histStep{{err: errors.New("backend unavailable")}}
	r, mt, passes := incRunner(e, 0)
	defer r.Stop()
	r.StartAccount(ctx, e.acct.ID)
	if p := waitPass(t, passes); p.err == nil {
		t.Fatal("want an error")
	}
	a, _ := e.st.GetAccount(ctx, e.acct.ID)
	if a.State != store.AccountError || a.LastError == "" {
		t.Errorf("after failure: %+v", a)
	}
	if !r.Running(e.acct.ID) {
		t.Fatal("loop stopped on a transient error")
	}
	mt.c <- time.Now()
	if p := waitPass(t, passes); p.err != nil {
		t.Fatal(p.err)
	}
	a, _ = e.st.GetAccount(ctx, e.acct.ID)
	if a.State != store.AccountConnected || a.LastError != "" {
		t.Errorf("after recovery: %+v", a)
	}
}

func TestIncrementalRefreshesAliasesAndRecomputes(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	// t12: a member wrote only to your alias.
	e.fake.msgs = append(e.fake.msgs, fakeMsg{id: "m12", thread: "t12", from: "Amy <amy@client.com>",
		to: "me@alias.com", subject: "To the alias", body: "Please reply.", labels: []string{"INBOX"},
		date: day(2026, 9, 10, 9)})
	hf := &histFake{fakeGmail: e.fake}
	e.sy.Client = func(context.Context, store.Account) (gmailsrc.Client, error) { return hf, nil }
	e.sy.OnThreadsChanged = func(ctx context.Context, ids []int64) error {
		e.hook = append(e.hook, ids)
		return RecomputeStatus(ctx, e.st, ids)
	}
	// The alias lookup fails during the backfill, so the aliases are
	// never fetched and are stale on the first incremental pass.
	e.fake.sendAsErr = errors.New("temporary failure")
	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	th12, ok := e.thread(t, "t12")
	if !ok {
		t.Fatal("t12 not stored")
	}
	if ts, _ := e.st.GetThreadStatus(ctx, th12.ID, e.group.ID); ts.Status != store.StatusDone {
		t.Fatalf("t12 before alias refresh = %q, want done", ts.Status)
	}
	e.hook = nil
	e.fake.sendAsErr = nil
	e.fake.aliases = []string{"me@alias.com"}

	res, err := e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if e.fake.sendAsCalls != 2 {
		t.Errorf("ListSendAs calls = %d, want 2", e.fake.sendAsCalls)
	}
	want := e.threadIDs(t, "t1", "t2", "t3", "t12")
	if !res.AliasesChanged || !slices.Equal(sorted(res.ThreadIDs), want) {
		t.Fatalf("res = %+v, want aliases changed and threads %v", res, want)
	}
	if len(e.hook) != 1 || !slices.Equal(sorted(e.hook[0]), want) {
		t.Errorf("hook = %v", e.hook)
	}
	if ts, _ := e.st.GetThreadStatus(ctx, th12.ID, e.group.ID); ts.Status != store.StatusNeedsReply {
		t.Errorf("t12 after alias refresh = %q, want needs_reply", ts.Status)
	}

	// Fresh aliases are not fetched again, and an unchanged list
	// recomputes nothing.
	res, err = e.sy.Incremental(ctx, e.acct)
	if err != nil {
		t.Fatal(err)
	}
	if e.fake.sendAsCalls != 2 || res.AliasesChanged || len(res.ThreadIDs) != 0 {
		t.Errorf("second pass: ListSendAs calls %d, res %+v", e.fake.sendAsCalls, res)
	}
}
