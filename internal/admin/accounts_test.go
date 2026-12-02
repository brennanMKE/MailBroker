package admin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// fakeGoogle stands in for Google's OAuth token endpoint and the Gmail API.
// It checks the PKCE verifier against the challenge from the consent URL.
type fakeGoogle struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	challenges  map[string]string // code -> S256 challenge it was issued for
	redirectURI string            // redirect_uri the exchange must repeat
	email       string            // what users.getProfile reports
	profileErr  int               // HTTP status for getProfile, 0 = OK
	exchanges   int
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	g := &fakeGoogle{t: t, challenges: map[string]string{}, email: "me@example.com"}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

// approve plays Google's consent page: it issues code for the consent URL
// and returns the callback URL Google would redirect the browser to.
func (g *fakeGoogle) approve(consentURL, code string) string {
	g.t.Helper()
	u, err := url.Parse(consentURL)
	if err != nil {
		g.t.Fatal(err)
	}
	q := u.Query()
	g.mu.Lock()
	g.challenges[code] = q.Get("code_challenge")
	g.redirectURI = q.Get("redirect_uri")
	g.mu.Unlock()
	return q.Get("redirect_uri") + "?" + url.Values{"state": {q.Get("state")}, "code": {code}}.Encode()
}

func (g *fakeGoogle) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch r.URL.Path {
	case "/token":
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("grant_type") == "refresh_token" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
			return
		}
		code := r.Form.Get("code")
		want, ok := g.challenges[code]
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != want || r.Form.Get("redirect_uri") != g.redirectURI {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		delete(g.challenges, code)
		g.exchanges++
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-" + code, "refresh_token": "refresh-" + code,
			"token_type": "Bearer", "expires_in": 3600,
		})
	case "/gmail/v1/users/me/profile":
		if g.profileErr != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(g.profileErr)
			w.Write([]byte(`{"error":{"code":400,"message":"Mail service not enabled","errors":[{"reason":"failedPrecondition"}]}}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"emailAddress": g.email, "historyId": "100"})
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGoogle) set(f func(g *fakeGoogle)) {
	g.mu.Lock()
	f(g)
	g.mu.Unlock()
}

type accountsEnv struct {
	*testEnv
	google  *fakeGoogle
	secrets *secrets.Memory
	mu      sync.Mutex
	changes []store.Account
}

func newAccountsEnv(t *testing.T) *accountsEnv {
	t.Helper()
	ae := &accountsEnv{testEnv: newEnv(t), google: newFakeGoogle(t), secrets: secrets.NewMemory()}
	err := ae.admin.SetGmail(GmailConfig{
		OAuth: &oauth2.Config{
			ClientID: "client", ClientSecret: "secret", Scopes: []string{gmailsrc.Scope},
			Endpoint: oauth2.Endpoint{AuthURL: ae.google.srv.URL + "/auth", TokenURL: ae.google.srv.URL + "/token"},
		},
		Secrets:       ae.secrets,
		ClientOptions: []option.ClientOption{option.WithEndpoint(ae.google.srv.URL + "/")},
		OnAccountChange: func(_ context.Context, a store.Account) {
			ae.mu.Lock()
			ae.changes = append(ae.changes, a)
			ae.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ae
}

// connect starts a flow from b and returns Google's consent URL.
func (ae *accountsEnv) connect(b *browser, body any) string {
	ae.t.Helper()
	b.get("/admin/accounts")
	r := b.post("/admin/accounts/connect", body)
	wantStatus(ae.t, "connect", r, http.StatusOK)
	var out struct{ Redirect string }
	if err := json.Unmarshal(r.body, &out); err != nil || out.Redirect == "" {
		ae.t.Fatalf("connect response %s", r.body)
	}
	return out.Redirect
}

// callback follows Google's redirect in a fresh browser: the callback is a
// cross-site navigation that carries nothing but Google's query, so nothing
// from the browser that started the flow may be needed.
func (ae *accountsEnv) callback(callbackURL string) resp {
	ae.t.Helper()
	u, err := url.Parse(callbackURL)
	if err != nil {
		ae.t.Fatal(err)
	}
	if want := ae.admin.Origin() + "/admin/accounts/callback"; u.Scheme+"://"+u.Host+u.Path != want {
		ae.t.Fatalf("callback URL %s, want %s", callbackURL, want)
	}
	return ae.browser().do("GET", u.RequestURI(), nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
}

// connected follows the callback and checks it lands on the Accounts page.
func (ae *accountsEnv) connected(callbackURL string) {
	ae.t.Helper()
	r := ae.callback(callbackURL)
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.header.Get("Location"), "/admin/accounts?msg=connected") {
		ae.t.Fatalf("callback: %d %q %s", r.status, r.header.Get("Location"), r.body)
	}
}

func formPost(b *browser, path string) resp {
	b.e.t.Helper()
	return b.postForm(path, nil)
}

func (ae *accountsEnv) account(email string) store.Account {
	ae.t.Helper()
	a, err := ae.store.GetAccountByEmail(context.Background(), email)
	if err != nil {
		ae.t.Fatalf("account %s: %v", email, err)
	}
	return a
}

func TestConnectGmailAccount(t *testing.T) {
	ae := newAccountsEnv(t)
	b := ae.open()

	page := b.get("/admin/accounts")
	wantStatus(t, "accounts page", page, http.StatusOK)
	if !strings.Contains(string(page.body), "Connect Gmail") || !strings.Contains(string(page.body), `href="/admin/accounts"`) {
		t.Fatalf("accounts page lacks the connect button or nav entry: %s", page.body)
	}

	consent := ae.connect(b, map[string]string{})
	u, _ := url.Parse(consent)
	q := u.Query()
	checks := map[string]string{
		"redirect_uri":          ae.admin.Origin() + "/admin/accounts/callback",
		"code_challenge_method": "S256",
		"access_type":           "offline",
		"prompt":                "consent",
		"client_id":             "client",
		"scope":                 gmailsrc.Scope,
	}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("consent URL %s = %q, want %q", k, got, want)
		}
	}
	if q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("login_hint") != "" {
		t.Errorf("consent URL state/challenge/login_hint wrong: %s", consent)
	}

	r := ae.callback(ae.google.approve(consent, "c1"))
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.header.Get("Location"), "/admin/accounts?msg=connected") {
		t.Fatalf("callback: %d %q %s", r.status, r.header.Get("Location"), r.body)
	}
	acct := ae.account("me@example.com")
	if acct.State != store.AccountConnected {
		t.Fatalf("state %s", acct.State)
	}
	tok, err := gmailsrc.SecretsTokenStore{Store: ae.secrets}.LoadToken("me@example.com")
	if err != nil || tok.RefreshToken != "refresh-c1" {
		t.Fatalf("token %+v, %v", tok, err)
	}
	page = b.get(r.header.Get("Location"))
	if !strings.Contains(string(page.body), "Connected me@example.com.") || !strings.Contains(string(page.body), "Disconnect") {
		t.Fatalf("accounts page after connect: %s", page.body)
	}

	// The callback can't be replayed: the state was used up.
	wantStatus(t, "replayed callback", ae.callback(ae.google.approve(consent, "c1")), http.StatusBadRequest)
	if ae.google.exchanges != 1 {
		t.Errorf("%d code exchanges, want 1", ae.google.exchanges)
	}

	ae.mu.Lock()
	if len(ae.changes) != 1 || ae.changes[0].Email != "me@example.com" {
		t.Errorf("OnAccountChange calls %+v", ae.changes)
	}
	ae.mu.Unlock()
	audit, _ := ae.store.ListAudit(context.Background(), 0, 0)
	found := false
	for _, e := range audit {
		found = found || (e.Action == "admin.account.connect" && e.Args == "me@example.com")
	}
	if !found {
		t.Error("no admin.account.connect audit entry")
	}
}

func TestConnectFlowRejectsBadState(t *testing.T) {
	ae := newAccountsEnv(t)
	b := ae.open()

	cb := ae.admin.Origin() + "/admin/accounts/callback?"
	wantStatus(t, "unknown state", ae.callback(cb+"state=nope&code=x"), http.StatusBadRequest)
	wantStatus(t, "no state", ae.callback(cb+"code=x"), http.StatusBadRequest)

	// A state from a flow this server didn't start is refused, even with a
	// code Google really issued: an attacker can't make your MailBroker
	// connect their account by sending you a callback link.
	theirs, err := gmailsrc.NewAuthFlow(ae.admin.Origin() + "/admin/accounts/callback")
	if err != nil {
		t.Fatal(err)
	}
	forged := ae.google.approve(theirs.AuthCodeURL(&oauth2.Config{ClientID: "client",
		Endpoint: oauth2.Endpoint{AuthURL: ae.google.srv.URL + "/auth"}}, ""), "attacker")
	wantStatus(t, "state from another flow", ae.callback(forged), http.StatusBadRequest)

	// The state is bound to its flow's PKCE verifier: a code issued for one
	// flow can't be redeemed through another flow's state.
	c1 := ae.connect(b, map[string]string{})
	c2 := ae.connect(b, map[string]string{})
	ae.google.approve(c1, "for-c1")
	u2, _ := url.Parse(c2)
	swapped := cb + url.Values{"state": {u2.Query().Get("state")}, "code": {"for-c1"}}.Encode()
	wantStatus(t, "code from another flow", ae.callback(swapped), http.StatusBadGateway)
	if accts, _ := ae.store.ListAccounts(context.Background()); len(accts) != 0 {
		t.Fatalf("accounts created: %+v", accts)
	}

	// Starting a flow needs the admin origin and the CSRF token.
	r := b.do("POST", "/admin/accounts/connect", []byte("{}"), map[string]string{
		"Content-Type": "application/json", csrfHeader: b.csrf, "Origin": "http://evil.example"})
	wantStatus(t, "connect cross-origin", r, http.StatusForbidden)
	r = b.do("POST", "/admin/accounts/connect", []byte("{}"), map[string]string{"Content-Type": "application/json"})
	wantStatus(t, "connect without CSRF", r, http.StatusForbidden)

	// A flow expires.
	consent := ae.connect(b, map[string]string{})
	ae.advance(authFlowTTL + time.Minute)
	wantStatus(t, "expired flow", ae.callback(ae.google.approve(consent, "c3")), http.StatusBadRequest)
}

func TestConnectDeniedAndExchangeFailure(t *testing.T) {
	ae := newAccountsEnv(t)
	b := ae.open()

	consent := ae.connect(b, map[string]string{})
	u, _ := url.Parse(consent)
	cb := ae.admin.Origin() + "/admin/accounts/callback?"
	r := ae.callback(cb + url.Values{"state": {u.Query().Get("state")}, "error": {"access_denied"}}.Encode())
	wantStatus(t, "denied callback", r, http.StatusBadRequest)
	if !strings.Contains(string(r.body), "access_denied") {
		t.Errorf("denied page: %s", r.body)
	}

	// A code Google didn't issue fails the exchange.
	consent = ae.connect(b, map[string]string{})
	ae.google.approve(consent, "real")
	u, _ = url.Parse(consent)
	r = ae.callback(cb + url.Values{"state": {u.Query().Get("state")}, "code": {"forged"}}.Encode())
	wantStatus(t, "forged code", r, http.StatusBadGateway)

	if accts, _ := ae.store.ListAccounts(context.Background()); len(accts) != 0 {
		t.Fatalf("accounts created: %+v", accts)
	}
}

func TestAccountStatesReconnectAndDisconnect(t *testing.T) {
	ae := newAccountsEnv(t)
	b := ae.open()
	ae.connected(ae.google.approve(ae.connect(b, map[string]string{}), "c1"))
	acct := ae.account("me@example.com")
	path := "/admin/accounts/" + itoa(acct.ID)

	// Check with a working token: connected.
	b.get("/admin/accounts")
	wantStatus(t, "check", formPost(b, path+"/check"), http.StatusSeeOther)
	if a := ae.account("me@example.com"); a.State != store.AccountConnected {
		t.Fatalf("after good check: %s %s", a.State, a.LastError)
	}

	// Gmail fails for another reason: error.
	ae.google.set(func(g *fakeGoogle) { g.profileErr = http.StatusBadRequest })
	formPost(b, path+"/check")
	if a := ae.account("me@example.com"); a.State != store.AccountError || a.LastError == "" {
		t.Fatalf("after failing check: %s %q", a.State, a.LastError)
	}
	ae.google.set(func(g *fakeGoogle) { g.profileErr = 0 })

	// The refresh token was revoked (invalid_grant): needs reconnect.
	expired := &oauth2.Token{AccessToken: "old", RefreshToken: "revoked", Expiry: time.Now().Add(-time.Hour)}
	if err := secrets.SaveToken(ae.secrets, "me@example.com", expired); err != nil {
		t.Fatal(err)
	}
	formPost(b, path+"/check")
	a := ae.account("me@example.com")
	if a.State != store.AccountNeedsReconnect {
		t.Fatalf("after revoked token: %s %q", a.State, a.LastError)
	}
	page := string(b.get("/admin/accounts").body)
	if !strings.Contains(page, "Needs reconnect") || !strings.Contains(page, "Reconnect") {
		t.Fatalf("page doesn't offer reconnect: %s", page)
	}

	// Reconnect: the consent URL preselects the account, and finishing it
	// reuses the row.
	consent := ae.connect(b, map[string]string{"email": "me@example.com"})
	u, _ := url.Parse(consent)
	if u.Query().Get("login_hint") != "me@example.com" {
		t.Errorf("reconnect login_hint = %q", u.Query().Get("login_hint"))
	}
	ae.connected(ae.google.approve(consent, "c2"))
	accts, _ := ae.store.ListAccounts(context.Background())
	if len(accts) != 1 || accts[0].State != store.AccountConnected || accts[0].LastError != "" {
		t.Fatalf("after reconnect: %+v", accts)
	}
	if tok, _ := secrets.LoadToken(ae.secrets, "me@example.com"); tok.RefreshToken != "refresh-c2" {
		t.Fatalf("reconnect token %+v", tok)
	}

	// Disconnect needs the CSRF token.
	r := b.do("POST", path+"/disconnect", nil, nil)
	wantStatus(t, "disconnect without CSRF", r, http.StatusForbidden)

	// Disconnect removes the token and stops sync, but keeps the row.
	b.get("/admin/accounts")
	r = formPost(b, path+"/disconnect")
	if r.status != http.StatusSeeOther || !strings.Contains(r.header.Get("Location"), "msg=disconnected") {
		t.Fatalf("disconnect: %d %q", r.status, r.header.Get("Location"))
	}
	if _, err := secrets.LoadToken(ae.secrets, "me@example.com"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("token after disconnect: %v", err)
	}
	if a := ae.account("me@example.com"); a.State != store.AccountDisconnected {
		t.Fatalf("after disconnect: %s", a.State)
	}
	page = string(b.get(r.header.Get("Location")).body)
	if !strings.Contains(page, "Disconnected me@example.com.") || !strings.Contains(page, "Reconnect") {
		t.Fatalf("page after disconnect: %s", page)
	}
	ae.mu.Lock()
	last := ae.changes[len(ae.changes)-1]
	ae.mu.Unlock()
	if last.State != store.AccountDisconnected {
		t.Errorf("last OnAccountChange %+v", last)
	}

	// A disconnected account isn't checked (that would flip it to needs reconnect).
	wantStatus(t, "check disconnected", formPost(b, path+"/check"), http.StatusConflict)
	wantStatus(t, "unknown account", formPost(b, "/admin/accounts/999/disconnect"), http.StatusNotFound)
}

func TestAccountsWithoutGmailConfig(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	page := b.get("/admin/accounts")
	wantStatus(t, "accounts page", page, http.StatusOK)
	if !strings.Contains(string(page.body), "Set up Gmail access") {
		t.Fatalf("page: %s", page.body)
	}
	wantStatus(t, "connect", b.post("/admin/accounts/connect", map[string]string{}), http.StatusServiceUnavailable)
}

// TestAccountsLoadOAuthOnDemand covers 0028: with no client file the page
// shows the setup steps and its path; once a file appears, Connect Gmail is
// offered without a restart; an unusable file shows its error.
func TestAccountsLoadOAuthOnDemand(t *testing.T) {
	ae := &accountsEnv{testEnv: newEnv(t), google: newFakeGoogle(t), secrets: secrets.NewMemory()}
	file := filepath.Join(t.TempDir(), "credentials.json")
	if err := ae.admin.SetGmail(GmailConfig{
		LoadOAuth:       func() (*oauth2.Config, error) { return gmailsrc.OAuthConfig(file) },
		CredentialsFile: file,
		Secrets:         ae.secrets,
		ClientOptions:   []option.ClientOption{option.WithEndpoint(ae.google.srv.URL + "/")},
	}); err != nil {
		t.Fatal(err)
	}
	b := ae.open()

	page := string(b.get("/admin/accounts").body)
	for _, want := range []string{"Set up Gmail access", file, "gmail.readonly", "Desktop app", "Check again", "console.cloud.google.com/auth/clients", "console.cloud.google.com/auth/audience", "console.cloud.google.com/auth/scopes", "gmail.googleapis.com"} {
		if !strings.Contains(page, want) {
			t.Fatalf("setup page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "Connect Gmail</button>") || strings.Contains(page, "couldn't use it") {
		t.Fatalf("setup page offers Connect or shows an error:\n%s", page)
	}
	wantStatus(t, "connect without file", b.post("/admin/accounts/connect", map[string]string{}), http.StatusServiceUnavailable)

	if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	page = string(b.get("/admin/accounts").body)
	if !strings.Contains(page, "couldn't use it") {
		t.Fatalf("bad file: page lacks the error:\n%s", page)
	}

	client := `{"installed":{"client_id":"client","client_secret":"secret","auth_uri":"` + ae.google.srv.URL + `/auth","token_uri":"` + ae.google.srv.URL + `/token","redirect_uris":["http://localhost"]}}`
	if err := os.WriteFile(file, []byte(client), 0o600); err != nil {
		t.Fatal(err)
	}
	page = string(b.get("/admin/accounts").body)
	if !strings.Contains(page, "Connect Gmail</button>") || strings.Contains(page, "<button>Check again</button>") || !strings.Contains(page, `<details class="setup">`) {
		t.Fatalf("after adding the file, page should offer Connect:\n%s", page)
	}
	ae.connected(ae.google.approve(ae.connect(b, map[string]string{}), "code-1"))
	if got := ae.account(ae.google.email).State; got != store.AccountConnected {
		t.Fatalf("account state %q", got)
	}
}

func TestAccountStateFor(t *testing.T) {
	cases := []struct {
		err  error
		want store.AccountState
	}{
		{nil, store.AccountConnected},
		{gmailsrc.ErrReauth, store.AccountNeedsReconnect},
		{errors.Join(errors.New("x"), gmailsrc.ErrNoToken), store.AccountNeedsReconnect},
		{errors.New("boom"), store.AccountError},
	}
	for _, c := range cases {
		if got, _ := accountStateFor(c.err); got != c.want {
			t.Errorf("accountStateFor(%v) = %s, want %s", c.err, got, c.want)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
