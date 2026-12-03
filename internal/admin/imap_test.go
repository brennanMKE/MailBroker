package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/brennanMKE/mailbroker/internal/imapsrc"
	"github.com/brennanMKE/mailbroker/internal/imapsrc/imaptest"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

const (
	imapUser = "me@example.com"
	imapPass = "zq7v-app-pass-0034"
)

type imapEnv struct {
	*testEnv
	srv     *imaptest.Server
	secrets *secrets.Memory
	logs    *syncBuffer
	mu      sync.Mutex
	changes []store.Account
}

// syncBuffer collects the log output; the server logs from handlers.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newIMAPEnv is an admin with IMAP accounts enabled, an in-process IMAP
// server (INBOX, Sent and All Mail) and the log captured.
func newIMAPEnv(t *testing.T) *imapEnv {
	t.Helper()
	ie := &imapEnv{testEnv: newEnv(t), secrets: secrets.NewMemory(), logs: &syncBuffer{}}
	ie.srv = imaptest.NewServer(t, imaptest.Options{
		Username: imapUser, Password: imapPass,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX"},
			{Name: "Sent", Attrs: []imap.MailboxAttr{imap.MailboxAttrSent}},
			{Name: "[Gmail]/All Mail", Attrs: []imap.MailboxAttr{imap.MailboxAttrAll}},
		},
	})
	log.SetOutput(ie.logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	err := ie.admin.SetIMAP(IMAPConfig{
		Secrets:     ie.secrets,
		TLSConfig:   ie.srv.ClientTLS,
		DialTimeout: 5 * time.Second,
		OnAccountChange: func(_ context.Context, a store.Account) {
			ie.mu.Lock()
			ie.changes = append(ie.changes, a)
			ie.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ie
}

// otherForm is the Add account form for the "Other" preset, pointed at the
// in-process server.
func (ie *imapEnv) otherForm(password string) url.Values {
	return url.Values{
		"preset": {"other"}, "email": {imapUser}, "host": {ie.srv.Host},
		"port": {strconv.Itoa(ie.srv.Port)}, "tls": {"tls"}, "password": {password},
	}
}

func (ie *imapEnv) lastChange() store.Account {
	ie.t.Helper()
	ie.mu.Lock()
	defer ie.mu.Unlock()
	if len(ie.changes) == 0 {
		ie.t.Fatal("OnAccountChange was never called")
	}
	return ie.changes[len(ie.changes)-1]
}

// noPassword fails if any password used in these tests shows up in r.
func noPassword(t *testing.T, what string, r resp) {
	t.Helper()
	for _, pw := range []string{imapPass, "wrong-password-1", "new-pass-2"} {
		if bytes.Contains(r.body, []byte(pw)) {
			t.Fatalf("%s: the app password %q is in the response:\n%s", what, pw, r.body)
		}
		for k, vs := range r.header {
			for _, v := range vs {
				if strings.Contains(v, pw) {
					t.Fatalf("%s: the app password is in header %s", what, k)
				}
			}
		}
	}
}

// postJSONForm posts form fields like admin.js's Test connection button:
// url-encoded, asking for JSON.
func postJSONForm(b *browser, path string, form url.Values) resp {
	b.e.t.Helper()
	form = cloneValues(form)
	return b.do("POST", path, []byte(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json", csrfHeader: b.csrf})
}

func TestIMAPPresetsOnAccountsPage(t *testing.T) {
	ie := newIMAPEnv(t)
	b := ie.open()

	page := b.get("/admin/accounts")
	wantStatus(t, "accounts", page, http.StatusOK)
	body := string(page.body)
	for _, want := range []string{
		"Add an account", `data-presets`,
		`href="/admin/accounts?add=gmail#add"`, `href="/admin/accounts?add=icloud#add"`,
		`href="/admin/accounts?add=fastmail#add"`, `href="/admin/accounts?add=yahoo#add"`, `href="/admin/accounts?add=other#add"`,
		// Microsoft: a clear note instead of a preset.
		"Outlook.com, Hotmail and Microsoft 365 accounts aren&#39;t supported yet", "requires signing in with OAuth",
		// The read-only wording from #0036.
		"data-readonly-note", "Read-only comes from MailBroker, not from the app password", "is <b>not limited</b>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("accounts page lacks %q", want)
		}
	}
	// The Gmail API connection is gone (issue 0038).
	for _, gone := range []string{"Gmail API (older setup)", "Set up Gmail access", "Connect Gmail", "console.cloud.google.com", "credentials_file"} {
		if strings.Contains(body, gone) {
			t.Errorf("accounts page still has %q", gone)
		}
	}
	if strings.Contains(body, "data-imap-form") {
		t.Error("a form is shown before a provider is chosen")
	}

	want := map[string]struct{ host, passwordURL, helpURL string }{
		"gmail":    {"imap.gmail.com", "https://myaccount.google.com/apppasswords", "https://support.google.com/accounts/answer/185833"},
		"icloud":   {"imap.mail.me.com", "https://account.apple.com/account/manage", "https://support.apple.com/en-us/102654"},
		"fastmail": {"imap.fastmail.com", "https://app.fastmail.com/settings/security/apps", "https://www.fastmail.help/hc/en-us/articles/360058752854-App-passwords"},
		"yahoo":    {"imap.mail.yahoo.com", "https://login.yahoo.com/account/security", "https://help.yahoo.com/kb/SLN15241.html"},
	}
	for id, w := range want {
		p, ok := presetByID(id)
		if !ok || p.Host != w.host || p.Port != 993 || p.TLS != store.IMAPTLSImplicit {
			t.Errorf("preset %s = %+v, want %s:993 TLS", id, p, w.host)
		}
		body := string(b.get("/admin/accounts?add=" + id).body)
		for _, s := range []string{
			`data-preset="` + id + `"`, "<code>" + w.host + "</code>, port 993",
			`href="` + w.passwordURL + `"`, `href="` + w.helpURL + `"`, "must be on",
			`name="email"`, `name="password"`, `type="password"`, `formaction="/admin/accounts/imap/test"`, "Save account",
		} {
			if !strings.Contains(body, s) {
				t.Errorf("%s form lacks %q", id, s)
			}
		}
		if strings.Contains(body, `name="host"`) {
			t.Errorf("%s form asks for the host", id)
		}
	}
	body = string(b.get("/admin/accounts?add=other").body)
	for _, s := range []string{`name="host"`, `name="port"`, `name="tls"`, `value="starttls"`, `name="username"`, "must be on"} {
		if !strings.Contains(body, s) {
			t.Errorf("Other form lacks %q", s)
		}
	}

	// A preset's server can't be overridden from the form.
	s, err := imapForm{Preset: "gmail", Email: "me@gmail.com", Host: "evil.example", Port: "1"}.settings()
	if err != nil || s != (store.IMAPSettings{Host: "imap.gmail.com", Port: 993, Username: "me@gmail.com", TLS: store.IMAPTLSImplicit}) {
		t.Errorf("gmail settings = %+v, %v", s, err)
	}
	s, err = imapForm{Preset: "other", Email: "me@x.example", Host: "Mail.X.Example", TLS: "starttls", Username: "me"}.settings()
	if err != nil || s != (store.IMAPSettings{Host: "mail.x.example", Port: 143, Username: "me", TLS: store.IMAPTLSStartTLS}) {
		t.Errorf("other settings = %+v, %v", s, err)
	}
	if _, err := (imapForm{Preset: "other", Email: "me@x.example", Host: "x", TLS: "none"}).settings(); err == nil {
		t.Error("a form without TLS was accepted")
	}
}

func TestIMAPTestConnection(t *testing.T) {
	ie := newIMAPEnv(t)
	b := ie.open()
	b.get("/admin/accounts?add=other")

	// From admin.js: JSON, with the mailboxes found.
	r := postJSONForm(b, "/admin/accounts/imap/test", ie.otherForm(imapPass))
	wantStatus(t, "test (JSON)", r, http.StatusOK)
	noPassword(t, "test (JSON)", r)
	var res imapTestResult
	if err := json.Unmarshal(r.body, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Inbox != "INBOX" || res.Sent != "Sent" || res.All != "[Gmail]/All Mail" ||
		!strings.Contains(res.Message, "the inbox (INBOX), Sent (Sent) and All Mail ([Gmail]/All Mail)") {
		t.Fatalf("test result %+v", res)
	}

	// A plain form post: the page again, with the result and the fields
	// but not the password.
	r = b.postForm("/admin/accounts/imap/test", ie.otherForm(imapPass))
	wantStatus(t, "test (form)", r, http.StatusOK)
	noPassword(t, "test (form)", r)
	for _, s := range []string{`data-test-result="ok"`, "Signed in to " + ie.srv.Host, `value="` + imapUser + `"`, "Nothing was saved"} {
		if !strings.Contains(string(r.body), s) {
			t.Errorf("test page lacks %q", s)
		}
	}

	// Testing saves nothing.
	if accts, _ := ie.store.ListAccounts(context.Background()); len(accts) != 0 {
		t.Fatalf("test created accounts: %+v", accts)
	}
	if _, err := secrets.LoadIMAPPassword(ie.secrets, imapUser); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("test stored a password: %v", err)
	}

	// Errors in plain words.
	r = postJSONForm(b, "/admin/accounts/imap/test", ie.otherForm("wrong-password-1"))
	wantStatus(t, "wrong password", r, http.StatusBadGateway)
	noPassword(t, "wrong password", r)
	res = imapTestResult{}
	json.Unmarshal(r.body, &res)
	if res.OK || !strings.Contains(res.Message, "Wrong email, username or app password") || !strings.Contains(res.Message, "two-step verification") {
		t.Errorf("wrong password: %+v", res)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	f := ie.otherForm(imapPass)
	f.Set("port", closedPort)
	r = postJSONForm(b, "/admin/accounts/imap/test", f)
	res = imapTestResult{}
	json.Unmarshal(r.body, &res)
	if r.status != http.StatusBadGateway || !strings.Contains(res.Message, "the server is unreachable") {
		t.Errorf("unreachable: %d %+v", r.status, res)
	}

	f = ie.otherForm(imapPass)
	f.Set("email", "me@outlook.com")
	r = b.postForm("/admin/accounts/imap/test", f)
	wantStatus(t, "outlook", r, http.StatusBadRequest)
	if !strings.Contains(string(r.body), "Microsoft no longer accepts app passwords for IMAP") {
		t.Errorf("outlook address: no Microsoft note:\n%s", r.body)
	}

	r = postJSONForm(b, "/admin/accounts/imap/test", ie.otherForm(""))
	res = imapTestResult{}
	json.Unmarshal(r.body, &res)
	if r.status != http.StatusBadRequest || res.Message != "Paste the app password." {
		t.Errorf("no password: %d %+v", r.status, res)
	}

	// CSRF and same-origin still apply.
	r = b.do("POST", "/admin/accounts/imap/test", []byte(ie.otherForm(imapPass).Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	wantStatus(t, "test without CSRF", r, http.StatusForbidden)
	r = b.do("POST", "/admin/accounts/imap/test", []byte(ie.otherForm(imapPass).Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", csrfHeader: b.csrf, "Origin": "http://evil.example"})
	wantStatus(t, "cross-origin test", r, http.StatusForbidden)

	if logs := ie.logs.String(); strings.Contains(logs, imapPass) || strings.Contains(logs, "wrong-password-1") {
		t.Fatalf("a password is in the log:\n%s", logs)
	}
}

func TestIMAPAddReconnectEditDisconnect(t *testing.T) {
	ie := newIMAPEnv(t)
	b := ie.open()
	ctx := context.Background()
	b.get("/admin/accounts?add=other")

	// A failing test saves nothing.
	r := b.postForm("/admin/accounts/imap", ie.otherForm("wrong-password-1"))
	wantStatus(t, "add with wrong password", r, http.StatusBadGateway)
	noPassword(t, "add with wrong password", r)
	if !strings.Contains(string(r.body), `data-test-result="failed"`) {
		t.Errorf("failed add doesn't show the test result:\n%s", r.body)
	}
	if accts, _ := ie.store.ListAccounts(ctx); len(accts) != 0 {
		t.Fatalf("failed add created %+v", accts)
	}

	// Add: tested, saved, password only in the Keychain, sync started.
	r = b.postForm("/admin/accounts/imap", ie.otherForm(imapPass))
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.header.Get("Location"), "/admin/accounts?msg=added") {
		t.Fatalf("add: %d %q %s", r.status, r.header.Get("Location"), r.body)
	}
	acct, err := ie.store.GetAccountByEmail(ctx, imapUser)
	if err != nil {
		t.Fatal(err)
	}
	wantSettings := store.IMAPSettings{Host: ie.srv.Host, Port: ie.srv.Port, Username: imapUser, TLS: store.IMAPTLSImplicit}
	if acct.Provider != mailsrc.ProviderIMAP || acct.IMAP != wantSettings || acct.State != store.AccountConnected {
		t.Fatalf("account %+v", acct)
	}
	if pw, err := secrets.LoadIMAPPassword(ie.secrets, imapUser); err != nil || pw != imapPass {
		t.Fatalf("Keychain password %q, %v", pw, err)
	}
	if c := ie.lastChange(); c.ID != acct.ID || c.State != store.AccountConnected {
		t.Fatalf("OnAccountChange %+v", c)
	}
	page := b.get(r.header.Get("Location"))
	noPassword(t, "accounts page", page)
	for _, s := range []string{"Added " + imapUser, "IMAP · " + ie.srv.Host, "Connected", `data-edit`} {
		if !strings.Contains(string(page.body), s) {
			t.Errorf("page after add lacks %q", s)
		}
	}
	if strings.Contains(string(page.body), "data-reconnect") {
		t.Error("a connected account shows the reconnect form")
	}

	// Adding it again is refused.
	r = b.postForm("/admin/accounts/imap", ie.otherForm(imapPass))
	wantStatus(t, "add twice", r, http.StatusConflict)
	noPassword(t, "add twice", r)

	path := "/admin/accounts/" + itoa(acct.ID)

	// The password stops working: Check marks it for reconnecting, and the
	// row asks for a new app password.
	if err := secrets.SaveIMAPPassword(ie.secrets, imapUser, "wrong-password-1"); err != nil {
		t.Fatal(err)
	}
	r = formPost(b, path+"/check")
	wantStatus(t, "check", r, http.StatusSeeOther)
	acct, _ = ie.store.GetAccount(ctx, acct.ID)
	if acct.State != store.AccountNeedsReconnect || !strings.Contains(acct.LastError, "Wrong email, username or app password") {
		t.Fatalf("after failing check: %s %q", acct.State, acct.LastError)
	}
	if c := ie.lastChange(); c.State != store.AccountNeedsReconnect {
		t.Errorf("OnAccountChange after failing check: %s", c.State)
	}
	page = b.get("/admin/accounts")
	noPassword(t, "needs reconnect page", page)
	for _, s := range []string{"Needs reconnect", `action="` + path + `/imap" data-reconnect`, "New app password"} {
		if !strings.Contains(string(page.body), s) {
			t.Errorf("needs-reconnect page lacks %q", s)
		}
	}

	// Reconnect with another wrong password: nothing changes.
	r = b.postForm(path+"/imap", url.Values{"password": {"new-pass-2"}})
	wantStatus(t, "reconnect with wrong password", r, http.StatusBadGateway)
	noPassword(t, "reconnect with wrong password", r)
	if pw, _ := secrets.LoadIMAPPassword(ie.secrets, imapUser); pw != "wrong-password-1" {
		t.Fatalf("a failed reconnect replaced the password")
	}

	// Reconnect with the right one (pasted with spaces, as Google shows it).
	r = b.postForm(path+"/imap", url.Values{"password": {imapPass[:4] + " " + imapPass[4:]}})
	wantStatus(t, "reconnect", r, http.StatusSeeOther)
	acct, _ = ie.store.GetAccount(ctx, acct.ID)
	if acct.State != store.AccountConnected || acct.LastError != "" || acct.IMAP != wantSettings {
		t.Fatalf("after reconnect: %+v", acct)
	}
	if pw, _ := secrets.LoadIMAPPassword(ie.secrets, imapUser); pw != imapPass {
		t.Fatalf("reconnect didn't replace the password")
	}
	if c := ie.lastChange(); c.State != store.AccountConnected {
		t.Errorf("OnAccountChange after reconnect: %s", c.State)
	}

	// Edit the settings, keeping the stored password (empty field).
	r = b.postForm(path+"/imap", url.Values{"host": {strings.ToUpper("localhost")}, "port": {strconv.Itoa(ie.srv.Port)},
		"tls": {"tls"}, "username": {imapUser}, "password": {""}})
	wantStatus(t, "edit", r, http.StatusSeeOther)
	acct, _ = ie.store.GetAccount(ctx, acct.ID)
	if acct.IMAP.Host != "localhost" || acct.State != store.AccountConnected {
		t.Fatalf("after edit: %+v", acct)
	}
	// An edit that fails the test saves nothing.
	r = b.postForm(path+"/imap", url.Values{"host": {"localhost"}, "port": {"1"}, "tls": {"tls"}, "username": {imapUser}})
	wantStatus(t, "bad edit", r, http.StatusBadGateway)
	if a, _ := ie.store.GetAccount(ctx, acct.ID); a.IMAP.Port != ie.srv.Port {
		t.Fatalf("a failed edit saved port %d", a.IMAP.Port)
	}

	// Disconnect removes the password from the Keychain.
	r = formPost(b, path+"/disconnect")
	wantStatus(t, "disconnect", r, http.StatusSeeOther)
	if _, err := secrets.LoadIMAPPassword(ie.secrets, imapUser); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("password after disconnect: %v", err)
	}
	acct, _ = ie.store.GetAccount(ctx, acct.ID)
	if acct.State != store.AccountDisconnected {
		t.Fatalf("after disconnect: %s", acct.State)
	}
	page = b.get("/admin/accounts")
	if !strings.Contains(string(page.body), `action="`+path+`/imap" data-reconnect`) {
		t.Error("a disconnected IMAP account offers no reconnect form")
	}
	// And it can be reconnected with a password again.
	r = b.postForm(path+"/imap", url.Values{"password": {imapPass}})
	wantStatus(t, "reconnect after disconnect", r, http.StatusSeeOther)

	// The password is nowhere but the Keychain: not in the account row,
	// the audit log or the server log.
	entries, err := ie.store.ListAudit(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range entries {
		actions = append(actions, e.Action)
		if strings.Contains(e.Args+e.Outcome, imapPass) || strings.Contains(e.Args+e.Outcome, "new-pass-2") {
			t.Fatalf("audit entry %+v has the password", e)
		}
	}
	for _, want := range []string{"admin.account.imap.add", "admin.account.imap.update", "admin.account.check", "admin.account.disconnect"} {
		if !strings.Contains(strings.Join(actions, " "), want) {
			t.Errorf("audit lacks %s: %v", want, actions)
		}
	}
	acct, _ = ie.store.GetAccount(ctx, acct.ID)
	if strings.Contains(fmt.Sprintf("%+v", acct), imapPass) {
		t.Fatalf("account row has the password: %+v", acct)
	}
	for _, p := range []string{"/admin/accounts", "/admin/", "/admin/audit"} {
		noPassword(t, p, b.get(p))
	}
	if logs := ie.logs.String(); strings.Contains(logs, imapPass) || strings.Contains(logs, "new-pass-2") || strings.Contains(logs, "wrong-password-1") {
		t.Fatalf("a password is in the log:\n%s", logs)
	}
}

func TestIMAPAccountsNeedSetIMAP(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	if strings.Contains(string(b.get("/admin/accounts").body), "Add an account") {
		t.Error("Add an account shown without SetIMAP")
	}
	b.get("/admin/accounts")
	wantStatus(t, "add", b.postForm("/admin/accounts/imap", url.Values{"email": {"a@b.example"}}), http.StatusServiceUnavailable)
}

func TestIMAPErrorText(t *testing.T) {
	s := store.IMAPSettings{Host: "imap.example.com", Port: 993}
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)", imapsrc.ErrAuth), "Wrong email, username or app password"},
		{fmt.Errorf("%w: NO [ALERT] Application-specific password required: https://support.google.com/accounts/answer/185833 (Failure)", imapsrc.ErrAuth), "Two-step verification must be on"},
		{fmt.Errorf("%w: NO [ALERT] Please log in via your web browser (Failure)", imapsrc.ErrAuth), "Two-step verification must be on"},
		{fmt.Errorf("%w: NO [ALERT] Your account is not enabled for IMAP use.", imapsrc.ErrAuth), "IMAP is turned off for this account"},
		{fmt.Errorf("%w: dial tcp: lookup imap.example.com: no such host", imapsrc.ErrConnection), "There is no server called imap.example.com"},
		{fmt.Errorf("%w: dial tcp 1.2.3.4:993: connect: connection refused", imapsrc.ErrConnection), "Couldn't reach imap.example.com:993: the server is unreachable"},
		{fmt.Errorf("%w: tls: first record does not look like a TLS handshake", imapsrc.ErrConnection), "didn't answer with TLS"},
		{fmt.Errorf("%w: x509: certificate is valid for a.example, not imap.example.com", imapsrc.ErrConnection), "TLS certificate isn't valid"},
		{fmt.Errorf("%w: server refused STARTTLS (x); plaintext is refused", imapsrc.ErrConnection), "doesn't offer STARTTLS"},
		{fmt.Errorf("%w: NO [LIMIT] Too many simultaneous connections", imapsrc.ErrThrottled), "limiting connections"},
	}
	for _, c := range cases {
		if got := imapErrorText(c.err, s); !strings.Contains(got, c.want) {
			t.Errorf("imapErrorText(%v) = %q, want it to contain %q", c.err, got, c.want)
		}
	}
	if got := scrub("login failed for hunter22", "hunter22"); strings.Contains(got, "hunter22") {
		t.Errorf("scrub left the password: %q", got)
	}
}

func TestThreadLinkOnlyForGmailAPI(t *testing.T) {
	gm := store.Account{Email: "me@gmail.com", Provider: mailsrc.ProviderGmailAPI}
	if got := threadLink(gm, "18c2f"); got != "https://mail.google.com/mail/u/me@gmail.com/#all/18c2f" {
		t.Errorf("Gmail API link = %q", got)
	}
	im := store.Account{Email: "me@gmail.com", Provider: mailsrc.ProviderIMAP}
	if got := threadLink(im, "18c2f"); got != "" {
		t.Errorf("IMAP account got a Gmail link %q", got)
	}
}
