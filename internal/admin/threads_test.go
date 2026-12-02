package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

const threadsMe = "me@example.com"

// threadFixture seeds an account, two groups and threads whose status is
// computed by the real sync recompute.
type threadFixture struct {
	e       *testEnv
	ctx     context.Context
	account int64
	boat    int64
	tax     int64
	n       int
}

func newThreadFixture(t *testing.T) (*threadFixture, *browser) {
	t.Helper()
	e := newEnv(t)
	b, _ := e.setup()
	f := &threadFixture{e: e, ctx: context.Background()}
	st := e.store
	if err := st.SetTimeZone(f.ctx, "UTC"); err != nil {
		t.Fatal(err)
	}
	acct, err := st.CreateAccount(f.ctx, threadsMe)
	if err != nil {
		t.Fatal(err)
	}
	f.account = acct.ID
	f.boat = f.group("Boat Project", "boat.example")
	f.tax = f.group("Taxes", "tax.example")
	return f, b
}

func (f *threadFixture) group(name, domain string) int64 {
	f.e.t.Helper()
	g, err := f.e.store.CreateGroup(f.ctx, store.Group{Name: name, StartDate: "2026-01-01", DeadlineBusinessDays: 1})
	if err != nil {
		f.e.t.Fatal(err)
	}
	if _, err := f.e.store.AddMember(f.ctx, g.ID, store.MemberDomain, domain); err != nil {
		f.e.t.Fatal(err)
	}
	return g.ID
}

type fmsg struct {
	from, to, body string
	at             time.Time
	attach         []store.Attachment
}

// thread stores a thread with messages in group and recomputes its status.
// It returns the internal ID; the Gmail thread ID is "gt<n>".
func (f *threadFixture) thread(group int64, subject string, msgs ...fmsg) int64 {
	t := f.e.t
	t.Helper()
	f.n++
	id, err := f.e.store.UpsertThread(f.ctx, f.account, fmt.Sprintf("gt%d", f.n))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.AddThreadToGroup(f.ctx, id, group); err != nil {
		t.Fatal(err)
	}
	for i, m := range msgs {
		labels := []string{"INBOX"}
		if m.from == threadsMe {
			labels = []string{"SENT"}
		}
		if _, err := f.e.store.UpsertMessage(f.ctx, store.Message{
			AccountID: f.account, GmailID: fmt.Sprintf("m%d-%d", f.n, i), ThreadID: id,
			From: m.from, To: m.to, Subject: subject, InternalDate: m.at, Labels: labels,
			BodyText: m.body, Attachments: m.attach,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := mbsync.RecomputeStatus(f.ctx, f.e.store, []int64{id}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *threadFixture) status(thread, group int64) store.ThreadStatus {
	f.e.t.Helper()
	ts, err := f.e.store.GetThreadStatus(f.ctx, thread, group)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return ts
}

// postForm sends a form-encoded POST with the browser's CSRF token.
func (b *browser) postForm(path string, form url.Values) resp {
	b.e.t.Helper()
	form = cloneValues(form)
	if form.Get(csrfField) == "" && b.csrf != "" {
		form.Set(csrfField, b.csrf)
	}
	return b.do("POST", path, []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func wantBody(t *testing.T, what string, r resp, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(string(r.body), w) {
			t.Errorf("%s lacks %q", what, w)
		}
	}
}

func dontWantBody(t *testing.T, what string, r resp, notWant ...string) {
	t.Helper()
	for _, w := range notWant {
		if strings.Contains(string(r.body), w) {
			t.Errorf("%s unexpectedly contains %q", what, w)
		}
	}
}

func TestThreadsPageFiltersByGroupAndStatus(t *testing.T) {
	f, b := newThreadFixture(t)
	old := f.e.now().Add(-10 * 24 * time.Hour)
	needs := f.thread(f.boat, "Hull quote",
		fmsg{from: "Ann Boat <ann@boat.example>", to: threadsMe, at: old, body: "Can you confirm?"})
	waiting := f.thread(f.boat, "Mast order",
		fmsg{from: threadsMe, to: "bob@boat.example", at: old, body: "Ordered."})
	taxes := f.thread(f.tax, "Return filed",
		fmsg{from: "Tess <tess@tax.example>", to: threadsMe, at: old.Add(time.Hour), body: "Please sign."})
	if s := f.status(needs, f.boat).Status; s != store.StatusNeedsReply {
		t.Fatalf("seeded status = %s", s)
	}
	if s := f.status(waiting, f.boat).Status; s != store.StatusWaitingOnThem {
		t.Fatalf("seeded status = %s", s)
	}

	// Default: needs reply, all groups.
	r := b.get("/admin/threads")
	wantStatus(t, "threads", r, http.StatusOK)
	wantBody(t, "threads", r,
		"Hull quote", "Return filed", "Ann Boat", "Tess",
		`href="https://mail.google.com/mail/u/me@example.com/#all/gt1"`,
		"business days overdue", `class="is-overdue"`,
		`action="/admin/threads/`+fmt.Sprint(needs)+`/groups/`+fmt.Sprint(f.boat)+`/dismiss"`,
		`name="csrf" value="`+b.csrf+`"`,
		`class="active" aria-current="page">Threads`,
		`/admin/static/threads.css`)
	dontWantBody(t, "threads", r, "Mast order")

	// Group filter.
	r = b.get(fmt.Sprintf("/admin/threads?group=%d", f.tax))
	wantBody(t, "tax threads", r, "Return filed")
	dontWantBody(t, "tax threads", r, "Hull quote")

	// Waiting on them: no due date, no overdue.
	r = b.get("/admin/threads?status=waiting_on_them")
	wantBody(t, "waiting", r, "Mast order", "Waiting on them", "bob@boat.example")
	dontWantBody(t, "waiting", r, "Hull quote", "overdue")

	r = b.get("/admin/threads?status=all&group=" + fmt.Sprint(f.boat))
	wantBody(t, "all boat", r, "Hull quote", "Mast order")
	dontWantBody(t, "all boat", r, "Return filed")
	_ = taxes

	wantStatus(t, "bad status", b.get("/admin/threads?status=bogus"), http.StatusBadRequest)
	wantStatus(t, "bad group", b.get("/admin/threads?group=x"), http.StatusBadRequest)

	// Signed out: redirected to sign-in.
	anon := f.e.browser()
	if r := anon.get("/admin/threads"); r.status != http.StatusSeeOther {
		t.Errorf("signed-out threads: status %d", r.status)
	}
	if r := anon.get("/admin/audit"); r.status != http.StatusSeeOther {
		t.Errorf("signed-out audit: status %d", r.status)
	}
}

func TestDismissAndUndoFromThreadsPage(t *testing.T) {
	f, b := newThreadFixture(t)
	old := f.e.now().Add(-10 * 24 * time.Hour)
	id := f.thread(f.boat, "Hull quote", fmsg{from: "ann@boat.example", to: threadsMe, at: old})
	dismiss := fmt.Sprintf("/admin/threads/%d/groups/%d/dismiss", id, f.boat)
	undo := fmt.Sprintf("/admin/threads/%d/groups/%d/undo", id, f.boat)
	b.get("/admin/threads")

	// Without the CSRF token: refused.
	r := b.do("POST", dismiss, []byte("note=x"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	wantStatus(t, "dismiss without csrf", r, http.StatusForbidden)

	ret := fmt.Sprintf("/admin/threads?group=%d&status=needs_reply", f.boat)
	r = b.postForm(dismiss, url.Values{"note": {"  Handled by phone  "}, "return": {ret}})
	wantRedirect(t, "dismiss", r, fmt.Sprintf("/admin/threads?flash=dismissed&group=%d&status=needs_reply", f.boat))
	if r.header.Get("Location") == "" {
		t.Fatal("no redirect")
	}
	ts := f.status(id, f.boat)
	if ts.Status != store.StatusDismissed || ts.DismissedBy != AdminActor || ts.DismissNote != "Handled by phone" {
		t.Fatalf("after dismiss: %+v", ts)
	}
	if ts.DueAt == nil {
		t.Fatal("dismissal should keep the frozen due_at in the store")
	}

	r = b.get("/admin/threads?status=dismissed&flash=dismissed")
	wantBody(t, "dismissed list", r, "Hull quote", "Dismissed by you", "Handled by phone",
		"Marked as no reply needed.", `action="`+undo+`"`)
	dontWantBody(t, "dismissed list", r, "overdue", `class="is-overdue"`)
	dontWantBody(t, "needs reply list", b.get("/admin/threads"), "Hull quote")

	// Undo, with a hostile return URL: falls back to the threads page.
	r = b.postForm(undo, url.Values{"return": {"https://evil.example/admin/threads"}})
	wantRedirect(t, "undo", r, "/admin/threads?flash=undone")
	ts = f.status(id, f.boat)
	if ts.Status != store.StatusNeedsReply || ts.DismissedBy != "" || ts.DismissedAt != nil {
		t.Fatalf("after undo: %+v", ts)
	}
	wantBody(t, "needs reply after undo", b.get("/admin/threads?flash=undone"), "Hull quote", "Dismissal undone.")

	// Unknown thread or a group the thread isn't in.
	wantStatus(t, "dismiss other group",
		b.postForm(fmt.Sprintf("/admin/threads/%d/groups/%d/dismiss", id, f.tax), nil), http.StatusNotFound)
	wantStatus(t, "dismiss unknown thread",
		b.postForm(fmt.Sprintf("/admin/threads/%d/groups/%d/dismiss", id+100, f.boat), nil), http.StatusNotFound)

	// Admin actions are in the audit log, in the agents' table.
	entries, err := f.e.store.ListAudit(f.ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "admin.thread.") {
			if e.ActorKind != store.ActorAdmin {
				t.Errorf("%s actor kind = %s", e.Action, e.ActorKind)
			}
			got = append(got, e.Action+" "+e.Outcome+" "+e.Args)
		}
	}
	want := []string{
		fmt.Sprintf(`admin.thread.dismiss not_found {"group_id":%d,"thread_id":%d}`, f.boat, id+100),
		fmt.Sprintf(`admin.thread.dismiss not_found {"group_id":%d,"thread_id":%d}`, f.tax, id),
		fmt.Sprintf(`admin.thread.undo ok {"group_id":%d,"thread_id":%d}`, f.boat, id),
		fmt.Sprintf(`admin.thread.dismiss ok {"group_id":%d,"note":"Handled by phone","thread_id":%d}`, f.boat, id),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAgentDismissalShowsAgentName(t *testing.T) {
	f, b := newThreadFixture(t)
	id := f.thread(f.boat, "Hull quote", fmsg{from: "ann@boat.example", to: threadsMe, at: f.e.now().Add(-time.Hour)})
	key, err := f.e.store.CreateAgentKey(f.ctx, "Claude Code", store.HashToken("tok"), []int64{f.boat})
	if err != nil {
		t.Fatal(err)
	}
	if err := mbsync.DismissThread(f.ctx, f.e.store, id, f.boat, fmt.Sprintf("key:%d", key.ID), "newsletter"); err != nil {
		t.Fatal(err)
	}
	r := b.get("/admin/threads?status=dismissed")
	wantBody(t, "dismissed list", r, "Dismissed by agent Claude Code", "newsletter", "Undo")
	dontWantBody(t, "dismissed list", r, "Dismissed by you")
	wantBody(t, "thread page", b.get(fmt.Sprintf("/admin/threads/%d", id)), "Dismissed by agent Claude Code")
}

func TestThreadPageShowsMessages(t *testing.T) {
	f, b := newThreadFixture(t)
	t0 := f.e.now().Add(-48 * time.Hour)
	id := f.thread(f.boat, "Hull quote",
		fmsg{from: "Ann <ann@boat.example>", to: threadsMe, at: t0, body: "Quote attached.\nThanks, Ann",
			attach: []store.Attachment{{Name: "quote.pdf", MIMEType: "application/pdf", Size: 1234}}},
		fmsg{from: threadsMe, to: "ann@boat.example", at: t0.Add(time.Hour), body: "Looks <good>."})
	r := b.get(fmt.Sprintf("/admin/threads/%d", id))
	wantStatus(t, "thread page", r, http.StatusOK)
	wantBody(t, "thread page", r,
		"<h1>Hull quote</h1>", "Quote attached.\nThanks, Ann", "Looks &lt;good&gt;.", "quote.pdf", "1234 bytes",
		"Boat Project", "Waiting on them", `href="https://mail.google.com/mail/u/me@example.com/#all/gt1"`,
		`action="/admin/threads/`+fmt.Sprint(id)+`/groups/`+fmt.Sprint(f.boat)+`/dismiss"`,
		`name="return" value="/admin/threads/`+fmt.Sprint(id)+`"`)
	dontWantBody(t, "thread page", r, "<good>")

	wantStatus(t, "unknown thread", b.get("/admin/threads/9999"), http.StatusNotFound)
	wantStatus(t, "bad thread id", b.get("/admin/threads/abc"), http.StatusNotFound)

	// Dismiss from the thread page returns to it.
	r = b.postForm(fmt.Sprintf("/admin/threads/%d/groups/%d/dismiss", id, f.boat),
		url.Values{"return": {fmt.Sprintf("/admin/threads/%d", id)}})
	wantRedirect(t, "dismiss from thread page", r, fmt.Sprintf("/admin/threads/%d?flash=dismissed", id))
}

func TestSafeReturn(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "/admin/threads",
		"/admin/threads?status=dismissed":    "/admin/threads?status=dismissed",
		"/admin/threads/12":                  "/admin/threads/12",
		"/admin/threadsx":                    "/admin/threads",
		"/admin/audit":                       "/admin/threads",
		"//evil.example/admin/threads":       "/admin/threads",
		"https://evil.example/admin/threads": "/admin/threads",
		`/admin/threads\evil`:                "/admin/threads",
	} {
		if got := safeReturn(in); got != want {
			t.Errorf("safeReturn(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGmailThreadURLAndParticipants(t *testing.T) {
	if got := gmailThreadURL("me@example.com", "18c2f"); got != "https://mail.google.com/mail/u/me@example.com/#all/18c2f" {
		t.Errorf("gmailThreadURL = %s", got)
	}
	msgs := []store.Message{
		{From: threadsMe, To: "Ann <ann@boat.example>, bob@boat.example", Labels: []string{"SENT"}},
		{From: "Cy <cy@boat.example>", To: "ME@example.com", Cc: "ann@boat.example"},
	}
	if got := participants(msgs, threadsMe); got != "Cy, Ann, bob@boat.example" {
		t.Errorf("participants = %q", got)
	}
}
