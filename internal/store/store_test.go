package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func openTest(t *testing.T) (*Store, string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mailbroker.db")
	key := newKey(t)
	s, err := Open(context.Background(), path, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path, key
}

func TestMigrateFromEmpty(t *testing.T) {
	ctx := context.Background()
	s, path, key := openTest(t)
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	want := migs[len(migs)-1].version
	if v, err := s.SchemaVersion(ctx); err != nil || v != want {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, want)
	}
	for _, table := range []string{"accounts", "groups", "group_members", "threads", "messages",
		"attachments", "messages_fts", "thread_group_status", "agent_keys", "agent_key_groups",
		"settings", "holidays", "audit_log", "sync_state", "schema_version"} {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s missing (n=%d, err=%v)", table, n, err)
		}
	}
	s.Close()

	// Reopening applies nothing new and keeps one row per migration.
	s2, err := Open(ctx, path, key)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	var rows int
	if err := s2.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_version`).Scan(&rows); err != nil || rows != len(migs) {
		t.Fatalf("schema_version rows = %d, %v; want %d", rows, err, len(migs))
	}
}

func TestFileIsEncrypted(t *testing.T) {
	ctx := context.Background()
	s, path, _ := openTest(t)
	acct, _ := s.CreateAccount(ctx, "me@example.com")
	thread, _ := s.UpsertThread(ctx, acct.ID, "t1")
	if _, err := s.UpsertMessage(ctx, Message{AccountID: acct.ID, SourceID: "m1", ThreadID: thread,
		Subject: "plaintextmarker", BodyText: "plaintextmarker body", InternalDate: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(data, []byte("SQLite format 3")) {
		t.Fatal("database file has a plaintext SQLite header")
	}
	for _, p := range []string{path, path + "-wal"} {
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte("plaintextmarker")) {
			t.Fatalf("%s contains plaintext message text", filepath.Base(p))
		}
	}
}

func TestWrongKey(t *testing.T) {
	ctx := context.Background()
	_, path, _ := openTest(t)
	_, err := Open(ctx, path, newKey(t))
	if !errors.Is(err, ErrWrongKey) {
		t.Fatalf("Open with wrong key: err = %v, want ErrWrongKey", err)
	}
	if _, err := Open(ctx, path, []byte("short")); !errors.Is(err, ErrKeySize) {
		t.Fatalf("Open with short key: err = %v, want ErrKeySize", err)
	}
}

func TestAccountsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	a, err := s.CreateAccount(ctx, "Me@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != AccountConnected || a.ID == 0 {
		t.Fatalf("account = %+v", a)
	}
	if err := s.SetAccountState(ctx, a.ID, AccountNeedsReconnect, "invalid_grant"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccountByEmail(ctx, "me@example.com")
	if err != nil || got.State != AccountNeedsReconnect || got.LastError != "invalid_grant" {
		t.Fatalf("GetAccountByEmail = %+v, %v", got, err)
	}
	list, _ := s.ListAccounts(ctx)
	if len(list) != 1 {
		t.Fatalf("ListAccounts = %d", len(list))
	}
	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAccount(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
}

func TestGroupsAndMembersRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	g, err := s.CreateGroup(ctx, Group{Name: "Boat Project", StartDate: "2026-09-01", DeadlineBusinessDays: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateGroup(ctx, Group{Name: "Bad", StartDate: "09/01/2026"}); err == nil {
		t.Fatal("bad start date accepted")
	}
	g.DeadlineBusinessDays = 1
	g.StartDate = "2026-08-01"
	if err := s.UpdateGroup(ctx, g); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetGroupByName(ctx, "boat project")
	if err != nil || got.DeadlineBusinessDays != 1 || got.StartDate != "2026-08-01" {
		t.Fatalf("GetGroupByName = %+v, %v", got, err)
	}

	if _, err := s.AddMember(ctx, g.ID, MemberAddress, " Captain@Boats.COM "); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMember(ctx, g.ID, MemberDomain, "@Marina.org"); err != nil {
		t.Fatal(err)
	}
	// Duplicate (after lowercasing) is a no-op.
	if _, err := s.AddMember(ctx, g.ID, MemberAddress, "captain@boats.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMember(ctx, g.ID, MemberAddress, "not-an-address"); err == nil {
		t.Fatal("invalid address accepted")
	}
	members, _ := s.ListMembers(ctx, g.ID)
	want := []Member{{GroupID: g.ID, Kind: MemberAddress, Value: "captain@boats.com"},
		{GroupID: g.ID, Kind: MemberDomain, Value: "marina.org"}}
	if len(members) != 2 {
		t.Fatalf("members = %+v", members)
	}
	for i := range members {
		members[i].ID = 0
	}
	if !reflect.DeepEqual(members, want) {
		t.Fatalf("members = %+v, want %+v", members, want)
	}
	if err := s.RemoveMember(ctx, g.ID, MemberDomain, "marina.org"); err != nil {
		t.Fatal(err)
	}
	if members, _ := s.ListMembers(ctx, g.ID); len(members) != 1 {
		t.Fatalf("after remove members = %+v", members)
	}

	g2, _ := s.CreateGroup(ctx, Group{Name: "Accountants", StartDate: "2026-01-01"})
	all, _ := s.ListGroups(ctx, nil)
	if len(all) != 2 || all[0].Name != "Accountants" {
		t.Fatalf("ListGroups(nil) = %+v", all)
	}
	if some, _ := s.ListGroups(ctx, []int64{g2.ID}); len(some) != 1 || some[0].ID != g2.ID {
		t.Fatalf("ListGroups(scoped) = %+v", some)
	}
	if none, _ := s.ListGroups(ctx, []int64{}); len(none) != 0 {
		t.Fatalf("ListGroups(empty) = %+v", none)
	}
	if err := s.DeleteGroup(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if members, _ := s.ListMembers(ctx, g.ID); len(members) != 0 {
		t.Fatal("members not cascaded on group delete")
	}
}

func TestMessagesThreadsAttachmentsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, _ := s.CreateAccount(ctx, "me@example.com")
	tid, err := s.UpsertThread(ctx, acct.ID, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.UpsertThread(ctx, acct.ID, "thread-1"); again != tid {
		t.Fatalf("UpsertThread not idempotent: %d vs %d", again, tid)
	}
	t0 := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	first := Message{
		AccountID: acct.ID, SourceID: "m1", ThreadID: tid,
		From: "Captain <captain@boats.com>", To: "me@example.com", Cc: "crew@boats.com",
		Subject: "Hull survey", Date: "Mon, 2 Nov 2026 09:00:00 +0000", MessageIDHeader: "<a@boats.com>",
		InReplyTo: "<z@example.com>", References: "<y@example.com> <z@example.com>",
		ListUnsubscribe: "", AutoSubmitted: "no", Labels: []string{"INBOX", "UNREAD"},
		InternalDate: t0, BodyText: "The survey is booked for Thursday.",
		Attachments: []Attachment{{Name: "survey.pdf", MIMEType: "application/pdf", Size: 1234}},
	}
	id1, err := s.UpsertMessage(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	reply := Message{AccountID: acct.ID, SourceID: "m2", ThreadID: tid, From: "me@example.com",
		To: "captain@boats.com", Subject: "Re: Hull survey", FromMe: true, Labels: []string{"SENT"},
		InternalDate: t0.Add(2 * time.Hour), BodyText: "Thanks!"}
	if _, err := s.UpsertMessage(ctx, reply); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetMessage(ctx, id1)
	if err != nil {
		t.Fatal(err)
	}
	first.ID = id1
	if !reflect.DeepEqual(got, first) {
		t.Fatalf("GetMessage =\n%+v\nwant\n%+v", got, first)
	}
	if byGmail, _ := s.GetMessageBySourceID(ctx, acct.ID, "m1"); byGmail.ID != id1 {
		t.Fatalf("GetMessageBySourceID id = %d", byGmail.ID)
	}

	th, _ := s.GetThread(ctx, tid)
	if th.Subject != "Hull survey" || !th.LastMessageAt.Equal(t0.Add(2*time.Hour)) || th.SourceID != "thread-1" {
		t.Fatalf("thread = %+v", th)
	}

	// Re-upserting replaces fields and attachments without duplicating.
	first.BodyText = "Moved to Friday."
	first.Attachments = nil
	if id, _ := s.UpsertMessage(ctx, first); id != id1 {
		t.Fatalf("upsert changed id %d -> %d", id1, id)
	}
	msgs, err := s.ListThreadMessages(ctx, tid)
	if err != nil || len(msgs) != 2 || msgs[0].SourceID != "m1" || msgs[1].SourceID != "m2" {
		t.Fatalf("ListThreadMessages = %+v, %v", msgs, err)
	}
	if msgs[0].BodyText != "Moved to Friday." || len(msgs[0].Attachments) != 0 {
		t.Fatalf("after re-upsert = %+v", msgs[0])
	}
	if !msgs[1].FromMe || msgs[1].Draft || !msgs[1].HasLabel("SENT") || msgs[0].FromMe {
		t.Fatalf("reply lost from_me or its label: %+v", msgs[1])
	}

	flags := MessageFlags{FromMe: true, Draft: true, Labels: []string{"DRAFT"}}
	if err := s.UpdateMessageFlags(ctx, acct.ID, "m1", flags); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.GetMessage(ctx, id1); !m.FromMe || !m.Draft || !reflect.DeepEqual(m.Labels, []string{"DRAFT"}) {
		t.Fatalf("after UpdateMessageFlags = %+v", m)
	}
	if err := s.UpdateMessageFlags(ctx, acct.ID, "m1", MessageFlags{Labels: []string{"INBOX"}}); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.GetMessage(ctx, id1); m.FromMe || m.Draft || !reflect.DeepEqual(m.Labels, []string{"INBOX"}) {
		t.Fatalf("after clearing flags = %+v", m)
	}
	if err := s.UpdateMessageFlags(ctx, acct.ID, "nope", MessageFlags{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateMessageFlags(unknown) = %v, want ErrNotFound", err)
	}

	if ok, _ := s.HasMessage(ctx, acct.ID, "m2"); !ok {
		t.Fatal("HasMessage(m2) = false")
	}
	if err := s.DeleteMessage(ctx, acct.ID, "m2"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasMessage(ctx, acct.ID, "m2"); ok {
		t.Fatal("m2 still stored after delete")
	}
	if th, _ := s.GetThread(ctx, tid); !th.LastMessageAt.Equal(t0) {
		t.Fatalf("thread last_message_at not refreshed: %v", th.LastMessageAt)
	}
	if err := s.DeleteMessage(ctx, acct.ID, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing err = %v", err)
	}
}

func TestThreadStatusRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, _ := s.CreateAccount(ctx, "me@example.com")
	g, _ := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-01-01", DeadlineBusinessDays: 1})
	g2, _ := s.CreateGroup(ctx, Group{Name: "Other", StartDate: "2026-01-01"})
	tid, _ := s.UpsertThread(ctx, acct.ID, "t1")

	if err := s.AddThreadToGroup(ctx, tid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.AddThreadToGroup(ctx, tid, g.ID); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.ThreadGroupIDs(ctx, tid); !reflect.DeepEqual(ids, []int64{g.ID}) {
		t.Fatalf("ThreadGroupIDs = %v", ids)
	}
	if ids, _ := s.GroupThreadIDs(ctx, g.ID); !reflect.DeepEqual(ids, []int64{tid}) {
		t.Fatalf("GroupThreadIDs = %v", ids)
	}

	since := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	due := since.Add(24 * time.Hour)
	if err := s.SetThreadStatus(ctx, ThreadStatus{ThreadID: tid, GroupID: g.ID, Status: StatusNeedsReply,
		AwaitingSince: &since, DueAt: &due}); err != nil {
		t.Fatal(err)
	}
	ts, err := s.GetThreadStatus(ctx, tid, g.ID)
	if err != nil || ts.Status != StatusNeedsReply || !ts.AwaitingSince.Equal(since) || !ts.DueAt.Equal(due) {
		t.Fatalf("GetThreadStatus = %+v, %v", ts, err)
	}
	if err := s.SetThreadStatus(ctx, ThreadStatus{ThreadID: tid, GroupID: g.ID, Status: "bogus"}); err == nil {
		t.Fatal("bogus status accepted")
	}

	if err := s.Dismiss(ctx, tid, g.ID, "key:7", "handled by phone"); err != nil {
		t.Fatal(err)
	}
	ts, _ = s.GetThreadStatus(ctx, tid, g.ID)
	if ts.Status != StatusDismissed || ts.DismissedBy != "key:7" || ts.DismissNote != "handled by phone" || ts.DismissedAt == nil {
		t.Fatalf("after dismiss = %+v", ts)
	}
	if err := s.ClearDismissal(ctx, tid, g.ID); err != nil {
		t.Fatal(err)
	}
	ts, _ = s.GetThreadStatus(ctx, tid, g.ID)
	if ts.DismissedBy != "" || ts.DismissedAt != nil || ts.DismissNote != "" {
		t.Fatalf("after clear = %+v", ts)
	}
	if err := s.Dismiss(ctx, tid, g2.ID, "admin", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dismiss in unassociated group err = %v", err)
	}

	// Listing respects scope and status filters.
	list, _ := s.ListThreadStatuses(ctx, StatusFilter{Scope: AllGroups})
	if len(list) != 1 {
		t.Fatalf("all = %+v", list)
	}
	if list, _ := s.ListThreadStatuses(ctx, StatusFilter{Scope: GroupScope(g2.ID)}); len(list) != 0 {
		t.Fatalf("other-group scope = %+v", list)
	}
	if list, _ := s.ListThreadStatuses(ctx, StatusFilter{}); len(list) != 0 {
		t.Fatalf("zero scope = %+v", list)
	}
	if list, _ := s.ListThreadStatuses(ctx, StatusFilter{Scope: GroupScope(g.ID),
		Statuses: []Status{StatusWaitingOnThem}}); len(list) != 0 {
		t.Fatalf("status filter = %+v", list)
	}

	if err := s.RemoveThreadFromGroup(ctx, tid, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetThreadStatus(ctx, tid, g.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after remove err = %v", err)
	}
}

func TestAgentKeysRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	g1, _ := s.CreateGroup(ctx, Group{Name: "A", StartDate: "2026-01-01"})
	g2, _ := s.CreateGroup(ctx, Group{Name: "B", StartDate: "2026-01-01"})
	hash := HashToken("mb_secret")
	k, err := s.CreateAgentKey(ctx, "claude", hash, []int64{g1.ID})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAgentKeyByHash(ctx, HashToken("mb_secret"))
	if err != nil || got.ID != k.ID || got.Name != "claude" || got.Revoked() ||
		!reflect.DeepEqual(got.GroupIDs, []int64{g1.ID}) || !bytes.Equal(got.Hash, hash) {
		t.Fatalf("GetAgentKeyByHash = %+v, %v", got, err)
	}
	if _, err := s.GetAgentKeyByHash(ctx, HashToken("mb_other")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown hash err = %v", err)
	}
	if err := s.SetAgentKeyGroups(ctx, k.ID, []int64{g1.ID, g2.ID}); err != nil {
		t.Fatal(err)
	}
	used := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if err := s.TouchAgentKey(ctx, k.ID, used); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAgentKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	keys, _ := s.ListAgentKeys(ctx)
	if len(keys) != 1 || !keys[0].Revoked() || !keys[0].LastUsed.Equal(used) ||
		!reflect.DeepEqual(keys[0].GroupIDs, []int64{g1.ID, g2.ID}) {
		t.Fatalf("ListAgentKeys = %+v", keys)
	}
	if _, err := s.CreateAgentKey(ctx, "dup", hash, nil); err == nil {
		t.Fatal("duplicate hash accepted")
	}
}

func TestSettingsHolidaysSyncAuditRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)

	if tz, err := s.TimeZone(ctx); err != nil || tz != "" {
		t.Fatalf("unset TimeZone = %q, %v", tz, err)
	}
	if err := s.SetTimeZone(ctx, "Not/AZone"); err == nil {
		t.Fatal("invalid zone accepted")
	}
	if err := s.SetTimeZone(ctx, "America/Los_Angeles"); err != nil {
		t.Fatal(err)
	}
	if tz, _ := s.TimeZone(ctx); tz != "America/Los_Angeles" {
		t.Fatalf("TimeZone = %q", tz)
	}

	for _, h := range []Holiday{{"2026-12-25", "Christmas"}, {"2026-11-26", "Thanksgiving"}} {
		if err := s.AddHoliday(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddHoliday(ctx, Holiday{Date: "Dec 25"}); err == nil {
		t.Fatal("bad holiday date accepted")
	}
	hs, _ := s.ListHolidays(ctx)
	if !reflect.DeepEqual(hs, []Holiday{{"2026-11-26", "Thanksgiving"}, {"2026-12-25", "Christmas"}}) {
		t.Fatalf("holidays = %+v", hs)
	}
	if err := s.RemoveHoliday(ctx, "2026-11-26"); err != nil {
		t.Fatal(err)
	}

	acct, _ := s.CreateAccount(ctx, "me@example.com")
	if _, err := s.GetSyncState(ctx, acct.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unset sync state err = %v", err)
	}
	s.SetSyncCursor(ctx, acct.ID, "100")
	s.SetSyncCursor(ctx, acct.ID, "250")
	if st, err := s.GetSyncState(ctx, acct.ID); err != nil || st.Cursor != "250" {
		t.Fatalf("sync state = %+v, %v", st, err)
	}

	keyID := int64(3)
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if _, err := s.AppendAudit(ctx, AuditEntry{At: at, ActorKind: ActorAgent, KeyID: &keyID, ActorName: "claude",
		Action: "search", Args: `{"text":"hull"}`, Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendAudit(ctx, AuditEntry{ActorKind: ActorAdmin, Action: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	entries, _ := s.ListAudit(ctx, 0, 0)
	if len(entries) != 2 || entries[0].Action != "dismiss" || entries[1].KeyID == nil || *entries[1].KeyID != 3 ||
		!entries[1].At.Equal(at) || entries[1].Args != `{"text":"hull"}` {
		t.Fatalf("audit = %+v", entries)
	}
	if older, _ := s.ListAudit(ctx, entries[0].ID, 10); len(older) != 1 || older[0].Action != "search" {
		t.Fatalf("paged audit = %+v", older)
	}
}

func TestFTSSearch(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, _ := s.CreateAccount(ctx, "me@example.com")
	boat, _ := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-01-01"})
	tax, _ := s.CreateGroup(ctx, Group{Name: "Tax", StartDate: "2026-01-01"})
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	add := func(thread, gmailID, subject, body string, group int64, at time.Time) int64 {
		tid, err := s.UpsertThread(ctx, acct.ID, thread)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertMessage(ctx, Message{AccountID: acct.ID, SourceID: gmailID, ThreadID: tid,
			Subject: subject, BodyText: body, InternalDate: at}); err != nil {
			t.Fatal(err)
		}
		if err := s.AddThreadToGroup(ctx, tid, group); err != nil {
			t.Fatal(err)
		}
		return tid
	}
	boatThread := add("b1", "bm1", "Hull survey", "The surveyor checks the keel on Thursday.", boat.ID, t0)
	add("b2", "bm2", "Mooring invoice", "Invoice for the mooring is attached.", boat.ID, t0.Add(time.Hour))
	add("x1", "xm1", "Quarterly estimate", "Your invoice for tax prep is attached.", tax.ID, t0.Add(2*time.Hour))

	hits, err := s.Search(ctx, "invoice", AllGroups, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].Subject != "Quarterly estimate" || hits[1].Subject != "Mooring invoice" {
		t.Fatalf("unscoped hits = %+v", hits)
	}

	hits, _ = s.Search(ctx, "invoice", GroupScope(boat.ID), 0)
	if len(hits) != 1 || hits[0].Subject != "Mooring invoice" {
		t.Fatalf("boat-scoped hits = %+v", hits)
	}
	if hits, _ := s.Search(ctx, "invoice", Scope{}, 0); len(hits) != 0 {
		t.Fatalf("empty scope returned %+v", hits)
	}

	// Subject matches, snippets mark the hit, and case is folded.
	hits, _ = s.Search(ctx, "KEEL", GroupScope(boat.ID, tax.ID), 0)
	if len(hits) != 1 || hits[0].ThreadID != boatThread || hits[0].Snippet == "" ||
		!bytes.Contains([]byte(hits[0].Snippet), []byte("[keel]")) {
		t.Fatalf("keel hits = %+v", hits)
	}
	if hits, _ := s.Search(ctx, "survey", AllGroups, 0); len(hits) != 1 {
		t.Fatalf("subject hits = %+v", hits)
	}

	// The index follows updates and deletes.
	s.UpsertMessage(ctx, Message{AccountID: acct.ID, SourceID: "bm1", ThreadID: boatThread,
		Subject: "Hull survey", BodyText: "Rescheduled: rudder inspection.", InternalDate: t0})
	if hits, _ := s.Search(ctx, "keel", AllGroups, 0); len(hits) != 0 {
		t.Fatalf("stale FTS row after update: %+v", hits)
	}
	if hits, _ := s.Search(ctx, "rudder", AllGroups, 0); len(hits) != 1 {
		t.Fatalf("updated text not indexed: %+v", hits)
	}
	if err := s.DeleteMessage(ctx, acct.ID, "bm2"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search(ctx, "mooring", AllGroups, 0); len(hits) != 0 {
		t.Fatalf("FTS row survived delete: %+v", hits)
	}
}
