package agentapi

// gmail_link and unread for Gmail API and IMAP accounts (#0043).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// imapThreadEnv is newTestEnv plus an IMAP account with an overdue Boat
// thread whose first message is read (\Seen) and second unread.
type imapThreadEnv struct {
	*testEnv
	IMAPThread int64
}

func newIMAPThreadEnv(t *testing.T) *imapThreadEnv {
	t.Helper()
	ctx := context.Background()
	e := &imapThreadEnv{testEnv: newTestEnv(t)}
	st := e.St
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	acct, err := st.CreateIMAPAccount(ctx, "me@fastmail.com", store.IMAPSettings{
		Host: "imap.fastmail.com", Port: 993, Username: "me@fastmail.com", TLS: store.IMAPTLSImplicit,
	})
	must(err)
	src := "mid:<root@boatyard.com>"
	id, err := st.UpsertThread(ctx, acct.ID, src)
	must(err)
	arrived := testNow.Add(-72 * time.Hour)
	for i, m := range []store.Message{
		{SourceID: "mid:<root@boatyard.com>", Labels: []string{`\Seen`, `\Answered`}, InternalDate: arrived.Add(-time.Hour), BodyText: "Read already."},
		{SourceID: "mid:<next@boatyard.com>", Labels: []string{`\Flagged`}, InternalDate: arrived, BodyText: "Not read yet."},
	} {
		m.AccountID, m.ThreadID = acct.ID, id
		m.From, m.To, m.Subject = "Alice <alice@boatyard.com>", "me@fastmail.com", "Winter storage"
		if i == 1 {
			m.Subject = "Re: Winter storage"
		}
		_, err := st.UpsertMessage(ctx, m)
		must(err)
	}
	must(st.AddThreadToGroup(ctx, id, e.Boat.ID))
	due := testNow.Add(-24 * time.Hour)
	must(st.SetThreadStatus(ctx, store.ThreadStatus{
		ThreadID: id, GroupID: e.Boat.ID, Status: store.StatusNeedsReply, AwaitingSince: &arrived, DueAt: &due,
	}))
	e.IMAPThread = id
	return e
}

func TestOverdueGmailLinkOnlyForGmailAPI(t *testing.T) {
	e := newIMAPThreadEnv(t)
	var out overdueOut
	if res := callTool(t, e.session(t, tokBoat), "overdue", nil, &out); res.IsError {
		t.Fatalf("overdue: %s", resultText(res))
	}
	links := map[int64]string{}
	for _, it := range out.Threads {
		links[it.ThreadID] = it.GmailLink
	}
	if got, ok := links[e.BoatThread]; !ok || got != "https://mail.google.com/mail/u/me@example.com/#all/t-boat" {
		t.Errorf("Gmail API thread link = %q (listed %v)", got, ok)
	}
	if got, ok := links[e.IMAPThread]; !ok || got != "" {
		t.Errorf("IMAP thread link = %q (listed %v), want none", got, ok)
	}

	// Over REST the IMAP thread has no gmail_link field at all.
	srv := e.httpServer(t)
	code, body := rest(t, srv, http.MethodGet, "/api/overdue", tokBoat, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/overdue = %d %s", code, body)
	}
	var raw struct {
		Threads []map[string]json.RawMessage `json:"threads"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, th := range raw.Threads {
		var id int64
		json.Unmarshal(th["thread_id"], &id)
		_, has := th["gmail_link"]
		switch id {
		case e.IMAPThread:
			seen++
			if has {
				t.Errorf("IMAP thread has gmail_link %s", th["gmail_link"])
			}
		case e.BoatThread:
			seen++
			if !has {
				t.Error("Gmail API thread has no gmail_link")
			}
		}
	}
	if seen != 2 {
		t.Errorf("REST overdue listed %d of the 2 threads: %s", seen, body)
	}
	if bytes.Contains(body, []byte("fastmail.com/#all")) {
		t.Errorf("REST overdue has a Gmail link for the IMAP account: %s", body)
	}
}

func TestGetThreadUnreadPerProvider(t *testing.T) {
	e := newIMAPThreadEnv(t)
	cs := e.session(t, tokBoat)

	var im GetThreadOut
	if res := callTool(t, cs, "get_thread", map[string]any{"thread_id": e.IMAPThread}, &im); res.IsError {
		t.Fatal(resultText(res))
	}
	if len(im.Messages) != 2 {
		t.Fatalf("IMAP messages = %+v", im.Messages)
	}
	if im.Messages[0].Unread {
		t.Error(`IMAP message with \Seen reported unread`)
	}
	if !im.Messages[1].Unread {
		t.Error(`IMAP message without \Seen not reported unread`)
	}

	// Gmail API: UNREAD means unread; its absence means read.
	var gm GetThreadOut
	if res := callTool(t, cs, "get_thread", map[string]any{"thread_id": e.BoatThread}, &gm); res.IsError {
		t.Fatal(resultText(res))
	}
	if len(gm.Messages) != 1 || !gm.Messages[0].Unread {
		t.Errorf("Gmail API message with UNREAD = %+v", gm.Messages)
	}
	var sh GetThreadOut
	if res := callTool(t, cs, "get_thread", map[string]any{"thread_id": e.SharedThread}, &sh); res.IsError {
		t.Fatal(resultText(res))
	}
	for _, m := range sh.Messages {
		if m.Unread {
			t.Errorf("Gmail API message without UNREAD reported unread: %+v", m)
		}
	}
}
