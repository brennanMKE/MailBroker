package imapsrc

// Issue 0042 end to end: mail deleted or re-flagged on the IMAP server is
// deleted or updated in the store by the next sync, with the CONDSTORE path
// and the plain fallback, and a message is removed only when it is gone
// from every mailbox read.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// stored returns a stored message's threading row (with flags and
// locations) by source ID.
func (e *syncEnv) stored(sourceID string) (store.ThreadingMessage, bool) {
	e.t.Helper()
	rows, err := e.st.ThreadingMessages(context.Background(), e.acct.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range rows {
		if r.SourceID == sourceID {
			return r, true
		}
	}
	return store.ThreadingMessage{}, false
}

// flagFetches returns the flags-only UID FETCH lines sent since line n.
func flagFetches(ts *testServer, n int) []string {
	var out []string
	for _, line := range ts.lines()[n:] {
		if flagsFetch.MatchString(line) {
			out = append(out, line)
		}
	}
	return out
}

var amyA2 = rawMsg("amy@client.com", "me@example.com", "Re: Boat schedule", "a2@client.com", "a1@client.com", "a1@client.com", nov25, "Hello?")

func TestIMAPSyncDeletedOnServerIsRemoved(t *testing.T) {
	e := newSyncEnv(t)
	e.ts.appendMsg("INBOX", nov20, amyA1) // UID 1
	e.ts.appendMsg("INBOX", nov25, amyA2) // UID 2
	e.pass()
	a2, ok := e.stored("mid:a2@client.com")
	if !ok || len(a2.Locations) != 1 || a2.Locations[0].Mailbox != "INBOX" || a2.Locations[0].UID != 2 ||
		a2.Locations[0].UIDValidity == 0 {
		t.Fatalf("a2 after backfill = %+v, want stored at INBOX UID 2", a2)
	}

	// An idle pass doesn't look at the stored mail at all.
	n := len(e.ts.lines())
	if res := e.pass(); res.Deleted != 0 || res.FlagsUpdated != 0 {
		t.Errorf("idle pass = %+v", res)
	}
	if f := flagFetches(e.ts, n); len(f) != 0 {
		t.Errorf("idle pass fetched flags: %v", f)
	}

	// Deleted on the server: the message count drops, so the stored UIDs
	// are compared with the server's.
	e.ts.expunge("INBOX", 2)
	n = len(e.ts.lines())
	res := e.pass()
	if res.Deleted != 1 || res.FullResync {
		t.Errorf("pass after the delete = %+v, want 1 deleted", res)
	}
	if f := flagFetches(e.ts, n); len(f) != 1 || strings.Contains(f[0], "CHANGEDSINCE") {
		t.Errorf("flag fetches = %v, want one full check", f)
	}
	if _, ok := e.stored("mid:a2@client.com"); ok {
		t.Error("a2 still stored after it was deleted on the server")
	}
	if msgs := e.messages("msgid:a1@client.com"); len(msgs) != 1 || msgs[0].SourceID != "mid:a1@client.com" {
		t.Errorf("a1 thread = %+v, want a1 only", msgs)
	}
	th, _ := e.st.GetThreadBySourceID(context.Background(), e.acct.ID, "msgid:a1@client.com")
	if !containsInt(res.ThreadIDs, th.ID) {
		t.Errorf("pass touched %v, want the thread %d for a status recompute", res.ThreadIDs, th.ID)
	}

	// New mail and a delete in the same pass.
	e.ts.appendMsg("INBOX", nov26, rawMsg("amy@client.com", "me@example.com", "Re: Boat schedule", "a3@client.com", "a1@client.com", "a1@client.com", nov26, "Anyone?"))
	e.ts.expunge("INBOX", 1)
	res = e.pass()
	if res.Deleted != 1 || res.Added != 1 {
		t.Errorf("pass = %+v, want 1 added and 1 deleted", res)
	}
	if _, ok := e.stored("mid:a1@client.com"); ok {
		t.Error("a1 still stored")
	}
	if _, ok := e.stored("mid:a3@client.com"); !ok {
		t.Error("a3 not stored")
	}
}

func TestIMAPSyncSeenFlagWithoutCondstore(t *testing.T) {
	e := newSyncEnv(t)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	e.now = t0
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.pass()
	if a1, _ := e.stored("mid:a1@client.com"); len(a1.Labels) != 0 {
		t.Fatalf("a1 labels = %v, want none", a1.Labels)
	}

	// Without CONDSTORE nothing says a flag changed, so it is only seen
	// when the stored mail is rechecked (RecheckEvery, 30 minutes).
	e.ts.setFlags("INBOX", 1, imap.FlagSeen)
	e.now = t0.Add(10 * time.Minute)
	if res := e.pass(); res.FlagsUpdated != 0 {
		t.Errorf("pass before the recheck = %+v", res)
	}
	e.now = t0.Add(31 * time.Minute)
	res := e.pass()
	if res.FlagsUpdated != 1 {
		t.Errorf("pass at the recheck = %+v, want 1 flag update", res)
	}
	a1, _ := e.stored("mid:a1@client.com")
	if !slices.Equal(a1.Labels, []string{`\Seen`}) || a1.FromMe || a1.Draft {
		t.Errorf("a1 after the recheck = %+v, want labels [\\Seen]", a1)
	}
	// Unchanged flags are not reported again.
	e.now = t0.Add(70 * time.Minute)
	if res := e.pass(); res.FlagsUpdated != 0 {
		t.Errorf("second recheck = %+v, want no flag updates", res)
	}

	// Flags removed again, and a recheck on every pass.
	e.recheck = -1
	e.ts.setFlags("INBOX", 1)
	if res := e.pass(); res.FlagsUpdated != 1 {
		t.Errorf("pass after clearing flags = %+v", res)
	}
	if a1, _ := e.stored("mid:a1@client.com"); len(a1.Labels) != 0 {
		t.Errorf("a1 labels = %v, want none", a1.Labels)
	}
}

func TestIMAPSyncSeenFlagWithCondstore(t *testing.T) {
	e := newSyncEnvOn(t, sourceServer(t, false, true, nil))
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.ts.appendMsg("INBOX", nov25, amyA2)
	e.pass()

	e.ts.setFlags("INBOX", 1, imap.FlagSeen, imap.FlagFlagged)
	e.ts.modseq.Store(57)
	n := len(e.ts.lines())
	res := e.pass()
	if res.FlagsUpdated != 1 || res.FullResync {
		t.Errorf("pass = %+v, want 1 flag update", res)
	}
	f := flagFetches(e.ts, n)
	if len(f) != 1 || !strings.HasSuffix(f[0], "(CHANGEDSINCE 42)") {
		t.Errorf("flag fetches = %v, want one with CHANGEDSINCE 42", f)
	}
	a1, _ := e.stored("mid:a1@client.com")
	if !slices.Equal(a1.Labels, []string{`\Flagged`, `\Seen`}) {
		t.Errorf("a1 labels = %v, want [\\Flagged \\Seen]", a1.Labels)
	}
	if a2, _ := e.stored("mid:a2@client.com"); len(a2.Labels) != 0 {
		t.Errorf("a2 labels = %v, want none", a2.Labels)
	}

	// HIGHESTMODSEQ unchanged: no flag fetch at all.
	n = len(e.ts.lines())
	if res := e.pass(); res.FlagsUpdated != 0 {
		t.Errorf("idle pass = %+v", res)
	}
	if f := flagFetches(e.ts, n); len(f) != 0 {
		t.Errorf("idle pass fetched flags: %v", f)
	}

	// An expunge is still found by the message count.
	e.ts.expunge("INBOX", 2)
	if res := e.pass(); res.Deleted != 1 {
		t.Errorf("pass after the delete = %+v, want 1 deleted", res)
	}
	if _, ok := e.stored("mid:a2@client.com"); ok {
		t.Error("a2 still stored")
	}
}

func TestIMAPSyncSentCopyDeletedKeptInAllMail(t *testing.T) {
	e := newSyncEnvOn(t, sourceServer(t, true, false, nil))
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.ts.appendMsg("[Gmail]/All Mail", nov20, amyA1) // UID 1
	e.ts.appendMsg("[Gmail]/All Mail", nov21, meM1)  // UID 2
	e.ts.appendMsg("Sent", nov21, meM1)              // UID 1
	e.pass()
	m1, ok := e.stored("mid:m1@example.com")
	if !ok || !m1.FromMe || len(m1.Locations) != 2 {
		t.Fatalf("m1 after backfill = %+v, want FromMe with copies in All Mail and Sent", m1)
	}
	if got := e.status("msgid:a1@client.com"); got != store.StatusWaitingOnThem {
		t.Fatalf("a1 status = %s, want waiting_on_them", got)
	}

	// Deleted from Sent, still in All Mail: kept, and still from you.
	e.ts.expunge("Sent", 1)
	res := e.pass()
	if res.Deleted != 0 {
		t.Errorf("pass after deleting the Sent copy = %+v, want nothing deleted", res)
	}
	m1, ok = e.stored("mid:m1@example.com")
	if !ok || !m1.FromMe || len(m1.Locations) != 1 || m1.Locations[0].Mailbox != "[Gmail]/All Mail" || m1.Locations[0].UID != 2 {
		t.Errorf("m1 after deleting the Sent copy = %+v, want FromMe with only the All Mail copy", m1)
	}
	if got := e.status("msgid:a1@client.com"); got != store.StatusWaitingOnThem {
		t.Errorf("a1 status = %s, want waiting_on_them", got)
	}

	// Deleted from All Mail too: gone from every mailbox read, so removed,
	// and the thread waits on you again.
	e.ts.expunge("[Gmail]/All Mail", 2)
	res = e.pass()
	if res.Deleted != 1 {
		t.Errorf("pass after deleting the last copy = %+v, want 1 deleted", res)
	}
	if _, ok := e.stored("mid:m1@example.com"); ok {
		t.Error("m1 still stored after every copy was deleted")
	}
	if got := e.status("msgid:a1@client.com"); got != store.StatusNeedsReply {
		t.Errorf("a1 status = %s, want needs_reply", got)
	}
}

// A cursor from before issue 0042 (version 1) has no message counts and
// the stored mail has no locations, so the first pass backfills again.
func TestIMAPSyncOldCursorBackfillsLocations(t *testing.T) {
	e := newSyncEnv(t)
	e.ts.appendMsg("INBOX", nov20, amyA1)
	e.pass()
	ctx := context.Background()
	if err := e.st.SetSyncCursor(ctx, e.acct.ID, `imap:{"v":1,"boxes":[{"name":"INBOX","uidvalidity":1,"uidnext":2},{"name":"Sent","uidvalidity":1,"uidnext":1}]}`); err != nil {
		t.Fatal(err)
	}
	if res := e.pass(); !res.FullResync {
		t.Errorf("pass with a version 1 cursor = %+v, want a full resync", res)
	}
	if a1, ok := e.stored("mid:a1@client.com"); !ok || len(a1.Locations) != 1 {
		t.Errorf("a1 = %+v, want stored with its location", a1)
	}
}
