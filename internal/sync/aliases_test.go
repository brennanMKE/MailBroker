package sync

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
)

const statusAlias = "boats@me.example"

// addFrom stores a message, sent by you when fromMe is set (whatever its
// From header says).
func (f *statusFixture) addFrom(thread int64, from, to string, fromMe bool, at time.Time) {
	f.t.Helper()
	f.msgN++
	m := store.Message{
		AccountID: f.account, SourceID: fmt.Sprintf("m%d", f.msgN), ThreadID: thread,
		From: from, To: to, Subject: "Hull", InternalDate: at, FromMe: fromMe,
	}
	if _, err := f.st.UpsertMessage(f.ctx, m); err != nil {
		f.t.Fatal(err)
	}
}

func TestAliasMailNeedsReplyAndAliasReplyClears(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)

	// A member writes only to the alias. Without the alias stored, the
	// thread is not addressed to me.
	in := statusAt(11, 30, 10)
	f.addFrom(th, "Ann <ann@boat.example>", "Boats <"+statusAlias+">", false, in)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusDone, nil, nil)

	// With the alias stored, it needs a reply.
	if err := f.st.SetAccountAliases(f.ctx, f.account, []string{statusAlias}); err != nil {
		t.Fatal(err)
	}
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 1, 10)))

	// A reply sent from the alias clears it.
	out := statusAt(11, 30, 15)
	f.addFrom(th, statusAlias, "ann@boat.example", true, out)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusWaitingOnThem, &out, nil)
}

func TestAliasAddressMatchIsCaseInsensitive(t *testing.T) {
	f := newStatusFixture(t)
	th := f.newThread(f.group)
	if err := f.st.SetAccountAliases(f.ctx, f.account, []string{"Boats@Me.Example"}); err != nil {
		t.Fatal(err)
	}
	in := statusAt(11, 30, 10)
	f.addFrom(th, "ann@boat.example", statusAlias, false, in)
	f.recompute(th)
	statusExpect(t, f.status(th, f.group), store.StatusNeedsReply, &in, statusPtr(statusAt(12, 1, 10)))
}

func TestBackfillRefreshesAliasesAndStatusUsesThem(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fake.aliases = []string{"boats@mine.com"}
	e.fake.msgs = append(e.fake.msgs, fakeMsg{id: "m9", thread: "t9", from: "Bob <bob@shipyard.org>",
		to: "Boats <boats@mine.com>", subject: "Alias", body: "To the alias.", labels: []string{"INBOX"},
		date: day(2026, 9, 10, 9)})
	e.sy.OnThreadsChanged = func(ctx context.Context, ids []int64) error { return RecomputeStatus(ctx, e.st, ids) }

	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	if e.fake.aliasesCall != 1 {
		t.Fatalf("Aliases calls = %d, want 1", e.fake.aliasesCall)
	}
	got, err := e.st.AccountAliases(ctx, e.acct.ID)
	if err != nil || !reflect.DeepEqual(got, []string{"boats@mine.com"}) {
		t.Fatalf("aliases = %v, %v", got, err)
	}
	th, ok := e.thread(t, "t9")
	if !ok {
		t.Fatal("t9 not stored")
	}
	ts, err := e.st.GetThreadStatus(ctx, th.ID, e.group.ID)
	if err != nil || ts.Status != store.StatusNeedsReply {
		t.Fatalf("t9 status = %q, %v; want needs_reply", ts.Status, err)
	}

	// Fresh aliases are not fetched again on the next pass.
	if err := e.st.ResetBackfill(ctx, e.group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sy.Backfill(ctx, e.acct, e.group); err != nil {
		t.Fatal(err)
	}
	if e.fake.aliasesCall != 1 {
		t.Fatalf("Aliases calls after second backfill = %d, want 1", e.fake.aliasesCall)
	}
}

func TestRefreshAliasesIfStale(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fake.aliases = []string{"a@mine.com"}
	if err := e.sy.RefreshAliasesIfStale(ctx, e.acct, AliasRefreshInterval); err != nil {
		t.Fatal(err)
	}
	if err := e.sy.RefreshAliasesIfStale(ctx, e.acct, AliasRefreshInterval); err != nil {
		t.Fatal(err)
	}
	if e.fake.aliasesCall != 1 {
		t.Fatalf("calls = %d, want 1 (second refresh is fresh)", e.fake.aliasesCall)
	}
	// A removed alias disappears once the list is stale.
	e.fake.aliases = nil
	if err := e.sy.RefreshAliasesIfStale(ctx, e.acct, 0); err != nil {
		t.Fatal(err)
	}
	if e.fake.aliasesCall != 2 {
		t.Fatalf("calls = %d, want 2", e.fake.aliasesCall)
	}
	if got, _ := e.st.AccountAliases(ctx, e.acct.ID); len(got) != 0 {
		t.Fatalf("aliases = %v, want none", got)
	}
}

func TestRefreshAliasesPermissionDeniedFallsBackToPrimary(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.st.SetAccountAliases(ctx, e.acct.ID, []string{"old@mine.com"}); err != nil {
		t.Fatal(err)
	}
	e.fake.aliasesErr = fmt.Errorf("%w: insufficientPermissions", mailsrc.ErrPermissionDenied)
	if err := e.sy.RefreshAliases(ctx, e.acct); err != nil {
		t.Fatalf("RefreshAliases: %v, want nil on permission denied", err)
	}
	if got, _ := e.st.AccountAliases(ctx, e.acct.ID); len(got) != 0 {
		t.Fatalf("aliases = %v, want none", got)
	}
	id, err := AccountIdentity(ctx, e.st, e.acct)
	if err != nil || !reflect.DeepEqual(id.Addresses, []string{"me@mine.com"}) {
		t.Fatalf("identity = %v, %v; want primary only", id.Addresses, err)
	}
	if _, ok, _ := e.st.AccountAliasesRefreshedAt(ctx, e.acct.ID); !ok {
		t.Fatal("refusal not recorded as a refresh")
	}

	// Other errors are returned, and a backfill still runs.
	e.fake.aliasesErr = errors.New("boom")
	if err := e.sy.RefreshAliases(ctx, e.acct); err == nil {
		t.Fatal("RefreshAliases: nil error on 500")
	}
	if err := e.st.SetAccountAliases(ctx, e.acct.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.sy.RefreshAliasesIfStale(ctx, e.acct, 0); err == nil {
		t.Fatal("RefreshAliasesIfStale: nil error on 500")
	}
}

func TestBackfillContinuesWhenAliasRefreshFails(t *testing.T) {
	e := setup(t)
	e.fake.aliasesErr = errors.New("boom")
	res, err := e.sy.Backfill(context.Background(), e.acct, e.group)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if len(res.ThreadIDs) == 0 {
		t.Fatal("backfill stored nothing")
	}
}

// TestRefreshAliasesUnsupportedKeepsStored: a source that can't list
// aliases (IMAP) leaves the stored ones alone, records the refresh so it
// isn't retried every pass, and returns no error.
func TestRefreshAliasesUnsupportedKeepsStored(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.st.SetAccountAliases(ctx, e.acct.ID, []string{"kept@mine.com"}); err != nil {
		t.Fatal(err)
	}
	before, _, _ := e.st.AccountAliasesRefreshedAt(ctx, e.acct.ID)
	e.fake.aliasesErr = fmt.Errorf("%w: IMAP has no alias list", mailsrc.ErrUnsupported)
	time.Sleep(2 * time.Millisecond)
	if err := e.sy.RefreshAliases(ctx, e.acct); err != nil {
		t.Fatalf("RefreshAliases: %v, want nil when unsupported", err)
	}
	if got, _ := e.st.AccountAliases(ctx, e.acct.ID); !reflect.DeepEqual(got, []string{"kept@mine.com"}) {
		t.Fatalf("aliases = %v, want the stored one kept", got)
	}
	if after, ok, _ := e.st.AccountAliasesRefreshedAt(ctx, e.acct.ID); !ok || !after.After(before) {
		t.Fatalf("refresh not recorded: before %v after %v", before, after)
	}
}

// TestRefreshAliasesDropsPrimary: whatever the source lists, the primary
// address and duplicates are not stored as aliases.
func TestRefreshAliasesDropsPrimary(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fake.aliases = []string{"ME@mine.com", "ok@mine.com", "OK@mine.com", " "}
	if err := e.sy.RefreshAliases(ctx, e.acct); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.AccountAliases(ctx, e.acct.ID); !reflect.DeepEqual(got, []string{"ok@mine.com"}) {
		t.Fatalf("aliases = %v, want [ok@mine.com]", got)
	}
}
