package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

const (
	addrMe    = "me@example.com"
	addrAlias = "me.alias@example.org"
)

// addressEnv is an IMAP account in a group, with helpers to store threads
// and read their status.
type addressEnv struct {
	e     *testEnv
	ctx   context.Context
	acct  store.Account
	group int64
	n     int
}

func newAddressEnv(t *testing.T) (*addressEnv, *browser) {
	t.Helper()
	e := newEnv(t)
	ctx := context.Background()
	if err := e.store.SetTimeZone(ctx, "UTC"); err != nil {
		t.Fatal(err)
	}
	acct, err := e.store.CreateIMAPAccount(ctx, addrMe, store.IMAPSettings{
		Host: "imap.example.com", Port: 993, Username: addrMe, TLS: store.IMAPTLSImplicit})
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.store.CreateGroup(ctx, store.Group{Name: "Boat", StartDate: "2026-01-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.AddMember(ctx, g.ID, store.MemberDomain, "boat.example"); err != nil {
		t.Fatal(err)
	}
	return &addressEnv{e: e, ctx: ctx, acct: acct, group: g.ID}, e.open()
}

type amsg struct {
	from, to string
	fromMe   bool
}

func (ae *addressEnv) thread(msgs ...amsg) int64 {
	t := ae.e.t
	t.Helper()
	ae.n++
	id, err := ae.e.store.UpsertThread(ae.ctx, ae.acct.ID, fmt.Sprintf("t%d", ae.n))
	if err != nil {
		t.Fatal(err)
	}
	if err := ae.e.store.AddThreadToGroup(ae.ctx, id, ae.group); err != nil {
		t.Fatal(err)
	}
	at := ae.e.now().Add(-10 * 24 * time.Hour)
	for i, m := range msgs {
		if _, err := ae.e.store.UpsertMessage(ae.ctx, store.Message{
			AccountID: ae.acct.ID, SourceID: fmt.Sprintf("m%d-%d", ae.n, i), ThreadID: id,
			From: m.from, To: m.to, Subject: "Hull", FromMe: m.fromMe,
			InternalDate: at.Add(time.Duration(i) * time.Hour), BodyText: "Can you confirm?",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := mbsync.RecomputeStatus(ae.ctx, ae.e.store, []int64{id}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (ae *addressEnv) status(thread int64) store.Status {
	ae.e.t.Helper()
	ts, err := ae.e.store.GetThreadStatus(ae.ctx, thread, ae.group)
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	if err != nil {
		ae.e.t.Fatal(err)
	}
	return ts.Status
}

func (ae *addressEnv) url(suffix string) string {
	return fmt.Sprintf("/admin/accounts/%d/addresses%s", ae.acct.ID, suffix)
}

func (ae *addressEnv) aliases() []store.Alias {
	ae.e.t.Helper()
	list, err := ae.e.store.ListAccountAliases(ae.ctx, ae.acct.ID)
	if err != nil {
		ae.e.t.Fatal(err)
	}
	return list
}

func (ae *addressEnv) auditActions() []string {
	ae.e.t.Helper()
	entries, err := ae.e.store.ListAudit(ae.ctx, 0, 100)
	if err != nil {
		ae.e.t.Fatal(err)
	}
	var out []string
	for _, en := range entries {
		if strings.HasPrefix(en.Action, "admin.account.alias.") {
			out = append(out, en.Action+" "+en.Args)
		}
	}
	return out
}

// TestSuggestedAddressCountsOnlyAfterConfirm: you once sent mail from an
// alias, so the Addresses page suggests it. A member writes to that alias:
// the thread stays done while the alias is only suggested, becomes
// needs_reply when you confirm it, and is done again when you remove it.
func TestSuggestedAddressCountsOnlyAfterConfirm(t *testing.T) {
	ae, b := newAddressEnv(t)
	ae.thread(amsg{from: "Me <" + addrAlias + ">", to: "ann@boat.example", fromMe: true})
	toAlias := ae.thread(amsg{from: "Ann <ann@boat.example>", to: "Me <" + addrAlias + ">"})
	if s := ae.status(toAlias); s == store.StatusNeedsReply {
		t.Fatalf("before any alias: status %q", s)
	}

	// The Accounts page links to the Addresses page and counts the suggestion.
	r := b.get("/admin/accounts")
	wantStatus(t, "accounts", r, http.StatusOK)
	wantBody(t, "accounts", r, `href="`+ae.url("")+`"`, "1 suggested")

	r = b.get(ae.url(""))
	wantStatus(t, "addresses", r, http.StatusOK)
	wantBody(t, "addresses", r, `data-suggestion="`+addrAlias+`"`, ">Confirm<", addrMe)
	// Showing the suggestion changes nothing.
	if got := ae.aliases(); len(got) != 0 {
		t.Fatalf("aliases after viewing suggestions = %v", got)
	}
	if err := mbsync.RecomputeAllStatus(ae.ctx, ae.e.store); err != nil {
		t.Fatal(err)
	}
	if s := ae.status(toAlias); s == store.StatusNeedsReply {
		t.Fatalf("with the alias only suggested: status %q", s)
	}

	// Confirm.
	r = b.postForm(ae.url(""), url.Values{"address": {addrAlias}, "suggested": {"1"}})
	wantRedirect(t, "confirm", r, ae.url("?msg=confirmed&address="+url.QueryEscape(addrAlias)))
	if got := ae.aliases(); !reflect.DeepEqual(got, []store.Alias{{Address: addrAlias, Origin: store.AliasManual}}) {
		t.Fatalf("aliases after confirm = %v", got)
	}
	if s := ae.status(toAlias); s != store.StatusNeedsReply {
		t.Fatalf("after confirm: status %q, want needs_reply", s)
	}
	r = b.get(ae.url("?msg=confirmed&address=" + url.QueryEscape(addrAlias)))
	wantBody(t, "addresses after confirm", r, "Confirmed "+addrAlias, `data-origin="manual"`, "data-no-suggestions")
	dontWantBody(t, "addresses after confirm", r, "data-suggestion=")

	// Remove.
	r = b.postForm(ae.url("/remove"), url.Values{"address": {addrAlias}})
	wantRedirect(t, "remove", r, ae.url("?msg=removed&address="+url.QueryEscape(addrAlias)))
	if got := ae.aliases(); len(got) != 0 {
		t.Fatalf("aliases after remove = %v", got)
	}
	if s := ae.status(toAlias); s == store.StatusNeedsReply {
		t.Fatalf("after remove: status %q", s)
	}

	want := []string{
		"admin.account.alias.remove " + addrMe + " " + addrAlias,
		"admin.account.alias.confirm " + addrMe + " " + addrAlias,
	}
	if got := ae.auditActions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("audit = %q, want %q", got, want)
	}
}

// TestAddAddressByHand: a member writes to an address you typed in, and
// the thread needs your reply. Bad input is refused, nothing changes
// without CSRF, and a Gmail alias refresh keeps the address.
func TestAddAddressByHand(t *testing.T) {
	ae, b := newAddressEnv(t)
	toWork := ae.thread(amsg{from: "Ann <ann@boat.example>", to: "work@corp.example"})
	if s := ae.status(toWork); s == store.StatusNeedsReply {
		t.Fatalf("before adding: status %q", s)
	}
	b.get(ae.url(""))

	for _, c := range []struct{ in, err string }{
		{"", "Enter an email address."},
		{"nope", "isn&#39;t an email address"},
		{"ME@example.com", "the account&#39;s own address"},
	} {
		r := b.postForm(ae.url(""), url.Values{"address": {c.in}})
		wantStatus(t, "add "+c.in, r, http.StatusBadRequest)
		wantBody(t, "add "+c.in, r, c.err)
	}
	// CSRF and same-origin apply.
	r := b.postForm(ae.url(""), url.Values{"address": {"work@corp.example"}, "csrf": {""}})
	wantStatus(t, "add without CSRF", r, http.StatusForbidden)
	r = b.do("POST", ae.url(""), []byte(url.Values{"address": {"work@corp.example"}, "csrf": {b.csrf}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://evil.example"})
	wantStatus(t, "cross-origin add", r, http.StatusForbidden)
	if got := ae.aliases(); len(got) != 0 {
		t.Fatalf("aliases after refused adds = %v", got)
	}

	r = b.postForm(ae.url(""), url.Values{"address": {"Me at work <WORK@Corp.example>"}})
	wantRedirect(t, "add", r, ae.url("?msg=added&address=work%40corp.example"))
	if s := ae.status(toWork); s != store.StatusNeedsReply {
		t.Fatalf("after adding: status %q, want needs_reply", s)
	}
	r = b.postForm(ae.url(""), url.Values{"address": {"work@corp.example"}})
	wantRedirect(t, "add again", r, ae.url("?msg=exists&address=work%40corp.example"))

	// A provider alias refresh (IMAP keeps, Gmail replaces its own) leaves
	// the address you added in place; provider aliases can't be removed.
	if err := ae.e.store.SetAccountAliases(ae.ctx, ae.acct.ID, []string{"send-as@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := ae.e.store.SetAccountAliases(ae.ctx, ae.acct.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := ae.aliases(); !reflect.DeepEqual(got, []store.Alias{{Address: "work@corp.example", Origin: store.AliasManual}}) {
		t.Fatalf("aliases after refresh = %v", got)
	}
	if err := ae.e.store.SetAccountAliases(ae.ctx, ae.acct.ID, []string{"send-as@example.com"}); err != nil {
		t.Fatal(err)
	}
	r = b.get(ae.url(""))
	wantBody(t, "addresses", r, `data-origin="provider"`, "Gmail send-as", `data-origin="manual"`)
	r = b.postForm(ae.url("/remove"), url.Values{"address": {"send-as@example.com"}})
	wantStatus(t, "remove provider alias", r, http.StatusNotFound)

	r = b.get("/admin/accounts")
	wantBody(t, "accounts", r, "2 other addresses")

	if got := ae.auditActions(); !reflect.DeepEqual(got, []string{"admin.account.alias.add " + addrMe + " work@corp.example"}) {
		t.Fatalf("audit = %q", got)
	}

	// Unknown account.
	r = b.get("/admin/accounts/999/addresses")
	wantStatus(t, "unknown account", r, http.StatusNotFound)
}
