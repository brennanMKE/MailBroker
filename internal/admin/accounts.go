package admin

// Accounts page: list, check and disconnect mail accounts. Adding an IMAP
// account with an app password is in imap.go, and switching an account an
// older version connected through the Gmail API to IMAP is in switch.go.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/accounts", a.accountsPage)
		rt.Action("POST "+Prefix+"/accounts/{id}/check", a.accountCheck)
		rt.Action("POST "+Prefix+"/accounts/{id}/disconnect", a.accountDisconnect)
	})
	registerNav(NavItem{Label: "Accounts", Path: Prefix + "/accounts", Order: 30})
}

// isLegacy reports whether acct was connected through the Gmail API by an
// older version. Such an account no longer syncs; the page offers to
// switch it to IMAP.
func isLegacy(acct store.Account) bool {
	return acct.Provider != mailsrc.ProviderIMAP
}

// Page.

type accountRow struct {
	store.Account
	StateLabel string
	Problem    bool // needs reconnect or error
	IsIMAP     bool
	// Legacy is set for a Gmail API account, which shows the Switch to
	// IMAP form instead of IMAP's Reconnect, Check and Edit.
	Legacy bool
	// ProviderLabel says how the account reads mail.
	ProviderLabel string
	// Aliases and Suggested count the account's other addresses and the
	// suggestions waiting on its Addresses page.
	Aliases, Suggested int
}

type accountsData struct {
	Accounts []accountRow

	// IMAP is set when IMAP accounts can be added (SetIMAP).
	IMAP          bool
	Presets       []imapPreset
	Preset        imapPreset // the provider chosen for the Add account form
	Chosen        bool       // a provider was chosen
	Form          imapForm   // posted values, never the password
	Test          *imapTestResult
	MicrosoftNote string
	// Gmail is the Gmail preset, for the Switch to IMAP form.
	Gmail imapPreset
}

var stateLabels = map[store.AccountState]string{
	store.AccountConnected:      "Connected",
	store.AccountNeedsReconnect: "Needs reconnect",
	store.AccountError:          "Error",
	store.AccountDisconnected:   "Disconnected",
}

var accountMessages = map[string]string{
	"added":          "Added %s. MailBroker starts reading its mail now.",
	"updated":        "Saved %s.",
	"disconnected":   "Disconnected %s. Its stored mail stays until you delete it.",
	"checked":        "Checked %s.",
	"switched":       switchedMessage,
	"switched-token": switchedTokenMessage,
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
	d.Gmail, _ = presetByID("gmail")
	if a.imap != nil {
		d.IMAP, d.Presets = true, imapPresets
		id := r.URL.Query().Get("add")
		if fv != nil {
			id, d.Form, d.Test = fv.Form.Preset, fv.Form, fv.Test
		}
		d.Preset, d.Chosen = presetByID(id)
		d.Form.Preset = d.Preset.ID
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
			Legacy:        isLegacy(ac),
			ProviderLabel: "IMAP · " + ac.IMAP.Host,
		}
		if row.Legacy {
			row.StateLabel, row.Problem = "Not syncing", true
			row.ProviderLabel = "Gmail API (no longer supported)"
		}
		if list, err := a.store.AccountAliases(r.Context(), ac.ID); err == nil {
			row.Aliases = len(list)
		}
		if sugg, err := a.store.AliasSuggestions(r.Context(), ac.ID); err == nil {
			row.Suggested = len(sugg)
		}
		d.Accounts = append(d.Accounts, row)
	}
	v.Title, v.Active, v.Data = "Accounts", Prefix+"/accounts", d
	a.render(w, r, status, "accounts.html", v)
}

func (a *Admin) accountsError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	a.renderAccounts(w, r, status, View{Error: msg})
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
	if a.imap == nil {
		a.accountsError(w, r, http.StatusServiceUnavailable, "IMAP accounts aren't enabled on this server.")
		return store.Account{}, false
	}
	return acct, true
}

// accountCheck signs in with the stored app password and records the
// result as the account's state.
func (a *Admin) accountCheck(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	if isLegacy(acct) {
		a.accountsError(w, r, http.StatusConflict, legacyMessage(acct))
		return
	}
	if acct.State == store.AccountDisconnected {
		a.accountsError(w, r, http.StatusConflict, "Connect the account again before checking it.")
		return
	}
	state, detail := a.checkIMAPAccount(r.Context(), acct)
	if err := a.store.SetAccountState(r.Context(), acct.ID, state, detail); err != nil {
		writeServerError(w, "set account state", err)
		return
	}
	acct.State, acct.LastError = state, detail
	a.audit(r, "admin.account.check", acct.Email+" "+string(state))
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=checked&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// accountDisconnect removes the account's app password (or, for a Gmail
// API account, its old OAuth token) from the Keychain and marks it
// disconnected, which stops its sync. The row and its stored mail stay.
func (a *Admin) accountDisconnect(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	var err error
	if isLegacy(acct) {
		err = secrets.DeleteToken(a.imap.Secrets, acct.Email)
	} else {
		err = secrets.DeleteIMAPPassword(a.imap.Secrets, acct.Email)
	}
	if errors.Is(err, secrets.ErrNotFound) {
		err = nil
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

// accountChanged calls the OnAccountChange hook, which starts or stops the
// account's sync.
func (a *Admin) accountChanged(ctx context.Context, acct store.Account) {
	if a.imap != nil && a.imap.OnAccountChange != nil {
		a.imap.OnAccountChange(ctx, acct)
	}
}
