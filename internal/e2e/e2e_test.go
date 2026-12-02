// Package e2e drives MailBroker end to end: a mail source (a fake Gmail REST
// server here, an in-process IMAP server in imap_test.go), the real sync
// engine and Runner, the encrypted store and the agent API served over HTTP,
// assembled by app.New as the server does.
package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/app"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

const (
	me          = "me@mine.com"
	accessToken = "fake-access-token"
	tokBoat     = "mb_e2e_boat_00000000000000000000000000000000000000000"
	tokTax      = "mb_e2e_tax_000000000000000000000000000000000000000000"
)

// day returns a UTC time in November or December 2026.
func day(month time.Month, d, hour int) time.Time {
	return time.Date(2026, month, d, hour, 0, 0, 0, time.UTC)
}

// Wire types decoded from tool output. They mirror agentapi's JSON.
type overdueOut struct {
	Threads []struct {
		ThreadID            int64     `json:"thread_id"`
		Group               string    `json:"group"`
		Subject             string    `json:"subject"`
		DueAt               time.Time `json:"due_at"`
		Overdue             bool      `json:"overdue"`
		OverdueBusinessDays int       `json:"overdue_business_days"`
		Excerpt             string    `json:"excerpt"`
		Waiting             struct {
			Address string `json:"address"`
		} `json:"waiting"`
	} `json:"threads"`
	AccountsNeedingReconnect []struct {
		Email string `json:"email"`
	} `json:"accounts_needing_reconnect"`
}

type threadOut struct {
	ThreadID int64 `json:"thread_id"`
	Subject  string
	Groups   []struct {
		Group  string `json:"group"`
		Status string `json:"status"`
	} `json:"groups"`
	Messages []struct {
		From   string `json:"from"`
		FromMe bool   `json:"from_me"`
		Text   string `json:"text"`
	} `json:"messages"`
}

type groupsOut struct {
	Groups []struct {
		Name    string `json:"name"`
		Threads int    `json:"threads"`
	} `json:"groups"`
}

type searchOut struct {
	Hits []struct {
		ThreadID int64 `json:"thread_id"`
	} `json:"hits"`
}

// harness is the assembled server plus the test's controls over it.
type harness struct {
	t      *testing.T
	app    *app.App
	gmail  *fakeGmail
	api    *httptest.Server
	now    atomic.Pointer[time.Time]
	tick   chan time.Time
	passes chan error
}

func (h *harness) setNow(t time.Time) { h.now.Store(&t) }

// waitPass waits for the Runner's next pass and fails on its error.
func (h *harness) waitPass() {
	h.t.Helper()
	select {
	case err := <-h.passes:
		if err != nil {
			h.t.Fatalf("sync pass: %v", err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for a sync pass")
	}
}

// syncNow fires the Runner's ticker and waits for the pass it triggers.
func (h *harness) syncNow() {
	h.t.Helper()
	select {
	case h.tick <- time.Time{}:
	case <-time.After(5 * time.Second):
		h.t.Fatal("sync loop is not waiting for a tick")
	}
	h.waitPass()
}

func newHarness(t *testing.T, mailbox ...fakeMsg) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{t: t, tick: make(chan time.Time), passes: make(chan error, 8)}
	h.setNow(day(11, 26, 15))

	sec := secrets.NewMemory()
	// A token valid by the real clock, so oauth2 never tries to refresh it.
	if err := secrets.SaveToken(sec, me, &oauth2.Token{AccessToken: accessToken, TokenType: "Bearer",
		Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var gsrv *httptest.Server
	h.gmail, gsrv = newFakeGmail(t, me, accessToken, mailbox...)

	a, err := app.New(ctx, app.Config{
		Secrets:      sec,
		DBPath:       filepath.Join(t.TempDir(), "mailbroker.db"),
		OAuth:        &oauth2.Config{},
		GmailOptions: []option.ClientOption{option.WithEndpoint(gsrv.URL + "/")},
		AgentOptions: []agentapi.Option{agentapi.WithClock(func() time.Time { return *h.now.Load() })},
		Logf:         t.Logf,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h.app = a
	t.Cleanup(func() { a.Close() })
	if key, _ := sec.Get(secrets.DatabaseKeyName); len(key) != secrets.DatabaseKeySize {
		t.Fatalf("database key is %d bytes", len(key))
	}

	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return h.tick, func() {} }
	a.Runner.OnPass = func(_ store.Account, _ mbsync.IncrementalResult, err error) { h.passes <- err }

	h.api = httptest.NewServer(a.Agent)
	t.Cleanup(h.api.Close)
	return h
}

// bearer adds an agent key to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// session is an MCP client over streamable HTTP acting as token.
func (h *harness) session(token string) *mcp.ClientSession {
	h.t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: h.api.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		h.t.Fatalf("connect /mcp: %v", err)
	}
	h.t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structured output into out. It returns
// the error text when the tool failed.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if res.IsError {
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}
	if out != nil {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s output %s: %v", name, b, err)
		}
	}
	return ""
}

func mustCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	if msg := call(t, cs, name, args, out); msg != "" {
		t.Fatalf("%s %v failed: %s", name, args, msg)
	}
}

func overdue(t *testing.T, cs *mcp.ClientSession, args map[string]any) overdueOut {
	t.Helper()
	var out overdueOut
	mustCall(t, cs, "overdue", args, &out)
	return out
}

func threadStatus(t *testing.T, cs *mcp.ClientSession, id int64) (threadOut, string) {
	t.Helper()
	var out threadOut
	mustCall(t, cs, "get_thread", map[string]any{"thread_id": id}, &out)
	if len(out.Groups) != 1 {
		t.Fatalf("get_thread %d groups = %+v, want one", id, out.Groups)
	}
	return out, out.Groups[0].Status
}

// TestEndToEnd follows one client thread from Gmail through backfill,
// history sync and status recompute to what agents see over MCP.
func TestEndToEnd(t *testing.T) {
	start := time.Now()
	ctx := context.Background()
	h := newHarness(t,
		// Mon 23 Nov: the boatyard asks a question. Due Tue 24 Nov 10:00.
		fakeMsg{id: "b1", thread: "t-boat", from: "Alice <alice@boatyard.com>", to: me,
			subject: "Hull survey", body: "The surveyor found a soft spot near the keel. Can we haul out Friday?",
			labels: []string{"INBOX", "UNREAD"}, date: day(11, 23, 10)},
		// Tue 24 Nov: the accountant writes; only the Taxes group covers it.
		fakeMsg{id: "x1", thread: "t-tax", from: "Bob <bob@cpa.example>", to: me,
			subject: "Quarterly estimate", body: "Your quarterly estimate is due.",
			labels: []string{"INBOX"}, date: day(11, 24, 9)},
		// Mail from outside every group, which a coarse search hit must not store.
		fakeMsg{id: "n1", thread: "t-noise", from: "news@notboatyard.com", to: me,
			subject: "Newsletter", body: "Deals on boat shoes.", labels: []string{"INBOX"}, date: day(11, 24, 12)},
	)
	st := h.app.Store

	// Admin setup, as the web UI does it: time zone, account, groups, keys.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.SetTimeZone(ctx, "UTC"))
	acct, err := st.CreateAccount(ctx, me)
	must(err)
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

	// Backfill: the account has no history ID yet, so the Runner's first pass
	// backfills every group.
	must(h.app.Start(ctx))
	h.waitPass()
	if n := h.gmail.count("threads.list"); n == 0 {
		t.Fatal("backfill never searched Gmail")
	}
	if _, err := st.GetThreadBySourceID(ctx, acct.ID, "t-noise"); err == nil {
		t.Error("t-noise (notboatyard.com) was stored; it matches no group")
	}

	boatAgent := h.session(tokBoat)
	taxAgent := h.session(tokTax)

	// 1. The boat agent sees the thread as overdue (due Tue 10:00, now Thu 15:00).
	od := overdue(t, boatAgent, nil)
	if len(od.Threads) != 1 {
		t.Fatalf("overdue after backfill = %+v, want the hull survey", od.Threads)
	}
	item := od.Threads[0]
	threadID := item.ThreadID
	if item.Subject != "Hull survey" || item.Group != "Boat Project" || !item.Overdue ||
		item.OverdueBusinessDays != 2 || !item.DueAt.Equal(day(11, 24, 10)) ||
		item.Waiting.Address != "alice@boatyard.com" || !strings.Contains(item.Excerpt, "soft spot") {
		t.Errorf("overdue item = %+v", item)
	}
	if len(od.AccountsNeedingReconnect) != 0 {
		t.Errorf("accounts needing reconnect = %+v", od.AccountsNeedingReconnect)
	}
	th, status := threadStatus(t, boatAgent, threadID)
	if status != "needs_reply" || len(th.Messages) != 1 || !strings.Contains(th.Messages[0].Text, "haul out Friday") {
		t.Errorf("get_thread after backfill = %+v", th)
	}

	// 2. My reply arrives through history: the thread leaves overdue.
	h.gmail.deliver(fakeMsg{id: "b2", thread: "t-boat", from: me, to: "alice@boatyard.com",
		subject: "Re: Hull survey", body: "Friday works. See you at 8.", labels: []string{"SENT"}, date: day(11, 26, 14)})
	h.syncNow()
	if od := overdue(t, boatAgent, nil); len(od.Threads) != 0 {
		t.Fatalf("overdue after my reply = %+v, want none", od.Threads)
	}
	th, status = threadStatus(t, boatAgent, threadID)
	if status != "waiting_on_them" || len(th.Messages) != 2 || !th.Messages[1].FromMe {
		t.Errorf("get_thread after my reply: status %s, %+v", status, th.Messages)
	}

	// 3. Alice writes again on Fri 27 Nov 09:00; due Mon 30 Nov 09:00.
	h.setNow(day(11, 27, 12))
	h.gmail.deliver(fakeMsg{id: "b3", thread: "t-boat", from: "Alice <alice@boatyard.com>", to: me,
		subject: "Re: Hull survey", body: "One more thing: bring the keel drawings.",
		labels: []string{"INBOX", "UNREAD"}, date: day(11, 27, 9)})
	h.syncNow()
	if _, status := threadStatus(t, boatAgent, threadID); status != "needs_reply" {
		t.Errorf("status after Alice's new message = %s, want needs_reply", status)
	}
	if od := overdue(t, boatAgent, nil); len(od.Threads) != 0 {
		t.Errorf("overdue before the deadline = %+v, want none", od.Threads)
	}
	if od := overdue(t, boatAgent, map[string]any{"include_due_soon": true}); len(od.Threads) != 1 ||
		od.Threads[0].Overdue || !od.Threads[0].DueAt.Equal(day(11, 30, 9)) {
		t.Errorf("overdue with include_due_soon = %+v, want the thread due Mon 09:00", od.Threads)
	}
	// Past the deadline: Tue 1 Dec 15:00 is one whole business day late.
	h.setNow(day(12, 1, 15))
	od = overdue(t, boatAgent, nil)
	if len(od.Threads) != 1 || od.Threads[0].ThreadID != threadID || !od.Threads[0].Overdue ||
		od.Threads[0].OverdueBusinessDays != 1 || !strings.Contains(od.Threads[0].Excerpt, "keel drawings") {
		t.Fatalf("overdue after the deadline = %+v", od.Threads)
	}

	// 4. The agent dismisses it.
	mustCall(t, boatAgent, "mark_no_reply_needed",
		map[string]any{"thread_id": threadID, "note": "Handled by phone"}, nil)
	if od := overdue(t, boatAgent, nil); len(od.Threads) != 0 {
		t.Errorf("overdue after dismissal = %+v, want none", od.Threads)
	}
	if _, status := threadStatus(t, boatAgent, threadID); status != "dismissed" {
		t.Errorf("status after dismissal = %s", status)
	}
	// A sync pass with nothing new keeps the dismissal.
	h.syncNow()
	if _, status := threadStatus(t, boatAgent, threadID); status != "dismissed" {
		t.Errorf("status after an empty sync pass = %s, want dismissed", status)
	}

	// 5. Web admin undo (the call the admin handler makes) restores it.
	must(mbsync.UndoDismissal(ctx, st, threadID, boat.ID))
	od = overdue(t, boatAgent, nil)
	if len(od.Threads) != 1 || od.Threads[0].ThreadID != threadID || od.Threads[0].OverdueBusinessDays != 1 {
		t.Errorf("overdue after undo = %+v, want the thread again", od.Threads)
	}

	// 6. The Taxes key sees none of the boat mail.
	var gs groupsOut
	mustCall(t, taxAgent, "list_groups", nil, &gs)
	if len(gs.Groups) != 1 || gs.Groups[0].Name != "Taxes" || gs.Groups[0].Threads != 1 {
		t.Errorf("tax list_groups = %+v, want only Taxes with one thread", gs.Groups)
	}
	od = overdue(t, taxAgent, nil)
	for _, it := range od.Threads {
		if it.ThreadID == threadID || it.Group != "Taxes" {
			t.Errorf("tax overdue shows %+v", it)
		}
	}
	if len(od.Threads) != 1 || od.Threads[0].Subject != "Quarterly estimate" {
		t.Errorf("tax overdue = %+v, want the quarterly estimate", od.Threads)
	}
	if msg := call(t, taxAgent, "get_thread", map[string]any{"thread_id": threadID}, nil); msg == "" {
		t.Error("tax key could read the boat thread")
	} else if strings.Contains(strings.ToLower(msg), "forbidden") || strings.Contains(msg, "Boat") {
		t.Errorf("tax get_thread error leaks the group: %q", msg)
	}
	var sr searchOut
	mustCall(t, taxAgent, "search", map[string]any{"text": "keel"}, &sr)
	if len(sr.Hits) != 0 {
		t.Errorf("tax search for keel = %+v, want nothing", sr.Hits)
	}
	if msg := call(t, taxAgent, "mark_no_reply_needed", map[string]any{"thread_id": threadID}, nil); msg == "" {
		t.Error("tax key could dismiss the boat thread")
	}
	if msg := call(t, taxAgent, "overdue", map[string]any{"group": "Boat Project"}, nil); msg == "" {
		t.Error("tax key could ask for the Boat Project group")
	}
	// The refused dismissal changed nothing.
	if _, status := threadStatus(t, boatAgent, threadID); status != "needs_reply" {
		t.Errorf("boat status after the tax key's refused dismissal = %s", status)
	}

	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("end-to-end test took %v, want under 10s", d)
	}
}
