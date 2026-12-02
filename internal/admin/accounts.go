package admin

// Accounts page: connect, reconnect, check and disconnect Gmail accounts.
//
// Connecting is an OAuth consent flow whose loopback redirect lands on this
// server at /admin/accounts/callback, protected by OAuth state and PKCE:
//
//  1. POST /admin/accounts/connect (session + CSRF) creates the flow, bound
//     to the admin session, and returns Google's consent URL. admin.js
//     navigates there (a plain form post can't redirect off-site under the
//     CSP's form-action 'self').
//  2. Google redirects the browser to /admin/accounts/callback. That is a
//     cross-site navigation, so the SameSite=Strict session cookie is not
//     sent: the callback only records the code against a known state and
//     bounces the browser (Refresh header plus a link) to step 3.
//  3. GET /admin/accounts/finish (session required, and it must be the
//     session that started the flow) exchanges the code with the PKCE
//     verifier, reads the account email from users.getProfile, saves the
//     token in the Keychain and the account row in the store.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/accounts", a.accountsPage)
		rt.Action("POST "+Prefix+"/accounts/connect", a.accountConnect)
		rt.Public("GET "+Prefix+"/accounts/callback", a.accountCallback)
		rt.Page("GET "+Prefix+"/accounts/finish", a.accountFinish)
		rt.Action("POST "+Prefix+"/accounts/{id}/check", a.accountCheck)
		rt.Action("POST "+Prefix+"/accounts/{id}/disconnect", a.accountDisconnect)
	})
	registerNav(NavItem{Label: "Accounts", Path: Prefix + "/accounts", Order: 30})
}

// GmailConfig lets the Accounts page connect Gmail accounts.
type GmailConfig struct {
	// OAuth is the Desktop-app OAuth client (gmailsrc.OAuthConfig). Its
	// RedirectURL is ignored: each flow redirects to
	// http://localhost:<port>/admin/accounts/callback.
	OAuth *oauth2.Config
	// Secrets holds the tokens (the Keychain in production), through
	// gmailsrc.SecretsTokenStore.
	Secrets secrets.Store
	// ClientOptions are appended to the Gmail client options (tests point
	// them at a fake Gmail server).
	ClientOptions []option.ClientOption
	// OnAccountChange, if set, is called after an account is connected,
	// reconnected, checked or disconnected, with its new row. The server
	// uses it to start or stop syncing that account.
	OnAccountChange func(ctx context.Context, acct store.Account)
}

// SetGmail enables connecting Gmail accounts. Call it before serving.
// Without it the Accounts page lists accounts but can't connect them.
func (a *Admin) SetGmail(cfg GmailConfig) error {
	if cfg.OAuth == nil || cfg.Secrets == nil {
		return errors.New("admin: GmailConfig needs OAuth and Secrets")
	}
	a.gmail = &gmailAccounts{cfg: cfg, flows: map[string]*pendingAuth{}}
	return nil
}

// authFlowTTL is how long a started consent flow can be finished.
const authFlowTTL = 10 * time.Minute

// maxAuthFlows bounds the flows waiting at once; the oldest is dropped.
const maxAuthFlows = 16

type gmailAccounts struct {
	cfg   GmailConfig
	mu    sync.Mutex
	flows map[string]*pendingAuth // by OAuth state
}

func (g *gmailAccounts) tokens() gmailsrc.SecretsTokenStore {
	return gmailsrc.SecretsTokenStore{Store: g.cfg.Secrets}
}

// pendingAuth is a consent flow between connect and finish.
type pendingAuth struct {
	flow    *gmailsrc.AuthFlow
	session string // Session.key() of the admin who started it
	expires time.Time
	// Set by the callback.
	returned bool
	code     string
	denied   string
}

func (g *gmailAccounts) put(p *pendingAuth, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var oldest string
	for k, f := range g.flows {
		if now.After(f.expires) {
			delete(g.flows, k)
		} else if oldest == "" || f.expires.Before(g.flows[oldest].expires) {
			oldest = k
		}
	}
	if len(g.flows) >= maxAuthFlows {
		delete(g.flows, oldest)
	}
	g.flows[p.flow.State] = p
}

// callback records Google's answer for state. It fails for an unknown or
// expired state, or one that already had its callback.
func (g *gmailAccounts) callback(state, code, denied string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.flows[state]
	if !ok || now.After(p.expires) || p.returned {
		return false
	}
	p.returned, p.code, p.denied = true, code, denied
	return true
}

// take removes and returns the flow for state if session started it and its
// callback has arrived.
func (g *gmailAccounts) take(state, session string, now time.Time) (*pendingAuth, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.flows[state]
	if !ok || p.session != session || !p.returned {
		return nil, false
	}
	delete(g.flows, state)
	if now.After(p.expires) {
		return nil, false
	}
	return p, true
}

// Page.

type accountRow struct {
	store.Account
	StateLabel string
	Problem    bool // needs reconnect or error
}

type accountsData struct {
	Configured bool
	Accounts   []accountRow
	// Continue is set on the callback page: where the browser goes next.
	Continue string
}

var stateLabels = map[store.AccountState]string{
	store.AccountConnected:      "Connected",
	store.AccountNeedsReconnect: "Needs reconnect",
	store.AccountError:          "Error",
	store.AccountDisconnected:   "Disconnected",
}

var accountMessages = map[string]string{
	"connected":    "Connected %s.",
	"disconnected": "Disconnected %s. Its stored mail stays until you delete it.",
	"checked":      "Checked %s.",
}

func (a *Admin) accountsPage(w http.ResponseWriter, r *http.Request) {
	v := View{}
	if f, ok := accountMessages[r.URL.Query().Get("msg")]; ok {
		email := "the account"
		if id, err := strconv.ParseInt(r.URL.Query().Get("account"), 10, 64); err == nil {
			if acct, err := a.store.GetAccount(r.Context(), id); err == nil {
				email = acct.Email
			}
		}
		v.Flash = fmt.Sprintf(f, email)
	}
	a.renderAccounts(w, r, http.StatusOK, v)
}

func (a *Admin) renderAccounts(w http.ResponseWriter, r *http.Request, status int, v View) {
	accts, err := a.store.ListAccounts(r.Context())
	if err != nil {
		log.Printf("admin: list accounts: %v", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	d := accountsData{Configured: a.gmail != nil, Accounts: make([]accountRow, 0, len(accts))}
	for _, ac := range accts {
		label := stateLabels[ac.State]
		if label == "" {
			label = string(ac.State)
		}
		d.Accounts = append(d.Accounts, accountRow{
			Account:    ac,
			StateLabel: label,
			Problem:    ac.State == store.AccountNeedsReconnect || ac.State == store.AccountError,
		})
	}
	v.Title, v.Active, v.Data = "Accounts", Prefix+"/accounts", d
	a.render(w, r, status, "accounts.html", v)
}

func (a *Admin) accountsError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if _, ok := SessionFrom(r.Context()); !ok {
		// Signed out (the callback): show the message without account data.
		a.render(w, r, status, "accounts.html", View{Title: "Accounts", Error: msg})
		return
	}
	a.renderAccounts(w, r, status, View{Error: msg})
}

// Connect flow.

func (a *Admin) accountConnect(w http.ResponseWriter, r *http.Request) {
	if a.gmail == nil {
		writeError(w, http.StatusServiceUnavailable, "Gmail isn't configured on this server")
		return
	}
	var req struct {
		Email string `json:"email"` // preselects the account when reconnecting
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	s, _ := SessionFrom(r.Context())
	flow, err := gmailsrc.NewAuthFlow(a.origin + Prefix + "/accounts/callback")
	if err != nil {
		writeServerError(w, "start OAuth flow", err)
		return
	}
	a.gmail.put(&pendingAuth{flow: flow, session: s.key(), expires: a.now().Add(authFlowTTL)}, a.now())
	writeJSON(w, http.StatusOK, map[string]string{
		"redirect": flow.AuthCodeURL(a.gmail.cfg.OAuth, strings.TrimSpace(req.Email)),
	})
}

func (a *Admin) accountCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	if a.gmail == nil || state == "" || !a.gmail.callback(state, q.Get("code"), q.Get("error"), a.now()) {
		a.accountsError(w, r, http.StatusBadRequest,
			"This Gmail sign-in is unknown, expired or already used. Start again from the Accounts page.")
		return
	}
	next := Prefix + "/accounts/finish?state=" + url.QueryEscape(state)
	// The session cookie wasn't sent on Google's cross-site redirect, but it
	// is on this same-site navigation.
	w.Header().Set("Refresh", "0; url="+next)
	a.render(w, r, http.StatusOK, "accounts.html", View{Title: "Connecting Gmail", Data: accountsData{Continue: next}})
}

func (a *Admin) accountFinish(w http.ResponseWriter, r *http.Request) {
	if a.gmail == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "Gmail isn't configured on this server.")
		return
	}
	s, _ := SessionFrom(r.Context())
	p, ok := a.gmail.take(r.URL.Query().Get("state"), s.key(), a.now())
	if !ok {
		a.accountsError(w, r, http.StatusBadRequest,
			"This Gmail sign-in is unknown, expired or already used. Start again.")
		return
	}
	if p.denied != "" {
		a.accountsError(w, r, http.StatusBadRequest, "Google didn't authorize MailBroker: "+p.denied)
		return
	}
	g := a.gmail.cfg
	email, err := p.flow.Finish(r.Context(), g.OAuth, p.code, a.gmail.tokens(), g.ClientOptions...)
	if err != nil {
		log.Printf("admin: finish Gmail authorization: %v", err)
		a.accountsError(w, r, http.StatusBadGateway, "Connecting Gmail failed: "+err.Error())
		return
	}
	acct, err := a.store.GetAccountByEmail(r.Context(), email)
	switch {
	case errors.Is(err, store.ErrNotFound):
		acct, err = a.store.CreateAccount(r.Context(), email)
	case err == nil:
		if err = a.store.SetAccountState(r.Context(), acct.ID, store.AccountConnected, ""); err == nil {
			acct, err = a.store.GetAccount(r.Context(), acct.ID)
		}
	}
	if err != nil {
		log.Printf("admin: save account %s: %v", email, err)
		a.accountsError(w, r, http.StatusInternalServerError, "Saving the account failed.")
		return
	}
	a.audit(r, "admin.account.connect", email)
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=connected&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// Check and disconnect.

func (a *Admin) accountFromPath(w http.ResponseWriter, r *http.Request) (store.Account, bool) {
	if a.gmail == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "Gmail isn't configured on this server.")
		return store.Account{}, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.accountsError(w, r, http.StatusNotFound, "No such account.")
		return store.Account{}, false
	}
	acct, err := a.store.GetAccount(r.Context(), id)
	if err != nil {
		a.accountsError(w, r, http.StatusNotFound, "No such account.")
		return store.Account{}, false
	}
	return acct, true
}

// accountCheck calls Gmail with the stored token and records the result as
// the account's state.
func (a *Admin) accountCheck(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	if acct.State == store.AccountDisconnected {
		a.accountsError(w, r, http.StatusConflict, "Connect the account again before checking it.")
		return
	}
	g := a.gmail.cfg
	c, err := gmailsrc.NewAccountClient(r.Context(), g.OAuth, a.gmail.tokens(), acct.Email, g.ClientOptions...)
	if err == nil {
		_, err = c.Profile(r.Context())
	}
	state, detail := accountStateFor(err)
	if err := a.store.SetAccountState(r.Context(), acct.ID, state, detail); err != nil {
		writeServerError(w, "set account state", err)
		return
	}
	acct.State, acct.LastError = state, detail
	a.audit(r, "admin.account.check", acct.Email+" "+string(state))
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=checked&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// accountDisconnect removes the account's token from the Keychain and marks
// it disconnected, which stops its sync. The row and its stored mail stay.
func (a *Admin) accountDisconnect(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	if err := secrets.DeleteToken(a.gmail.cfg.Secrets, acct.Email); err != nil {
		log.Printf("admin: delete token for %s: %v", acct.Email, err)
		a.accountsError(w, r, http.StatusInternalServerError, "Removing the token from the Keychain failed.")
		return
	}
	if err := a.store.SetAccountState(r.Context(), acct.ID, store.AccountDisconnected, ""); err != nil {
		writeServerError(w, "set account state", err)
		return
	}
	acct.State, acct.LastError = store.AccountDisconnected, ""
	a.audit(r, "admin.account.disconnect", acct.Email)
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=disconnected&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

func (a *Admin) accountChanged(ctx context.Context, acct store.Account) {
	if f := a.gmail.cfg.OnAccountChange; f != nil {
		f(ctx, acct)
	}
}

// accountStateFor maps a Gmail call's result to an account state: a revoked
// or expired grant (ErrReauth) or a missing token needs a reconnect; any
// other failure is an error.
func accountStateFor(err error) (store.AccountState, string) {
	switch {
	case err == nil:
		return store.AccountConnected, ""
	case errors.Is(err, gmailsrc.ErrReauth), errors.Is(err, gmailsrc.ErrNoToken):
		return store.AccountNeedsReconnect, err.Error()
	default:
		return store.AccountError, err.Error()
	}
}
