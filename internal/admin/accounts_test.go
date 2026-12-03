package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func formPost(b *browser, path string) resp {
	b.e.t.Helper()
	return b.postForm(path, nil)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// legacyAccount stores an account an older version connected through the
// Gmail API: the row, an OAuth token in the Keychain, a Gmail send-as
// alias and one stored thread with Gmail IDs.
func (ie *imapEnv) legacyAccount() (store.Account, int64) {
	ie.t.Helper()
	ctx := context.Background()
	acct, err := ie.store.CreateAccount(ctx, imapUser)
	if err != nil {
		ie.t.Fatal(err)
	}
	if acct.Provider != mailsrc.ProviderGmailAPI {
		ie.t.Fatalf("legacy account provider %q", acct.Provider)
	}
	if err := ie.secrets.Set("gmail-token/"+imapUser, []byte(`{"refresh_token":"legacy"}`)); err != nil {
		ie.t.Fatal(err)
	}
	if err := ie.store.SetAccountAliases(ctx, acct.ID, []string{"me@alias.example"}); err != nil {
		ie.t.Fatal(err)
	}
	tid, err := ie.store.UpsertThread(ctx, acct.ID, "18c2f0a1b2c3d4e5")
	if err != nil {
		ie.t.Fatal(err)
	}
	if _, err := ie.store.UpsertMessage(ctx, store.Message{AccountID: acct.ID, SourceID: "18c2f0a1b2c3d4e5", ThreadID: tid,
		From: "alice@boatyard.com", To: imapUser, Subject: "Hull survey", MessageIDHeader: "<hull1@boatyard.com>",
		Labels: []string{"INBOX", "UNREAD"}, InternalDate: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}); err != nil {
		ie.t.Fatal(err)
	}
	return acct, tid
}

// switchForm is the Switch to IMAP form pointed at the in-process server
// (its Server settings changed from Gmail's).
func (ie *imapEnv) switchForm(password string) url.Values {
	return url.Values{"host": {ie.srv.Host}, "port": {strconv.Itoa(ie.srv.Port)}, "tls": {"tls"}, "password": {password}}
}

// TestSwitchGmailAPIAccountToIMAP covers the admin side of issue 0038: a
// Gmail API account is listed with a Switch to IMAP form; adding the same
// address again points at that form; a failing test changes nothing; a
// switch converts the same row, keeps the thread and the alias, saves the
// app password, deletes the OAuth token, audits and starts the sync.
func TestSwitchGmailAPIAccountToIMAP(t *testing.T) {
	ie := newIMAPEnv(t)
	b := ie.open()
	ctx := context.Background()
	acct, tid := ie.legacyAccount()
	path := "/admin/accounts/" + itoa(acct.ID)

	page := b.get("/admin/accounts")
	wantStatus(t, "accounts", page, http.StatusOK)
	body := string(page.body)
	for _, want := range []string{
		"Gmail API (no longer supported)", "Not syncing", "data-legacy", "data-switch", "Switch to IMAP",
		`action="` + path + `/switch-imap"`, `formaction="` + path + `/switch-imap/test"`,
		`value="imap.gmail.com"`, `value="993"`, "https://myaccount.google.com/apppasswords",
		`data-test-hint="Nothing was changed yet: click Switch to IMAP."`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("accounts page lacks %q", want)
		}
	}
	if strings.Contains(body, path+"/check") || strings.Contains(body, "data-reconnect") {
		t.Error("a Gmail API account offers Check or IMAP Reconnect")
	}

	// Adding the address again as a new IMAP account points at the form.
	r := b.postForm("/admin/accounts/imap", url.Values{"preset": {"gmail"}, "email": {imapUser}, "password": {imapPass}})
	wantStatus(t, "add again", r, http.StatusConflict)
	if s := string(r.body); !strings.Contains(s, "Switch to IMAP form") || strings.Contains(s, "Disconnect it there") {
		t.Errorf("add-again message:\n%s", s)
	}

	// Check explains instead of checking.
	wantStatus(t, "check", formPost(b, path+"/check"), http.StatusConflict)

	// Test connection: JSON for admin.js, nothing changed.
	r = postJSONForm(b, path+"/switch-imap/test", ie.switchForm(imapPass))
	wantStatus(t, "test", r, http.StatusOK)
	noPassword(t, "test", r)
	var res imapTestResult
	if err := json.Unmarshal(r.body, &res); err != nil || !res.OK {
		t.Fatalf("test result %s, %v", r.body, err)
	}
	r = postJSONForm(b, path+"/switch-imap/test", ie.switchForm("wrong-password-1"))
	wantStatus(t, "test with wrong password", r, http.StatusBadGateway)
	noPassword(t, "test with wrong password", r)

	// A failing switch changes nothing.
	r = b.postForm(path+"/switch-imap", ie.switchForm("wrong-password-1"))
	wantStatus(t, "switch with wrong password", r, http.StatusBadGateway)
	noPassword(t, "switch with wrong password", r)
	if a, _ := ie.store.GetAccount(ctx, acct.ID); a.Provider != mailsrc.ProviderGmailAPI {
		t.Fatalf("failed switch changed the account: %+v", a)
	}
	if _, err := secrets.LoadIMAPPassword(ie.secrets, imapUser); err == nil {
		t.Fatal("failed switch saved a password")
	}
	if _, err := ie.secrets.Get("gmail-token/" + imapUser); err != nil {
		t.Fatalf("failed switch removed the token: %v", err)
	}

	// The switch needs the CSRF token.
	r = b.do("POST", path+"/switch-imap", []byte(ie.switchForm(imapPass).Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	wantStatus(t, "switch without CSRF", r, http.StatusForbidden)

	// Switch.
	r = b.postForm(path+"/switch-imap", ie.switchForm(imapPass))
	if r.status != http.StatusSeeOther || r.header.Get("Location") != "/admin/accounts?msg=switched&account="+itoa(acct.ID) {
		t.Fatalf("switch: %d %q %s", r.status, r.header.Get("Location"), r.body)
	}
	noPassword(t, "switch", r)
	got, err := ie.store.GetAccount(ctx, acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := store.IMAPSettings{Host: ie.srv.Host, Port: ie.srv.Port, Username: imapUser, TLS: store.IMAPTLSImplicit}
	if got.Provider != mailsrc.ProviderIMAP || got.IMAP != want || got.State != store.AccountConnected || got.Email != imapUser {
		t.Fatalf("switched account %+v", got)
	}
	if accts, _ := ie.store.ListAccounts(ctx); len(accts) != 1 {
		t.Fatalf("accounts after switch: %+v", accts)
	}
	if pw, err := secrets.LoadIMAPPassword(ie.secrets, imapUser); err != nil || pw != imapPass {
		t.Fatalf("Keychain password %q, %v", pw, err)
	}
	if _, err := ie.secrets.Get("gmail-token/" + imapUser); err == nil {
		t.Fatal("the Gmail API token is still in the Keychain")
	}
	th, err := ie.store.GetThread(ctx, tid)
	if err != nil || th.SourceID != "native:1784252979671717093" {
		t.Fatalf("thread after switch %+v, %v", th, err)
	}
	if aliases, _ := ie.store.ListAccountAliases(ctx, acct.ID); len(aliases) != 1 || aliases[0].Origin != store.AliasManual {
		t.Fatalf("aliases after switch %+v", aliases)
	}
	if c := ie.lastChange(); c.ID != acct.ID || c.State != store.AccountConnected || c.Provider != mailsrc.ProviderIMAP {
		t.Fatalf("OnAccountChange %+v", c)
	}
	audit, _ := ie.store.ListAudit(ctx, 0, 1)
	if len(audit) != 1 || audit[0].Action != "admin.account.imap.switch" || !strings.Contains(audit[0].Args+audit[0].Outcome, imapUser) {
		t.Fatalf("audit %+v", audit)
	}
	if logs := ie.logs.String(); strings.Contains(logs, imapPass) || strings.Contains(logs, "wrong-password-1") {
		t.Fatalf("a password is in the log:\n%s", logs)
	}

	page = b.get(r.header.Get("Location"))
	body = string(page.body)
	for _, want := range []string{"Switched " + imapUser + " to IMAP", "myaccount.google.com/permissions", "credentials.json",
		"IMAP · " + ie.srv.Host, "data-edit"} {
		if !strings.Contains(body, want) {
			t.Errorf("page after switch lacks %q", want)
		}
	}
	if strings.Contains(body, "data-switch") {
		t.Error("the switched account still shows the Switch to IMAP form")
	}

	// It can't be switched twice.
	wantStatus(t, "switch twice", b.postForm(path+"/switch-imap", ie.switchForm(imapPass)), http.StatusConflict)
}

// TestDisconnectGmailAPIAccount: Disconnect on a Gmail API account removes
// its OAuth token and keeps its stored mail.
func TestDisconnectGmailAPIAccount(t *testing.T) {
	ie := newIMAPEnv(t)
	b := ie.open()
	ctx := context.Background()
	acct, tid := ie.legacyAccount()
	b.get("/admin/accounts")
	r := formPost(b, "/admin/accounts/"+itoa(acct.ID)+"/disconnect")
	if r.status != http.StatusSeeOther || !strings.Contains(r.header.Get("Location"), "msg=disconnected") {
		t.Fatalf("disconnect: %d %q", r.status, r.header.Get("Location"))
	}
	if _, err := ie.secrets.Get("gmail-token/" + imapUser); err == nil {
		t.Fatal("token still stored")
	}
	if a, _ := ie.store.GetAccount(ctx, acct.ID); a.State != store.AccountDisconnected {
		t.Fatalf("state %s", a.State)
	}
	if _, err := ie.store.GetThread(ctx, tid); err != nil {
		t.Fatalf("stored thread gone: %v", err)
	}
	// It can still be switched.
	if !strings.Contains(string(b.get("/admin/accounts").body), "data-switch") {
		t.Error("a disconnected Gmail API account lost its Switch to IMAP form")
	}
}
