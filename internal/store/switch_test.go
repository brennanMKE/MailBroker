package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// Stand-ins for imapsrc.MessageSourceID and imapsrc.GmailAPIThreadSourceID
// (store can't import the IMAP source).
func testSwitch() IMAPSwitch {
	return IMAPSwitch{
		IMAP: IMAPSettings{Host: "imap.gmail.com", Port: 993, Username: "me@gmail.com", TLS: IMAPTLSImplicit},
		MessageID: func(h string) string {
			h = strings.ToLower(strings.Trim(strings.TrimSpace(h), "<>"))
			if h == "" {
				return ""
			}
			return "mid:" + h
		},
		ThreadID: func(id string) string {
			if strings.HasPrefix(id, "g") {
				return "native:" + strings.TrimPrefix(id, "g")
			}
			return ""
		},
	}
}

// TestSwitchToIMAP covers issue 0038's in-place conversion of a Gmail API
// account: the same row and thread IDs, re-keyed source IDs, merged
// duplicates, Gmail labels as IMAP flags, a cleared cursor and backfill,
// manual aliases, and statuses and group membership untouched.
func TestSwitchToIMAP(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, err := s.CreateAccount(ctx, "me@gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateAccount(ctx, "other@gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-11-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	day := func(d int) time.Time { return time.Date(2026, 11, d, 9, 0, 0, 0, time.UTC) }
	t1, _ := s.UpsertThread(ctx, acct.ID, "g100")
	t2, _ := s.UpsertThread(ctx, acct.ID, "g200")
	odd, _ := s.UpsertThread(ctx, acct.ID, "not-hex")
	otherThread, _ := s.UpsertThread(ctx, other.ID, "g100")
	msgs := []Message{
		{AccountID: acct.ID, SourceID: "a1", ThreadID: t1, MessageIDHeader: "<Hull1@Boat.com>", Labels: []string{"INBOX", "UNREAD"}, InternalDate: day(1)},
		{AccountID: acct.ID, SourceID: "a2", ThreadID: t1, MessageIDHeader: "<reply@me>", Labels: []string{"SENT"}, InternalDate: day(2)},
		// The same message stored again (sent to myself): one IMAP message.
		{AccountID: acct.ID, SourceID: "a3", ThreadID: t2, MessageIDHeader: "<reply@me>", FromMe: true, Labels: []string{"SENT"}, InternalDate: day(3)},
		{AccountID: acct.ID, SourceID: "a4", ThreadID: t2, MessageIDHeader: "", Labels: []string{"INBOX"}, InternalDate: day(4)},
		{AccountID: acct.ID, SourceID: "a5", ThreadID: odd, MessageIDHeader: "<odd@x>", InternalDate: day(5)},
		{AccountID: other.ID, SourceID: "a1", ThreadID: otherThread, MessageIDHeader: "<Hull1@Boat.com>", InternalDate: day(1)},
	}
	for _, m := range msgs {
		if _, err := s.UpsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, th := range []int64{t1, t2} {
		if err := s.AddThreadToGroup(ctx, th, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Dismiss(ctx, t1, g.ID, "agent", "handled"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSyncCursor(ctx, acct.ID, "4242"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSyncCursor(ctx, other.ID, "4343"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartBackfill(ctx, acct.ID, g.ID, "2026-11-01", "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkBackfillThreadDone(ctx, acct.ID, g.ID, "g100"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountAliases(ctx, acct.ID, []string{"skipper@alias.com"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountState(ctx, acct.ID, AccountNeedsReconnect, "Gmail API removed"); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetThreadStatus(ctx, t1, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SwitchToIMAP(ctx, acct.ID, testSwitch())
	if err != nil {
		t.Fatal(err)
	}
	if res != (IMAPSwitchResult{Messages: 3, Duplicates: 1, NoMessageID: 1, Threads: 2}) {
		t.Errorf("result %+v", res)
	}

	got, err := s.GetAccount(ctx, acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != mailsrc.ProviderIMAP || got.IMAP != testSwitch().IMAP || got.State != AccountConnected ||
		got.LastError != "" || got.Email != acct.Email || !got.CreatedAt.Equal(acct.CreatedAt) {
		t.Errorf("account %+v", got)
	}
	for sid, wantThread := range map[string]int64{"mid:hull1@boat.com": t1, "mid:reply@me": t1, "a4": t2, "mid:odd@x": odd} {
		m, err := s.GetMessageBySourceID(ctx, acct.ID, sid)
		if err != nil || m.ThreadID != wantThread {
			t.Errorf("message %s: %+v, %v", sid, m, err)
			continue
		}
		switch sid {
		case "mid:hull1@boat.com":
			if len(m.Labels) != 0 {
				t.Errorf("unread message labels %v, want none (no \\Seen)", m.Labels)
			}
		case "mid:reply@me":
			if !m.FromMe || !slices.Equal(m.Labels, []string{`\Seen`}) {
				t.Errorf("merged duplicate: from_me %v labels %v", m.FromMe, m.Labels)
			}
		}
	}
	for _, sid := range []string{"a1", "a2", "a3", "a5"} {
		if ok, _ := s.HasMessage(ctx, acct.ID, sid); ok {
			t.Errorf("Gmail ID %s is still stored", sid)
		}
	}
	for id, want := range map[int64]string{t1: "native:100", t2: "native:200", odd: "not-hex"} {
		if th, err := s.GetThread(ctx, id); err != nil || th.SourceID != want {
			t.Errorf("thread %d: %+v, %v; want source ID %s", id, th, err, want)
		}
	}
	if th, _ := s.GetThread(ctx, t2); !th.LastMessageAt.Equal(day(4)) {
		t.Errorf("thread t2 last message at %v after its duplicate went", th.LastMessageAt)
	}
	after, err := s.GetThreadStatus(ctx, t1, g.ID)
	if err != nil || after.Status != StatusDismissed || after.DismissNote != "handled" || after.Status != before.Status {
		t.Errorf("status after %+v, %v", after, err)
	}
	if ids, _ := s.ThreadGroupIDs(ctx, t2); !slices.Equal(ids, []int64{g.ID}) {
		t.Errorf("groups of t2: %v", ids)
	}
	if _, err := s.GetSyncState(ctx, acct.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("sync state after switch: %v", err)
	}
	if _, err := s.GetBackfillProgress(ctx, acct.ID, g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("backfill progress after switch: %v", err)
	}
	if done, _ := s.BackfillThreadsDone(ctx, acct.ID, g.ID); len(done) != 0 {
		t.Errorf("backfill threads after switch: %v", done)
	}
	if as, _ := s.ListAccountAliases(ctx, acct.ID); len(as) != 1 || as[0] != (Alias{Address: "skipper@alias.com", Origin: AliasManual}) {
		t.Errorf("aliases %+v", as)
	}

	// The other account is untouched.
	if m, err := s.GetMessageBySourceID(ctx, other.ID, "a1"); err != nil || m.ThreadID != otherThread {
		t.Errorf("other account's message: %+v, %v", m, err)
	}
	if ss, err := s.GetSyncState(ctx, other.ID); err != nil || ss.Cursor != "4343" {
		t.Errorf("other account's cursor: %+v, %v", ss, err)
	}

	// An IMAP account can't be switched again; nothing changes.
	if _, err := s.SwitchToIMAP(ctx, acct.ID, testSwitch()); !errors.Is(err, ErrNotGmailAPI) {
		t.Errorf("second switch: %v", err)
	}
	if _, err := s.SwitchToIMAP(ctx, 999, testSwitch()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown account: %v", err)
	}
	bad := testSwitch()
	bad.IMAP.Host = ""
	if _, err := s.SwitchToIMAP(ctx, other.ID, bad); err == nil {
		t.Error("switch with no host succeeded")
	}
	if a, _ := s.GetAccount(ctx, other.ID); a.Provider != mailsrc.ProviderGmailAPI {
		t.Errorf("failed switch changed the account: %+v", a)
	}
}
