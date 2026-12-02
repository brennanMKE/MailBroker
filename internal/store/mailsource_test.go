package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// TestMailSourceMigrationKeepsGmailRows builds a database as the Gmail-only
// releases left it (every migration before 1500), stores Gmail rows with the
// old columns, then opens it with 1500 applied: the IDs carry over as source
// IDs, SENT and DRAFT labels become from_me and draft, the account is a
// Gmail API account, and the history ID is the sync cursor.
func TestMailSourceMigrationKeepsGmailRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	key := newKey(t)

	migrationFilter = func(v int) bool { return v < 1500 }
	old, err := Open(ctx, path, key)
	migrationFilter = nil
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO accounts(id, email, created_at) VALUES (1, 'me@gmail.com', 0)`,
		`INSERT INTO threads(id, account_id, gmail_id) VALUES (10, 1, 'gthread')`,
		`INSERT INTO messages(id, account_id, gmail_id, thread_id, labels, internal_date)
			VALUES (100, 1, 'g-in', 10, '["INBOX","UNREAD"]', 1)`,
		`INSERT INTO messages(id, account_id, gmail_id, thread_id, labels, internal_date)
			VALUES (101, 1, 'g-sent', 10, '["SENT"]', 2)`,
		`INSERT INTO messages(id, account_id, gmail_id, thread_id, labels, internal_date)
			VALUES (102, 1, 'g-draft', 10, '["DRAFT"]', 3)`,
		`INSERT INTO sync_state(account_id, history_id, updated_at) VALUES (1, '4242', 0)`,
		`INSERT INTO groups(id, name, start_date, created_at) VALUES (5, 'Boat', '2026-09-01', 0)`,
		`INSERT INTO backfill_progress(account_id, group_id, start_date, members_key, started_at, updated_at)
			VALUES (1, 5, '2026-09-01', 'k', 0, 0)`,
		`INSERT INTO backfill_threads(account_id, group_id, gmail_thread_id) VALUES (1, 5, 'gthread')`,
	} {
		if _, err := old.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if v, _ := old.SchemaVersion(ctx); v >= 1500 {
		t.Fatalf("old database already at %d", v)
	}
	old.Close()

	s, err := Open(ctx, path, key)
	if err != nil {
		t.Fatalf("reopen with 1500: %v", err)
	}
	defer s.Close()

	acct, err := s.GetAccount(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if acct.Provider != mailsrc.ProviderGmailAPI || acct.IMAP != (IMAPSettings{}) {
		t.Errorf("migrated account = %+v, want a Gmail API account without IMAP settings", acct)
	}
	th, err := s.GetThreadBySourceID(ctx, 1, "gthread")
	if err != nil || th.ID != 10 {
		t.Fatalf("thread by source ID = %+v, %v", th, err)
	}
	want := map[string][2]bool{"g-in": {false, false}, "g-sent": {true, false}, "g-draft": {false, true}}
	for id, w := range want {
		m, err := s.GetMessageBySourceID(ctx, 1, id)
		if err != nil {
			t.Fatalf("message %s: %v", id, err)
		}
		if m.FromMe != w[0] || m.Draft != w[1] {
			t.Errorf("message %s: from_me %v draft %v, want %v %v", id, m.FromMe, m.Draft, w[0], w[1])
		}
	}
	if m, _ := s.GetMessageBySourceID(ctx, 1, "g-in"); !m.HasLabel("UNREAD") {
		t.Errorf("labels not kept: %v", m.Labels)
	}
	if ss, err := s.GetSyncState(ctx, 1); err != nil || ss.Cursor != "4242" {
		t.Errorf("sync state = %+v, %v; want cursor 4242", ss, err)
	}
	if done, err := s.BackfillThreadsDone(ctx, 1, 5); err != nil || !done["gthread"] {
		t.Errorf("backfill threads = %v, %v", done, err)
	}
}

func TestIMAPAccountSettings(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	cfg := IMAPSettings{Host: "imap.fastmail.com", Port: 993, Username: "me@fastmail.com", TLS: IMAPTLSImplicit}
	a, err := s.CreateIMAPAccount(ctx, "me@fastmail.com", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != mailsrc.ProviderIMAP || a.IMAP != cfg || a.State != AccountConnected {
		t.Fatalf("IMAP account = %+v", a)
	}

	cfg.Port, cfg.TLS = 143, IMAPTLSStartTLS
	if err := s.SetIMAPSettings(ctx, a.ID, cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetAccount(ctx, a.ID); got.IMAP != cfg {
		t.Fatalf("after SetIMAPSettings = %+v", got.IMAP)
	}

	for _, bad := range []IMAPSettings{
		{Port: 993, Username: "u", TLS: IMAPTLSImplicit},              // no host
		{Host: "h", Port: 0, Username: "u", TLS: IMAPTLSImplicit},     // no port
		{Host: "h", Port: 993, TLS: IMAPTLSImplicit},                  // no username
		{Host: "h", Port: 143, Username: "u", TLS: "none"},            // plaintext
		{Host: "h", Port: 70000, Username: "u", TLS: IMAPTLSStartTLS}, // port range
	} {
		if _, err := s.CreateIMAPAccount(ctx, "x@example.com", bad); err == nil {
			t.Errorf("CreateIMAPAccount(%+v) succeeded", bad)
		}
	}

	g, err := s.CreateAccount(ctx, "me@gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	if g.Provider != mailsrc.ProviderGmailAPI {
		t.Fatalf("CreateAccount provider = %q", g.Provider)
	}
	if err := s.SetIMAPSettings(ctx, g.ID, cfg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetIMAPSettings on a Gmail account = %v, want ErrNotFound", err)
	}
}
