package admin

// Accounts page: list, check and disconnect mail accounts. Adding an IMAP
// account with an app password is in imap.go; this file also has the older
// Gmail API connection.
//
// Connecting a Gmail API account is an OAuth consent flow whose loopback redirect lands on the
// admin port at /admin/accounts/callback, protected by OAuth state and PKCE
// (there are no admin sessions; see the package docs):
//
//  1. POST /admin/accounts/connect (same origin + CSRF token) creates the
//     flow (a random state and PKCE verifier), keeps it in memory, and
//     returns Google's consent URL. admin.js navigates there (a plain form
//     post can't redirect off-site under the CSP's form-action 'self').
//  2. Google redirects the browser to /admin/accounts/callback. The callback
//     takes the flow for that state (once, before it expires), exchanges the
//     code with the flow's PKCE verifier, reads the account email from
//     users.getProfile, saves the token in the Keychain and the account row
//     in the store, and redirects to the Accounts page.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/accounts", a.accountsPage)
		rt.Action("POST "+Prefix+"/accounts/connect", a.accountConnect)
		rt.Page("GET "+Prefix+"/accounts/callback", a.accountCallback)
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
	// LoadOAuth, used when OAuth is nil, loads the client on demand, so a
	// credentials file added while the server runs is picked up without a
	// restart. It returns an error wrapping fs.ErrNotExist when there is no
	// file yet.
	LoadOAuth func() (*oauth2.Config, error)
	// CredentialsFile is where the client JSON is read from; the Accounts
	// page shows it in its setup steps.
	CredentialsFile string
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
	if (cfg.OAuth == nil && cfg.LoadOAuth == nil) || cfg.Secrets == nil {
		return errors.New("admin: GmailConfig needs OAuth (or LoadOAuth) and Secrets")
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

// oauth returns the OAuth client, loading it if it is configured on demand.
func (g *gmailAccounts) oauth() (*oauth2.Config, error) {
	if g.cfg.OAuth != nil {
		return g.cfg.OAuth, nil
	}
	return g.cfg.LoadOAuth()
}

// oauthFor returns the OAuth client, or nil after rendering the Accounts page
// with the reason it isn't available.
func (a *Admin) oauthFor(w http.ResponseWriter, r *http.Request) *oauth2.Config {
	oc, err := a.gmail.oauth()
	if err != nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "Gmail isn't set up yet: "+err.Error())
		return nil
	}
	return oc
}

func (g *gmailAccounts) tokens() gmailsrc.SecretsTokenStore {
	return gmailsrc.SecretsTokenStore{Store: g.cfg.Secrets}
}

// pendingAuth is a consent flow between connect and the callback.
type pendingAuth struct {
	flow    *gmailsrc.AuthFlow
	expires time.Time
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

// take removes and returns the flow for state, so each state is answered
// once. It fails for an empty, unknown or expired state.
func (g *gmailAccounts) take(state string, now time.Time) (*pendingAuth, bool) {
	if state == "" {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.flows[state]
	if !ok {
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
	IsIMAP     bool
	// ProviderLabel says how the account reads mail.
	ProviderLabel string
	// Aliases and Suggested count the account's other addresses and the
	// suggestions waiting on its Addresses page.
	Aliases, Suggested int
}

type accountsData struct {
	// Gmail is set when the Gmail API connection is available (SetGmail);
	// Configured when its OAuth client file loads.
	Gmail      bool
	Configured bool
	// GmailAccounts is set when some account uses the Gmail API, which
	// opens that section of the page.
	GmailAccounts bool
	// CredentialsFile and CredentialsError explain what's missing when
	// Configured is false.
	CredentialsFile  string
	CredentialsError string
	Accounts         []accountRow

	// IMAP is set when IMAP accounts can be added (SetIMAP).
	IMAP          bool
	Presets       []imapPreset
	Preset        imapPreset // the provider chosen for the Add account form
	Chosen        bool       // a provider was chosen
	Form          imapForm   // posted values, never the password
	Test          *imapTestResult
	MicrosoftNote string
}

var stateLabels = map[store.AccountState]string{
	store.AccountConnected:      "Connected",
	store.AccountNeedsReconnect: "Needs reconnect",
	store.AccountError:          "Error",
	store.AccountDisconnected:   "Disconnected",
}

var accountMessages = map[string]string{
	"added":        "Added %s. MailBroker starts reading its mail now.",
	"updated":      "Saved %s.",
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
	a.renderAccountsWith(w, r, status, v, nil)
}

// renderAccountsWith renders the Accounts page; fv, if set, is a posted Add
// account form to show again with its test result.
func (a *Admin) renderAccountsWith(w http.ResponseWriter, r *http.Request, status int, v View, fv *formView) {
	accts, err := a.store.ListAccounts(r.Context())
	if err != nil {
		log.Printf("admin: list accounts: %v", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	d := accountsData{Accounts: make([]accountRow, 0, len(accts)), MicrosoftNote: microsoftNote}
	if a.imap != nil {
		d.IMAP, d.Presets = true, imapPresets
		id := r.URL.Query().Get("add")
		if fv != nil {
			id, d.Form, d.Test = fv.Form.Preset, fv.Form, fv.Test
		}
		d.Preset, d.Chosen = presetByID(id)
		d.Form.Preset = d.Preset.ID
	}
	if a.gmail != nil {
		d.Gmail = true
		d.CredentialsFile = a.gmail.cfg.CredentialsFile
		if _, err := a.gmail.oauth(); err == nil {
			d.Configured = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			d.CredentialsError = err.Error()
		}
	}
	for _, ac := range accts {
		label := stateLabels[ac.State]
		if label == "" {
			label = string(ac.State)
		}
		row := accountRow{
			Account:       ac,
			StateLabel:    label,
			Problem:       ac.State == store.AccountNeedsReconnect || ac.State == store.AccountError,
			IsIMAP:        ac.Provider == mailsrc.ProviderIMAP,
			ProviderLabel: "Gmail API",
		}
		if list, err := a.store.AccountAliases(r.Context(), ac.ID); err == nil {
			row.Aliases = len(list)
		}
		if sugg, err := a.store.AliasSuggestions(r.Context(), ac.ID); err == nil {
			row.Suggested = len(sugg)
		}
		if row.IsIMAP {
			row.ProviderLabel = "IMAP · " + ac.IMAP.Host
		} else {
			d.GmailAccounts = true
		}
		d.Accounts = append(d.Accounts, row)
	}
	v.Title, v.Active, v.Data = "Accounts", Prefix+"/accounts", d
	a.render(w, r, status, "accounts.html", v)
}

func (a *Admin) accountsError(w http.ResponseWriter, r *http.Request, status int, msg string) {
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
	oc, err := a.gmail.oauth()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Gmail isn't set up yet: "+err.Error())
		return
	}
	flow, err := gmailsrc.NewAuthFlow(a.origin + Prefix + "/accounts/callback")
	if err != nil {
		writeServerError(w, "start OAuth flow", err)
		return
	}
	a.gmail.put(&pendingAuth{flow: flow, expires: a.now().Add(authFlowTTL)}, a.now())
	writeJSON(w, http.StatusOK, map[string]string{
		"redirect": flow.AuthCodeURL(oc, strings.TrimSpace(req.Email)),
	})
}

// accountCallback is where Google sends the browser back. It is a GET
// from a cross-site navigation, so it carries nothing but Google's query.
// What makes it safe is the flow held in memory: the state must name a flow
// that POST /admin/accounts/connect (same-origin, CSRF token) started on
// this server in the last authFlowTTL, each state works once, and the code
// is only redeemable with that flow's PKCE verifier, which never left the
// server.
func (a *Admin) accountCallback(w http.ResponseWriter, r *http.Request) {
	if a.gmail == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "Gmail isn't configured on this server.")
		return
	}
	q := r.URL.Query()
	p, ok := a.gmail.take(q.Get("state"), a.now())
	if !ok {
		a.accountsError(w, r, http.StatusBadRequest,
			"This Gmail sign-in is unknown, expired or already used. Start again from the Accounts page.")
		return
	}
	if denied := q.Get("error"); denied != "" {
		a.accountsError(w, r, http.StatusBadRequest, "Google didn't authorize MailBroker: "+denied)
		return
	}
	oc := a.oauthFor(w, r)
	if oc == nil {
		return
	}
	g := a.gmail.cfg
	email, err := p.flow.Finish(r.Context(), oc, q.Get("code"), a.gmail.tokens(), g.ClientOptions...)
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
	if acct.Provider == mailsrc.ProviderIMAP && a.imap == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "IMAP accounts aren't enabled on this server.")
		return store.Account{}, false
	}
	if acct.Provider != mailsrc.ProviderIMAP && a.gmail == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "Gmail isn't configured on this server.")
		return store.Account{}, false
	}
	return acct, true
}

// accountCheck signs in with the stored token or app password and records
// the result as the account's state.
func (a *Admin) accountCheck(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	if acct.State == store.AccountDisconnected {
		a.accountsError(w, r, http.StatusConflict, "Connect the account again before checking it.")
		return
	}
	var state store.AccountState
	var detail string
	if acct.Provider == mailsrc.ProviderIMAP {
		state, detail = a.checkIMAPAccount(r.Context(), acct)
	} else {
		oc := a.oauthFor(w, r)
		if oc == nil {
			return
		}
		g := a.gmail.cfg
		c, err := gmailsrc.NewAccountClient(r.Context(), oc, a.gmail.tokens(), acct.Email, g.ClientOptions...)
		if err == nil {
			_, err = c.Profile(r.Context())
		}
		state, detail = accountStateFor(err)
	}
	if err := a.store.SetAccountState(r.Context(), acct.ID, state, detail); err != nil {
		writeServerError(w, "set account state", err)
		return
	}
	acct.State, acct.LastError = state, detail
	a.audit(r, "admin.account.check", acct.Email+" "+string(state))
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=checked&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// accountDisconnect removes the account's token or app password from the
// Keychain and marks it disconnected, which stops its sync. The row and its
// stored mail stay.
func (a *Admin) accountDisconnect(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	var err error
	if acct.Provider == mailsrc.ProviderIMAP {
		if err = secrets.DeleteIMAPPassword(a.imap.Secrets, acct.Email); errors.Is(err, secrets.ErrNotFound) {
			err = nil
		}
	} else {
		err = secrets.DeleteToken(a.gmail.cfg.Secrets, acct.Email)
	}
	if err != nil {
		log.Printf("admin: delete credentials for %s: %v", acct.Email, err)
		a.accountsError(w, r, http.StatusInternalServerError, "Removing the credentials from the Keychain failed.")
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

// accountChanged calls the OnAccountChange hook of the account's provider.
func (a *Admin) accountChanged(ctx context.Context, acct store.Account) {
	var f func(context.Context, store.Account)
	switch {
	case acct.Provider == mailsrc.ProviderIMAP && a.imap != nil:
		f = a.imap.OnAccountChange
	case acct.Provider != mailsrc.ProviderIMAP && a.gmail != nil:
		f = a.gmail.cfg.OnAccountChange
	}
	if f != nil {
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
