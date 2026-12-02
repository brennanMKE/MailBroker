package e2e

// Issue 0037: the IMAP path end to end. An in-process IMAP server (INBOX and
// Sent), an IMAP account added as the web admin adds one (the store row plus
// the app password in the secrets store), and the real Runner, sync, store
// and agent API assembled by app.New.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/app"
	"github.com/brennanMKE/mailbroker/internal/imapsrc/imaptest"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

const imapPass = "e2e-app-password-0037"

// imapMail is the test's own connection to the in-process server, used to
// deliver mail (APPEND) and to read flags (EXAMINE). It is separate from
// MailBroker, whose commands the server sees on their own connections.
type imapMail struct {
	t   *testing.T
	srv *imaptest.Server
}

func (m imapMail) dial() *imapclient.Client {
	m.t.Helper()
	c, err := imapclient.DialTLS(fmt.Sprintf("%s:%d", m.srv.Host, m.srv.Port),
		&imapclient.Options{TLSConfig: m.srv.ClientTLS})
	if err != nil {
		m.t.Fatal(err)
	}
	if err := c.Login(me, imapPass).Wait(); err != nil {
		m.t.Fatal(err)
	}
	return c
}

// mail is one message the test delivers.
type mail struct {
	box, messageID, inReplyTo, from, to, subject, body string
	date                                               time.Time
	flags                                              []imap.Flag
}

func (m imapMail) deliver(msgs ...mail) {
	m.t.Helper()
	c := m.dial()
	defer c.Close()
	for _, x := range msgs {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Message-ID: <%s>\r\n", x.messageID)
		if x.inReplyTo != "" {
			fmt.Fprintf(&sb, "In-Reply-To: <%s>\r\nReferences: <%s>\r\n", x.inReplyTo, x.inReplyTo)
		}
		fmt.Fprintf(&sb, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\n", x.from, x.to, x.subject,
			x.date.Format(time.RFC1123Z))
		fmt.Fprintf(&sb, "MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", x.body)
		raw := sb.String()
		cmd := c.Append(x.box, int64(len(raw)), &imap.AppendOptions{Time: x.date, Flags: x.flags})
		if _, err := cmd.Write([]byte(raw)); err != nil {
			m.t.Fatal(err)
		}
		if err := cmd.Close(); err != nil {
			m.t.Fatal(err)
		}
		if _, err := cmd.Wait(); err != nil {
			m.t.Fatalf("append %s: %v", x.messageID, err)
		}
	}
}

// flags returns every message's flags, sorted, keyed by "mailbox/uid".
// EXAMINE is read-only, so reading them changes nothing.
func (m imapMail) flags() map[string][]imap.Flag {
	m.t.Helper()
	c := m.dial()
	defer c.Close()
	out := map[string][]imap.Flag{}
	for _, box := range []string{"INBOX", "Sent"} {
		sel, err := c.Select(box, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			m.t.Fatal(err)
		}
		if sel.NumMessages == 0 {
			continue
		}
		var all imap.SeqSet
		all.AddRange(1, 0) // 1:*
		bufs, err := c.Fetch(all, &imap.FetchOptions{UID: true, Flags: true}).Collect()
		if err != nil {
			m.t.Fatal(err)
		}
		for _, b := range bufs {
			f := slices.Clone(b.Flags)
			slices.Sort(f) // imapmemserver keeps flags in a map
			out[fmt.Sprintf("%s/%d", box, b.UID)] = f
		}
	}
	return out
}

func newIMAPHarness(t *testing.T) (*harness, imapMail, *secrets.Memory) {
	t.Helper()
	h := &harness{t: t, tick: make(chan time.Time), passes: make(chan error, 8)}
	h.setNow(day(11, 23, 15))
	srv := imaptest.NewServer(t, imaptest.Options{Username: me, Password: imapPass,
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}, {Name: "Sent", Attrs: []imap.MailboxAttr{imap.MailboxAttrSent}}}})

	sec := secrets.NewMemory()
	// No Google OAuth client: an IMAP-only server.
	a, err := app.New(context.Background(), app.Config{
		Secrets:       sec,
		DBPath:        filepath.Join(t.TempDir(), "mailbroker.db"),
		IMAPTLSConfig: srv.ClientTLS,
		AgentOptions:  []agentapi.Option{agentapi.WithClock(func() time.Time { return *h.now.Load() })},
		Logf:          t.Logf,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h.app = a
	t.Cleanup(func() { a.Close() })
	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return h.tick, func() {} }
	a.Runner.OnPass = func(_ store.Account, _ mbsync.IncrementalResult, err error) { h.passes <- err }
	h.api = httptest.NewServer(a.Agent)
	t.Cleanup(h.api.Close)
	return h, imapMail{t: t, srv: srv}, sec
}

// rest calls the agent REST API as token and returns the status code,
// decoding a 200 body into out.
func (h *harness) rest(token, path string, out any) int {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.api.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK && out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			h.t.Fatalf("decode %s: %v", path, err)
		}
	}
	return res.StatusCode
}

// TestEndToEndIMAP follows a client thread from an IMAP server through the
// Runner's backfill and polling, status recompute and the agent tools, and
// checks that the run changes no flag in the mailbox.
func TestEndToEndIMAP(t *testing.T) {
	start := time.Now()
	ctx := context.Background()
	h, mbox, sec := newIMAPHarness(t)
	st := h.app.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	mbox.deliver(
		// Mon 23 Nov 10:00: the boatyard asks; unread. Due Tue 24 Nov 10:00.
		mail{box: "INBOX", messageID: "hull1@boatyard.com", from: "Alice <alice@boatyard.com>", to: me,
			subject: "Hull survey", body: "The surveyor found a soft spot near the keel. Can we haul out Friday?",
			date: day(11, 23, 10)},
		// Tue 24 Nov: the accountant writes, already read; only Taxes covers it.
		mail{box: "INBOX", messageID: "est1@cpa.example", from: "Bob <bob@cpa.example>", to: me,
			subject: "Quarterly estimate", body: "Your quarterly estimate is due.",
			date: day(11, 24, 9), flags: []imap.Flag{imap.FlagSeen}},
		// Outside every group, flagged; a coarse search hit must not store it.
		mail{box: "INBOX", messageID: "news1@notboatyard.com", from: "news@notboatyard.com", to: me,
			subject: "Newsletter", body: "Deals on boat shoes.", date: day(11, 24, 12),
			flags: []imap.Flag{imap.FlagFlagged}},
		// An old message of mine in Sent, read, to someone outside the groups.
		mail{box: "Sent", messageID: "old1@mine.com", from: me, to: "friend@elsewhere.net",
			subject: "Lunch", body: "Lunch Thursday?", date: day(11, 20, 12), flags: []imap.Flag{imap.FlagSeen}},
	)
	before := mbox.flags()
	if len(before) != 4 || slices.Contains(before["INBOX/1"], imap.FlagSeen) {
		t.Fatalf("seeded flags = %v", before)
	}

	// Admin setup, as the web UI does it: time zone, the IMAP account (row
	// plus Keychain password, as admin's add-account handler saves it),
	// groups and keys.
	must(st.SetTimeZone(ctx, "UTC"))
	must(secrets.SaveIMAPPassword(sec, me, imapPass))
	acct, err := st.CreateIMAPAccount(ctx, me, store.IMAPSettings{
		Host: mbox.srv.Host, Port: mbox.srv.Port, Username: me, TLS: store.IMAPTLSImplicit})
	must(err)
	if acct.Provider != mailsrc.ProviderIMAP {
		t.Fatalf("account provider = %q", acct.Provider)
	}
	boat, err := st.CreateGroup(ctx, store.Group{Name: "Boat Project", StartDate: "2026-11-01", DeadlineBusinessDays: 1})
	must(err)
	_, err = st.AddMember(ctx, boat.ID, store.MemberDomain, "boatyard.com")
	must(err)
	tax, err := st.CreateGroup(ctx, store.Group{Name: "Taxes", StartDate: "2026-11-01", DeadlineBusinessDays: 2})
	must(err)
	_, err = st.AddMember(ctx, tax.ID, store.MemberAddress, "bob@cpa.example")
	must(err)
	_, err = st.CreateAgentKey(ctx, "boat-agent", store.HashToken(tokBoat), []int64{boat.ID})
	must(err)
	_, err = st.CreateAgentKey(ctx, "tax-agent", store.HashToken(tokTax), []int64{tax.ID})
	must(err)

	// checkFlags fails if any message's flags differ from the last check.
	checkFlags := func(when string) {
		t.Helper()
		now := mbox.flags()
		for k, f := range before {
			if !slices.Equal(now[k], f) {
				t.Errorf("%s: flags of %s changed from %v to %v", when, k, f, now[k])
			}
		}
		for k := range now {
			if _, ok := before[k]; !ok {
				t.Errorf("%s: unexpected message %s", when, k)
			}
		}
	}

	// Backfill: the Runner's first pass.
	must(h.app.Start(ctx))
	h.waitPass()
	checkFlags("after backfill")
	if a, err := st.GetAccount(ctx, acct.ID); err != nil || a.State != store.AccountConnected {
		t.Fatalf("account after backfill: %+v, %v", a, err)
	}
	for _, id := range []string{"msgid:news1@notboatyard.com", "msgid:old1@mine.com"} {
		if _, err := st.GetThreadBySourceID(ctx, acct.ID, id); err == nil {
			t.Errorf("%s was stored; it matches no group", id)
		}
	}

	boatAgent := h.session(tokBoat)
	taxAgent := h.session(tokTax)

	// 1. Alice's message needs a reply but isn't due yet (Mon 15:00).
	od := overdue(t, boatAgent, map[string]any{"include_due_soon": true})
	if len(od.Threads) != 1 {
		t.Fatalf("due soon after backfill = %+v, want the hull survey", od.Threads)
	}
	threadID := od.Threads[0].ThreadID
	if it := od.Threads[0]; it.Subject != "Hull survey" || it.Group != "Boat Project" || it.Overdue ||
		!it.DueAt.Equal(day(11, 24, 10)) || it.Waiting.Address != "alice@boatyard.com" ||
		!strings.Contains(it.Excerpt, "soft spot") {
		t.Errorf("due-soon item = %+v", it)
	}
	if len(od.AccountsNeedingReconnect) != 0 {
		t.Errorf("accounts needing reconnect = %+v", od.AccountsNeedingReconnect)
	}
	if od := overdue(t, boatAgent, nil); len(od.Threads) != 0 {
		t.Errorf("overdue before the deadline = %+v, want none", od.Threads)
	}
	th, status := threadStatus(t, boatAgent, threadID)
	if status != "needs_reply" || len(th.Messages) != 1 || th.Messages[0].FromMe ||
		!strings.Contains(th.Messages[0].Text, "haul out Friday") {
		t.Errorf("get_thread after backfill: status %s, %+v", status, th)
	}
	if stored, err := st.GetThread(ctx, threadID); err != nil || stored.SourceID != "msgid:hull1@boatyard.com" {
		t.Errorf("stored thread = %+v, %v; want source ID msgid:hull1@boatyard.com", stored, err)
	}

	// 2. Past the deadline: Wed 25 Nov 15:00 is one whole business day late.
	h.setNow(day(11, 25, 15))
	od = overdue(t, boatAgent, nil)
	if len(od.Threads) != 1 || od.Threads[0].ThreadID != threadID || !od.Threads[0].Overdue ||
		od.Threads[0].OverdueBusinessDays != 1 {
		t.Fatalf("overdue after the deadline = %+v", od.Threads)
	}

	// 3. I reply (saved to Sent); the next poll picks it up.
	reply := mail{box: "Sent", messageID: "reply1@mine.com", inReplyTo: "hull1@boatyard.com",
		from: me, to: "Alice <alice@boatyard.com>", subject: "Re: Hull survey",
		body: "Friday works. See you at 8.", date: day(11, 25, 16), flags: []imap.Flag{imap.FlagSeen}}
	mbox.deliver(reply)
	before = mbox.flags()
	h.setNow(day(11, 25, 17))
	h.syncNow()
	checkFlags("after my reply")
	if od := overdue(t, boatAgent, map[string]any{"include_due_soon": true}); len(od.Threads) != 0 {
		t.Errorf("overdue after my reply = %+v, want none", od.Threads)
	}
	th, status = threadStatus(t, boatAgent, threadID)
	if status != "waiting_on_them" || len(th.Messages) != 2 || !th.Messages[1].FromMe ||
		!strings.Contains(th.Messages[1].Text, "Friday works") {
		t.Errorf("get_thread after my reply: status %s, %+v", status, th.Messages)
	}

	// 4. Alice answers into the same thread (Fri 27 Nov 09:00, due Mon 30
	// Nov 09:00), unread in the inbox.
	mbox.deliver(mail{box: "INBOX", messageID: "hull2@boatyard.com", inReplyTo: "reply1@mine.com",
		from: "Alice <alice@boatyard.com>", to: me, subject: "Re: Hull survey",
		body: "One more thing: bring the keel drawings.", date: day(11, 27, 9)})
	before = mbox.flags()
	h.setNow(day(11, 27, 12))
	h.syncNow()
	checkFlags("after Alice's second message")
	th, status = threadStatus(t, boatAgent, threadID)
	if status != "needs_reply" || len(th.Messages) != 3 {
		t.Errorf("get_thread after Alice's second message: status %s, %d messages", status, len(th.Messages))
	}
	if od := overdue(t, boatAgent, nil); len(od.Threads) != 0 {
		t.Errorf("overdue before the new deadline = %+v, want none", od.Threads)
	}
	h.setNow(day(12, 1, 15))
	od = overdue(t, boatAgent, nil)
	if len(od.Threads) != 1 || od.Threads[0].ThreadID != threadID || od.Threads[0].OverdueBusinessDays != 1 ||
		!strings.Contains(od.Threads[0].Excerpt, "keel drawings") {
		t.Errorf("overdue after the new deadline = %+v", od.Threads)
	}

	// 5. Search finds the message, over MCP and REST.
	var sr searchOut
	mustCall(t, boatAgent, "search", map[string]any{"text": "keel drawings"}, &sr)
	if len(sr.Hits) == 0 || sr.Hits[0].ThreadID != threadID {
		t.Errorf("boat search for keel drawings = %+v, want thread %d", sr.Hits, threadID)
	}
	sr = searchOut{}
	if code := h.rest(tokBoat, "/api/search?text=surveyor", &sr); code != http.StatusOK ||
		len(sr.Hits) != 1 || sr.Hits[0].ThreadID != threadID {
		t.Errorf("boat REST search for surveyor: %d %+v", code, sr.Hits)
	}
	if code := h.rest(tokBoat, fmt.Sprintf("/api/threads/%d", threadID), nil); code != http.StatusOK {
		t.Errorf("boat REST get thread = %d, want 200", code)
	}

	// 6. The Taxes key sees none of it: 404 for the thread, no search hits.
	if code := h.rest(tokTax, fmt.Sprintf("/api/threads/%d", threadID), nil); code != http.StatusNotFound {
		t.Errorf("tax REST get boat thread = %d, want 404", code)
	}
	if msg := call(t, taxAgent, "get_thread", map[string]any{"thread_id": threadID}, nil); msg == "" {
		t.Error("tax key could read the boat thread over MCP")
	} else if strings.Contains(msg, "Boat") {
		t.Errorf("tax get_thread error names the group: %q", msg)
	}
	sr = searchOut{}
	mustCall(t, taxAgent, "search", map[string]any{"text": "keel"}, &sr)
	if len(sr.Hits) != 0 {
		t.Errorf("tax search for keel = %+v, want nothing", sr.Hits)
	}
	var gs groupsOut
	mustCall(t, taxAgent, "list_groups", nil, &gs)
	if len(gs.Groups) != 1 || gs.Groups[0].Name != "Taxes" || gs.Groups[0].Threads != 1 {
		t.Errorf("tax list_groups = %+v, want only Taxes with one thread", gs.Groups)
	}
	if od := overdue(t, taxAgent, map[string]any{"include_due_soon": true}); len(od.Threads) != 1 ||
		od.Threads[0].Subject != "Quarterly estimate" {
		t.Errorf("tax overdue = %+v, want only the quarterly estimate", od.Threads)
	}

	// 7. No flag changed: the unread messages are still unread, and every
	// flag is as delivered.
	checkFlags("at the end")
	end := mbox.flags()
	for k, f := range end {
		if strings.HasPrefix(k, "INBOX/") && slices.Contains(f, imap.FlagSeen) != (k == "INBOX/2") {
			t.Errorf("%s flags = %v; only INBOX/2 was delivered read", k, f)
		}
	}

	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("IMAP end-to-end test took %v, want under 10s", d)
	}
}
