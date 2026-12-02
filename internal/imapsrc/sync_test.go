package imapsrc

// Issue 0033 end to end: internal/sync with the IMAP Source and the
// encrypted store, against the in-process IMAP server. These cover a
// backfill, a new message arriving, a reply you sent, a changed
// UIDVALIDITY, a group membership change, threads merged by a new message
// and a refused login.

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

type syncEnv struct {
	t     *testing.T
	ts    *testServer
	st    *store.Store
	acct  store.Account
	group store.Group
	sy    *mbsync.Syncer
	cfg   Config

	// For the Sources the syncer builds (issue 0042).
	recheck time.Duration
	now     time.Time // zero means time.Now
}

// newSyncEnv is an IMAP account (INBOX and Sent) with a "Boat" group of
// amy@client.com and the domain client.org since 2026-11-01.
func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	return newSyncEnvOn(t, sourceServer(t, false, false, nil))
}

// newSyncEnvOn is newSyncEnv against a given server.
func newSyncEnvOn(t *testing.T, ts *testServer) *syncEnv {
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
	acct, err := st.CreateIMAPAccount(ctx, testUser, store.IMAPSettings{
		Host: ts.host, Port: ts.port, Username: testUser, TLS: store.IMAPTLSImplicit})
	if err != nil {
		t.Fatal(err)
	}
	g, err := st.CreateGroup(ctx, store.Group{Name: "Boat", StartDate: "2026-11-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(ctx, g.ID, store.MemberAddress, "amy@client.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(ctx, g.ID, store.MemberDomain, "client.org"); err != nil {
		t.Fatal(err)
	}
	e := &syncEnv{t: t, ts: ts, st: st, acct: acct, group: g, cfg: ts.config()}
	// A new Source per sync entry point, as the app builds them.
	e.sy = mbsync.New(st, func(_ context.Context, a store.Account) (mailsrc.Source, error) {
		s := NewSource(SourceConfig{IMAP: e.cfg, Address: a.Email, Known: storedKnown(st, a.ID)})
		s.backoff = []time.Duration{time.Millisecond}
		s.cfg.RecheckEvery = e.recheck
		if !e.now.IsZero() {
			s.now = func() time.Time { return e.now }
		}
		return s, nil
	})
	e.sy.Logf = t.Logf
	e.sy.OnThreadsChanged = func(ctx context.Context, ids []int64) error {
		return mbsync.RecomputeStatus(ctx, st, ids)
	}
	return e
}

// storedKnown is what internal/app passes as SourceConfig.Known.
func storedKnown(st *store.Store, accountID int64) func(context.Context) ([]KnownMessage, error) {
	return func(ctx context.Context) ([]KnownMessage, error) {
		rows, err := st.ThreadingMessages(ctx, accountID)
		if err != nil {
			return nil, err
		}
		var out []KnownMessage
		for _, r := range rows {
			out = append(out, KnownMessage{ID: r.SourceID, ThreadID: r.ThreadSourceID, MessageID: r.MessageID,
				InReplyTo: r.InReplyTo, References: r.References, Subject: r.Subject,
				From: r.From, To: r.To, Cc: r.Cc, Date: r.InternalDate,
				FromMe: r.FromMe, Draft: r.Draft, Labels: r.Labels})
			for _, l := range r.Locations {
				out[len(out)-1].Locations = append(out[len(out)-1].Locations,
					mailsrc.Location{Mailbox: l.Mailbox, UIDValidity: l.UIDValidity, UID: l.UID})
			}
		}
		return out, nil
	}
}

func (e *syncEnv) pass() mbsync.IncrementalResult {
	e.t.Helper()
	res, err := e.sy.Incremental(context.Background(), e.acct)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// messages returns the stored messages of a thread by source ID, or nil.
func (e *syncEnv) messages(threadSourceID string) []store.Message {
	e.t.Helper()
	ctx := context.Background()
	th, err := e.st.GetThreadBySourceID(ctx, e.acct.ID, threadSourceID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		e.t.Fatal(err)
	}
	msgs, err := e.st.ListThreadMessages(ctx, th.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return msgs
}

func (e *syncEnv) status(threadSourceID string) store.Status {
	e.t.Helper()
	ctx := context.Background()
	th, err := e.st.GetThreadBySourceID(ctx, e.acct.ID, threadSourceID)
	if err != nil {
		e.t.Fatalf("thread %s: %v", threadSourceID, err)
	}
	ts, err := e.st.GetThreadStatus(ctx, th.ID, e.group.ID)
	if err != nil {
		e.t.Fatalf("status of %s: %v", threadSourceID, err)
	}
	return ts.Status
}

func (e *syncEnv) countMessages() int {
	e.t.Helper()
	rows, err := e.st.ThreadingMessages(context.Background(), e.acct.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rows)
}

func TestIMAPSyncBackfillNewMailAndReply(t *testing.T) {
	e := newSyncEnv(t)
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.ts.appendMsg("INBOX", nov20, bobB1)
	e.ts.appendMsg("INBOX", jan01, amyOld)

	// Backfill: the first pass has no cursor, so it backfills every group.
	res := e.pass()
	if !res.FullResync {
		t.Fatalf("first pass = %+v, want a full resync", res)
	}
	if msgs := e.messages("msgid:a1@client.com"); len(msgs) != 1 || msgs[0].FromMe || msgs[0].BodyText != "When does the boat leave?" {
		t.Fatalf("a1 thread = %+v", msgs)
	}
	if e.countMessages() != 1 {
		t.Errorf("stored %d messages, want only a1 (bob is not a member, a0 is before the start date)", e.countMessages())
	}
	if got := e.status("msgid:a1@client.com"); got != store.StatusNeedsReply {
		t.Errorf("a1 status = %s, want needs_reply", got)
	}

	// A new message arrives: a member on a subdomain-free domain, new thread.
	e.ts.appendMsg("INBOX", nov25, rawMsg("Dana <dana@client.org>", "me@example.com", "Mooring", "d1@client.org", "", "", nov25, "Where do we moor?"))
	res = e.pass()
	if res.FullResync || res.Added != 1 {
		t.Errorf("new mail pass = %+v, want 1 added", res)
	}
	if msgs := e.messages("msgid:d1@client.org"); len(msgs) != 1 {
		t.Errorf("d1 thread = %+v", msgs)
	}
	if got := e.status("msgid:d1@client.org"); got != store.StatusNeedsReply {
		t.Errorf("d1 status = %s, want needs_reply", got)
	}

	// A reply you sent lands in Sent, and an outsider replies into the
	// stored thread (stored because the thread is group mail).
	e.ts.appendMsg("Sent", nov26, rawMsg("Me <me@example.com>", "Amy <amy@client.com>", "Re: Boat schedule", "m1@example.com", "a1@client.com", "a1@client.com", nov26, "Friday."))
	e.ts.appendMsg("INBOX", nov26.Add(time.Hour), rawMsg("carl@else.com", "me@example.com", "Re: Boat schedule", "c1@else.com", "m1@example.com", "a1@client.com m1@example.com", nov26.Add(time.Hour), "Count me in."))
	res = e.pass()
	if res.Added != 2 {
		t.Errorf("reply pass = %+v, want 2 added", res)
	}
	msgs := e.messages("msgid:a1@client.com")
	if len(msgs) != 3 || !msgs[1].FromMe || msgs[1].SourceID != "mid:m1@example.com" || msgs[2].FromMe {
		t.Fatalf("a1 thread after reply = %+v", msgs)
	}
	if got := e.status("msgid:a1@client.com"); got != store.StatusWaitingOnThem {
		t.Errorf("a1 status after your reply = %s, want waiting_on_them", got)
	}
	if res := e.pass(); res.Added != 0 || res.FullResync {
		t.Errorf("idle pass = %+v", res)
	}
}

func TestIMAPSyncUIDValidityChange(t *testing.T) {
	e := newSyncEnv(t)
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.pass()
	if e.countMessages() != 1 {
		t.Fatalf("stored %d messages after backfill", e.countMessages())
	}

	// The server rebuilds INBOX: new UIDVALIDITY, same messages, plus one.
	if err := e.ts.user.Delete("INBOX"); err != nil {
		t.Fatal(err)
	}
	if err := e.ts.user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.ts.appendMsg("INBOX", nov25, rawMsg("amy@client.com", "me@example.com", "Re: Boat schedule", "a2@client.com", "a1@client.com", "", nov25, "Hello?"))

	res := e.pass()
	if !res.FullResync {
		t.Fatalf("pass after UIDVALIDITY change = %+v, want a full resync", res)
	}
	if msgs := e.messages("msgid:a1@client.com"); len(msgs) != 2 {
		t.Errorf("a1 thread = %d messages, want a1 once plus a2", len(msgs))
	}
	if e.countMessages() != 2 {
		t.Errorf("stored %d messages, want 2 (no duplicates)", e.countMessages())
	}
	if res := e.pass(); res.FullResync || res.Added != 0 {
		t.Errorf("pass after resync = %+v, want an ordinary empty pass", res)
	}
}

func TestIMAPSyncGroupMembershipChange(t *testing.T) {
	e := newSyncEnv(t)
	ctx := context.Background()
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.ts.appendMsg("INBOX", nov25, rawMsg("Erin <erin@newco.com>", "me@example.com", "Intro", "r1@newco.com", "", "", nov25, "Hi, I'm Erin."))
	e.pass()
	if e.messages("msgid:r1@newco.com") != nil {
		t.Fatal("erin's mail stored before she is a member")
	}

	if _, err := e.st.EditGroup(ctx, store.GroupEdit{GroupID: e.group.ID,
		Add: []store.Member{{Kind: store.MemberAddress, Value: "erin@newco.com"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sy.ProcessGroupChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if msgs := e.messages("msgid:r1@newco.com"); len(msgs) != 1 {
		t.Fatalf("erin's thread after adding her = %+v", msgs)
	}
	if got := e.status("msgid:r1@newco.com"); got != store.StatusNeedsReply {
		t.Errorf("erin's thread status = %s, want needs_reply", got)
	}
}

func TestIMAPSyncMergesThreads(t *testing.T) {
	e := newSyncEnv(t)
	e.ts.appendMsg("INBOX", nov20, rawMsg("amy@client.com", "me@example.com", "Hull", "x1@client.com", "", "", nov20, "Hull?"))
	e.ts.appendMsg("INBOX", nov21, rawMsg("amy@client.com", "me@example.com", "Sails", "y1@client.com", "", "", nov21, "Sails?"))
	e.pass()
	if e.messages("msgid:x1@client.com") == nil || e.messages("msgid:y1@client.com") == nil {
		t.Fatal("want two separate threads first")
	}

	// You answer both in one message, which links the two threads.
	e.ts.appendMsg("Sent", nov25, rawMsg("me@example.com", "amy@client.com", "Re: Hull and sails", "m9@example.com", "y1@client.com", "x1@client.com y1@client.com", nov25, "Both fine."))
	res := e.pass()
	if e.messages("msgid:y1@client.com") != nil {
		t.Error("thread y1 still stored after the merge")
	}
	msgs := e.messages("msgid:x1@client.com")
	if len(msgs) != 3 || !msgs[2].FromMe {
		t.Fatalf("merged thread = %+v", msgs)
	}
	th, _ := e.st.GetThreadBySourceID(context.Background(), e.acct.ID, "msgid:x1@client.com")
	if !containsInt(res.ThreadIDs, th.ID) {
		t.Errorf("pass touched %v, want the merged thread %d", res.ThreadIDs, th.ID)
	}
	if got := e.status("msgid:x1@client.com"); got != store.StatusWaitingOnThem {
		t.Errorf("merged thread status = %s, want waiting_on_them", got)
	}
}

func TestIMAPSyncBadPasswordNeedsReconnect(t *testing.T) {
	e := newSyncEnv(t)
	e.cfg.Password = "revoked"
	_, err := e.sy.Incremental(context.Background(), e.acct)
	if !errors.Is(err, mailsrc.ErrReauth) {
		t.Fatalf("err = %v, want ErrReauth", err)
	}
	a, err := e.st.GetAccount(context.Background(), e.acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != store.AccountNeedsReconnect {
		t.Errorf("account state = %s, want needs_reconnect", a.State)
	}
}

func containsInt(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
