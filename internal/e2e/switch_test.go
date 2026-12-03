package e2e

// Issue 0038: an account an older version read through the Gmail API is
// switched to IMAP from the Accounts page. The store starts as the Gmail API
// source left it (Gmail message and thread IDs, Gmail labels, a send-as
// alias, a history cursor, statuses including a dismissal); the IMAP server
// holds the same messages by Message-ID. After the switch and the IMAP
// re-sync, every thread keeps its internal ID, groups, status and
// dismissal, and the agent keys see exactly what they saw before.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/app"
	"github.com/brennanMKE/mailbroker/internal/imapsrc/imaptest"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

const (
	switchAgentPort = 18125
	switchAdminPort = 18126
	alias           = "skipper@mine-alias.com"
)

// legacyMsg is a message as the Gmail API source stored it.
type legacyMsg struct {
	gmailID, messageID, from, to, subject, body string
	date                                        time.Time
	fromMe                                      bool
	labels                                      []string
}

func TestSwitchGmailAPIAccountToIMAP(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// The server: the agent API, the admin and the IMAP server.
	h := &harness{t: t, tick: make(chan time.Time), passes: make(chan error, 8)}
	h.setNow(day(11, 25, 15))
	srv := imaptest.NewServer(t, imaptest.Options{Username: me, Password: imapPass,
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}, {Name: "Sent", Attrs: []imap.MailboxAttr{imap.MailboxAttrSent}}}})
	mbox := imapMail{t: t, srv: srv}
	sec := secrets.NewMemory()
	a, err := app.New(ctx, app.Config{
		Secrets:       sec,
		DBPath:        filepath.Join(t.TempDir(), "mailbroker.db"),
		IMAPTLSConfig: srv.ClientTLS,
		AgentPort:     switchAgentPort,
		AdminPort:     switchAdminPort,
		AdminAuth:     admintest.Allow(),
		AgentOptions:  []agentapi.Option{agentapi.WithClock(func() time.Time { return *h.now.Load() })},
		Logf:          t.Logf,
	})
	must(err)
	h.app = a
	t.Cleanup(func() { a.Close() })
	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return h.tick, func() {} }
	a.Runner.OnPass = func(_ store.Account, _ mbsync.IncrementalResult, err error) { h.passes <- err }
	h.api = httptest.NewServer(a.Agent)
	t.Cleanup(h.api.Close)
	st := a.Store

	// What the Gmail API source left: the account, its OAuth token, a
	// send-as alias, groups, keys and four threads.
	must(st.SetTimeZone(ctx, "UTC"))
	acct, err := st.CreateAccount(ctx, me)
	must(err)
	if acct.Provider != mailsrc.ProviderGmailAPI {
		t.Fatalf("legacy provider %q", acct.Provider)
	}
	must(sec.Set("gmail-token/"+me, []byte(`{"refresh_token":"legacy"}`)))
	must(st.SetAccountAliases(ctx, acct.ID, []string{alias}))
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

	legacyThread := func(gmailThreadID string, group int64, msgs ...legacyMsg) int64 {
		t.Helper()
		id, err := st.UpsertThread(ctx, acct.ID, gmailThreadID)
		must(err)
		for _, m := range msgs {
			_, err := st.UpsertMessage(ctx, store.Message{AccountID: acct.ID, SourceID: m.gmailID, ThreadID: id,
				From: m.from, To: m.to, Subject: m.subject, MessageIDHeader: "<" + m.messageID + ">",
				FromMe: m.fromMe, Labels: m.labels, InternalDate: m.date, BodyText: m.body})
			must(err)
		}
		must(st.AddThreadToGroup(ctx, id, group))
		return id
	}
	// needs_reply: Alice wrote to my send-as alias.
	hull := legacyThread("18c2f0a1b2c3d4e5", boat.ID, legacyMsg{gmailID: "18c2f0a1b2c3d4e5", messageID: "hull1@boatyard.com",
		from: "Alice <alice@boatyard.com>", to: alias, subject: "Hull survey", body: "Can we haul out Friday?",
		date: day(11, 23, 10), labels: []string{"INBOX", "UNREAD"}})
	// Dismissed ("no reply needed") by an agent.
	mooring := legacyThread("18c2f0a1b2c3d4f0", boat.ID, legacyMsg{gmailID: "18c2f0a1b2c3d4f0", messageID: "moor1@boatyard.com",
		from: "Alice <alice@boatyard.com>", to: me, subject: "Mooring fees", body: "Your mooring fee is due.",
		date: day(11, 20, 9), labels: []string{"INBOX"}})
	// done: not addressed to me. Only the Gmail API ever had it; it isn't
	// on the IMAP server.
	paint := legacyThread("18c2f0a1b2c3d500", boat.ID, legacyMsg{gmailID: "18c2f0a1b2c3d500", messageID: "paint1@boatyard.com",
		from: "Alice <alice@boatyard.com>", to: "crew@boatyard.com", subject: "Paint", body: "FYI: antifouling on Monday.",
		date: day(11, 21, 9), labels: []string{"INBOX"}})
	// waiting_on_them: I answered Bob.
	estimate := legacyThread("18c2f0a1b2c3d510", tax.ID,
		legacyMsg{gmailID: "18c2f0a1b2c3d510", messageID: "est1@cpa.example", from: "Bob <bob@cpa.example>", to: me,
			subject: "Quarterly estimate", body: "Your quarterly estimate is due.", date: day(11, 24, 9), labels: []string{"INBOX"}},
		legacyMsg{gmailID: "18c2f0a1b2c3d511", messageID: "est2@mine.com", from: me, to: "Bob <bob@cpa.example>",
			subject: "Re: Quarterly estimate", body: "Paid today.", date: day(11, 24, 12), fromMe: true, labels: []string{"SENT"}})
	all := []int64{hull, mooring, paint, estimate}
	must(mbsync.RecomputeStatus(ctx, st, all))
	must(mbsync.DismissThread(ctx, st, mooring, boat.ID, "agent:boat-agent", "Paid at the dock"))
	must(st.SetSyncCursor(ctx, acct.ID, "123456")) // a Gmail history ID
	_, err = st.StartBackfill(ctx, acct.ID, boat.ID, "2026-11-01", "gmail")
	must(err)
	must(st.CompleteBackfill(ctx, acct.ID, boat.ID))

	type statusKey struct{ thread, group int64 }
	statuses := func() map[statusKey]store.ThreadStatus {
		t.Helper()
		out := map[statusKey]store.ThreadStatus{}
		for _, g := range []int64{boat.ID, tax.ID} {
			sts, err := st.ListThreadStatuses(ctx, store.StatusFilter{Scope: store.GroupScope(g)})
			must(err)
			for _, s := range sts {
				out[statusKey{s.ThreadID, s.GroupID}] = s
			}
		}
		return out
	}
	before := statuses()
	wantStatus := map[statusKey]store.Status{
		{hull, boat.ID}: store.StatusNeedsReply, {mooring, boat.ID}: store.StatusDismissed,
		{paint, boat.ID}: store.StatusDone, {estimate, tax.ID}: store.StatusWaitingOnThem,
	}
	if len(before) != len(wantStatus) {
		t.Fatalf("statuses before = %+v", before)
	}
	for k, w := range wantStatus {
		if before[k].Status != w {
			t.Fatalf("thread %d in group %d before the switch: %s, want %s", k.thread, k.group, before[k].Status, w)
		}
	}

	// 1. The server starts with the Gmail API account: no failure; the
	// account stops syncing, and its stored mail stays readable.
	must(a.Start(ctx))
	select {
	case err := <-h.passes:
		if !errors.Is(err, mailsrc.ErrReauth) || !errors.Is(err, app.ErrGmailAPIRemoved) {
			t.Fatalf("first pass of the Gmail API account: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no pass for the Gmail API account")
	}
	got, err := st.GetAccount(ctx, acct.ID)
	must(err)
	if got.State != store.AccountNeedsReconnect || !strings.Contains(got.LastError, "Switch to IMAP") {
		t.Fatalf("Gmail API account after start: %s %q", got.State, got.LastError)
	}
	for deadline := time.Now().Add(2 * time.Second); a.Runner.Running(acct.ID); {
		if time.Now().After(deadline) {
			t.Fatal("the Gmail API account's loop is still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
	boatAgent := h.session(tokBoat)
	taxAgent := h.session(tokTax)
	if th, status := threadStatus(t, boatAgent, hull); status != "needs_reply" || len(th.Messages) != 1 {
		t.Fatalf("before the switch, hull thread: %s %+v", status, th)
	}
	od := overdue(t, boatAgent, nil)
	if len(od.AccountsNeedingReconnect) != 1 || od.AccountsNeedingReconnect[0].Email != me {
		t.Errorf("accounts needing reconnect = %+v", od.AccountsNeedingReconnect)
	}

	// 2. The IMAP server has the same mail (not the paint FYI) and one new
	// message from Alice in the hull thread.
	mbox.deliver(
		mail{box: "INBOX", messageID: "hull1@boatyard.com", from: "Alice <alice@boatyard.com>", to: alias,
			subject: "Hull survey", body: "Can we haul out Friday?", date: day(11, 23, 10)},
		mail{box: "INBOX", messageID: "moor1@boatyard.com", from: "Alice <alice@boatyard.com>", to: me,
			subject: "Mooring fees", body: "Your mooring fee is due.", date: day(11, 20, 9), flags: []imap.Flag{imap.FlagSeen}},
		mail{box: "INBOX", messageID: "est1@cpa.example", from: "Bob <bob@cpa.example>", to: me,
			subject: "Quarterly estimate", body: "Your quarterly estimate is due.", date: day(11, 24, 9), flags: []imap.Flag{imap.FlagSeen}},
		mail{box: "Sent", messageID: "est2@mine.com", inReplyTo: "est1@cpa.example", from: me, to: "Bob <bob@cpa.example>",
			subject: "Re: Quarterly estimate", body: "Paid today.", date: day(11, 24, 12), flags: []imap.Flag{imap.FlagSeen}},
		mail{box: "INBOX", messageID: "hull2@boatyard.com", inReplyTo: "hull1@boatyard.com", from: "Alice <alice@boatyard.com>",
			to: alias, subject: "Re: Hull survey", body: "Also: bring the keel drawings.", date: day(11, 25, 9)},
	)

	// 3. Switch to IMAP on the Accounts page, as the browser does.
	adm := a.AdminHandler()
	origin := "http://localhost:" + strconv.Itoa(switchAdminPort)
	session := admintest.Login(t, adm, "localhost:"+strconv.Itoa(switchAdminPort))
	page := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/admin/accounts", nil)
	req.Host = "localhost:" + strconv.Itoa(switchAdminPort)
	req.AddCookie(session)
	adm.ServeHTTP(page, req)
	action := "/admin/accounts/" + strconv.FormatInt(acct.ID, 10) + "/switch-imap"
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="`+action+`"`) {
		t.Fatalf("accounts page: %d\n%s", page.Code, page.Body)
	}
	csrf := regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)">`).FindStringSubmatch(page.Body.String())
	if csrf == nil {
		t.Fatal("no CSRF token")
	}
	form := url.Values{"csrf": {csrf[1]}, "host": {srv.Host}, "port": {strconv.Itoa(srv.Port)}, "tls": {"tls"},
		"password": {imapPass}}
	req = httptest.NewRequest("POST", action, strings.NewReader(form.Encode()))
	req.Host = "localhost:" + strconv.Itoa(switchAdminPort)
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(session)
	res := httptest.NewRecorder()
	adm.ServeHTTP(res, req)
	if res.Code != http.StatusSeeOther || !strings.Contains(res.Header().Get("Location"), "msg=switched&") {
		t.Fatalf("switch: %d %q\n%s", res.Code, res.Header().Get("Location"), res.Body)
	}

	// The switch starts the account's sync; its first pass backfills.
	h.waitPass()

	got, err = st.GetAccount(ctx, acct.ID)
	must(err)
	if got.Provider != mailsrc.ProviderIMAP || got.State != store.AccountConnected || got.IMAP.Host != srv.Host {
		t.Fatalf("account after the switch: %+v", got)
	}
	if accts, _ := st.ListAccounts(ctx); len(accts) != 1 {
		t.Fatalf("accounts after the switch: %+v", accts)
	}
	if _, err := sec.Get("gmail-token/" + me); err == nil {
		t.Error("the Gmail API token is still in the Keychain")
	}
	if pw, err := secrets.LoadIMAPPassword(sec, me); err != nil || pw != imapPass {
		t.Errorf("IMAP password %v", err)
	}
	if ss, err := st.GetSyncState(ctx, acct.ID); err != nil || ss.Cursor == "123456" {
		t.Errorf("sync state after the IMAP backfill: %+v, %v", ss, err)
	}
	if as, _ := st.ListAccountAliases(ctx, acct.ID); len(as) != 1 || as[0].Address != alias || as[0].Origin != store.AliasManual {
		t.Errorf("aliases after the switch: %+v", as)
	}
	// The stored messages were found again, not stored twice.
	if m, err := st.GetMessageBySourceID(ctx, acct.ID, "mid:hull1@boatyard.com"); err != nil || m.ThreadID != hull {
		t.Errorf("hull1 after the switch: %+v, %v", m, err)
	}

	// 4. Every status, dismissal and group survived the switch and re-sync.
	checkStatuses := func(when string) {
		t.Helper()
		after := statuses()
		if len(after) != len(wantStatus) {
			t.Errorf("%s: statuses = %+v", when, after)
		}
		for k, w := range wantStatus {
			if after[k].Status != w {
				t.Errorf("%s: thread %d in group %d is %s, want %s", when, k.thread, k.group, after[k].Status, w)
			}
		}
		if d := after[statusKey{mooring, boat.ID}]; d.DismissNote != "Paid at the dock" || d.DismissedAt == nil {
			t.Errorf("%s: dismissal %+v", when, d)
		}
	}
	checkStatuses("after the switch")

	// 5. The agent keys see the same threads, by the same IDs.
	var gs groupsOut
	mustCall(t, boatAgent, "list_groups", nil, &gs)
	if len(gs.Groups) != 1 || gs.Groups[0].Name != "Boat Project" || gs.Groups[0].Threads != 3 {
		t.Errorf("boat list_groups = %+v, want Boat Project with its 3 threads", gs.Groups)
	}
	th, status := threadStatus(t, boatAgent, hull)
	if status != "needs_reply" || len(th.Messages) != 2 || !strings.Contains(th.Messages[1].Text, "keel drawings") {
		t.Errorf("hull thread after the switch: %s %+v", status, th.Messages)
	}
	if _, status := threadStatus(t, boatAgent, mooring); status != "dismissed" {
		t.Errorf("mooring thread after the switch: %s", status)
	}
	if th, status := threadStatus(t, boatAgent, paint); status != "done" || len(th.Messages) != 1 {
		t.Errorf("paint thread (Gmail API only) after the switch: %s %+v", status, th)
	}
	if msg := call(t, boatAgent, "get_thread", map[string]any{"thread_id": estimate}, nil); msg == "" {
		t.Error("the boat key could read the tax thread")
	}
	mustCall(t, taxAgent, "list_groups", nil, &gs)
	if len(gs.Groups) != 1 || gs.Groups[0].Name != "Taxes" || gs.Groups[0].Threads != 1 {
		t.Errorf("tax list_groups = %+v", gs.Groups)
	}
	if th, status := threadStatus(t, taxAgent, estimate); status != "waiting_on_them" || len(th.Messages) != 2 || !th.Messages[1].FromMe {
		t.Errorf("estimate thread after the switch: %s %+v", status, th.Messages)
	}
	if msg := call(t, taxAgent, "get_thread", map[string]any{"thread_id": hull}, nil); msg == "" {
		t.Error("the tax key could read the boat thread")
	}
	if od := overdue(t, boatAgent, nil); len(od.AccountsNeedingReconnect) != 0 {
		t.Errorf("accounts needing reconnect after the switch = %+v", od.AccountsNeedingReconnect)
	}

	// 6. The next poll keeps it all, including the dismissal.
	h.syncNow()
	checkStatuses("after the next poll")
}
