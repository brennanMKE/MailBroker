package app

import (
	"context"
	"errors"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/imapsrc"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func TestIMAPAccountGetsIMAPSource(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t, nil)
	acct, err := a.Store.CreateIMAPAccount(ctx, "me@example.com", store.IMAPSettings{
		Host: "imap.example.com", Port: 993, Username: "me@example.com", TLS: store.IMAPTLSImplicit})
	if err != nil {
		t.Fatal(err)
	}

	// The app's SourceFunc picks IMAP by provider; without a stored app
	// password the account needs reconnecting.
	if _, err := a.Syncer.Source(ctx, acct); !errors.Is(err, mailsrc.ErrReauth) {
		t.Errorf("no password: %v, want ErrReauth", err)
	}

	sec := secrets.NewMemory()
	if err := secrets.SaveIMAPPassword(sec, acct.Email, "app-pass"); err != nil {
		t.Fatal(err)
	}
	src, err := imapSource(ctx, a.Store, sec, acct, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*imapsrc.Source); !ok {
		t.Fatalf("source = %T, want *imapsrc.Source", src)
	}
	if _, ok := src.(mailsrc.ThreadMerger); !ok {
		t.Error("IMAP source does not report thread merges")
	}

	// Known lists the stored messages with their thread IDs.
	tid, err := a.Store.UpsertThread(ctx, acct.ID, "msgid:a1@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.UpsertMessage(ctx, store.Message{AccountID: acct.ID, SourceID: "mid:a1@x", ThreadID: tid,
		MessageIDHeader: "<a1@x>", References: "<a0@x>"}); err != nil {
		t.Fatal(err)
	}
	known, err := knownMessages(a.Store, acct.ID)(ctx)
	if err != nil || len(known) != 1 || known[0].ID != "mid:a1@x" || known[0].ThreadID != "msgid:a1@x" || known[0].References != "<a0@x>" {
		t.Errorf("known = %+v, %v", known, err)
	}
}
