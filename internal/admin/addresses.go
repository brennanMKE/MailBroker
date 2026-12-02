package admin

// Addresses page: an account's other addresses (aliases), which count as
// "you" for thread status, so mail a group member sends to one of them is
// needs_reply. IMAP can't list aliases, so you add them here; Gmail API
// accounts also get Gmail's send-as list (provider aliases, refreshed by
// sync, shown read-only). The page suggests addresses you have sent mail
// from that aren't yours yet (store.AliasSuggestions); a suggestion counts
// only after you confirm it. Every change is audited and recomputes thread
// status.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/accounts/{id}/addresses", a.addressesPage)
		rt.Action("POST "+Prefix+"/accounts/{id}/addresses", a.addressAdd)
		rt.Action("POST "+Prefix+"/accounts/{id}/addresses/remove", a.addressRemove)
	})
}

// maxAddressLen is the longest address accepted (RFC 5321's path limit).
const maxAddressLen = 254

type addressesData struct {
	Account     store.Account
	Aliases     []store.Alias
	Suggestions []store.AliasSuggestion
	Form        string // the address typed into Add, shown again on error
}

var addressMessages = map[string]string{
	"added":     "Added %s. Mail to it now counts as mail to you.",
	"confirmed": "Confirmed %s. Mail to it now counts as mail to you.",
	"removed":   "Removed %s. Mail to it no longer counts as mail to you.",
	"exists":    "%s is already one of your addresses.",
}

func addressesURL(id int64) string {
	return Prefix + "/accounts/" + strconv.FormatInt(id, 10) + "/addresses"
}

// addressAccount loads the account named in the path, or renders the
// Accounts page with an error.
func (a *Admin) addressAccount(w http.ResponseWriter, r *http.Request) (store.Account, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		var acct store.Account
		if acct, err = a.store.GetAccount(r.Context(), id); err == nil {
			return acct, true
		}
	}
	a.accountsError(w, r, http.StatusNotFound, "No such account.")
	return store.Account{}, false
}

func (a *Admin) addressesPage(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.addressAccount(w, r)
	if !ok {
		return
	}
	v := View{}
	if f, ok := addressMessages[r.URL.Query().Get("msg")]; ok {
		v.Flash = fmt.Sprintf(f, r.URL.Query().Get("address"))
	}
	a.renderAddresses(w, r, http.StatusOK, acct, v, "")
}

func (a *Admin) renderAddresses(w http.ResponseWriter, r *http.Request, status int, acct store.Account, v View, form string) {
	aliases, err := a.store.ListAccountAliases(r.Context(), acct.ID)
	if err != nil {
		a.pageError(w, "list aliases", err)
		return
	}
	sugg, err := a.store.AliasSuggestions(r.Context(), acct.ID)
	if err != nil {
		a.pageError(w, "alias suggestions", err)
		return
	}
	v.Title, v.Active = "Addresses of "+acct.Email, Prefix+"/accounts"
	v.Data = addressesData{Account: acct, Aliases: aliases, Suggestions: sugg, Form: form}
	a.render(w, r, status, "addresses.html", v)
}

// parseAlias checks a typed or suggested address and returns it bare and
// lowercased.
func parseAlias(acct store.Account, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("Enter an email address.")
	}
	if len(s) > maxAddressLen {
		return "", errors.New("That address is too long.")
	}
	p, err := mail.ParseAddress(s)
	if err != nil || !strings.Contains(p.Address, "@") || strings.HasPrefix(p.Address, "@") || strings.HasSuffix(p.Address, "@") {
		return "", errors.New("That isn't an email address. Enter it like name@example.com.")
	}
	addr := strings.ToLower(p.Address)
	if strings.EqualFold(addr, acct.Email) {
		return "", errors.New("That is the account's own address; it always counts as you.")
	}
	return addr, nil
}

// addressAdd adds a manual alias, typed in or confirmed from a suggestion
// (form field "suggested" set).
func (a *Admin) addressAdd(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.addressAccount(w, r)
	if !ok {
		return
	}
	typed := r.PostFormValue("address")
	addr, err := parseAlias(acct, typed)
	if err != nil {
		a.renderAddresses(w, r, http.StatusBadRequest, acct, View{Error: err.Error()}, typed)
		return
	}
	added, err := a.store.AddManualAlias(r.Context(), acct.ID, addr)
	if err != nil {
		a.pageError(w, "add alias", err)
		return
	}
	if !added {
		a.redirectAddresses(w, r, acct, "exists", addr)
		return
	}
	msg, action := "added", "admin.account.alias.add"
	if r.PostFormValue("suggested") != "" {
		msg, action = "confirmed", "admin.account.alias.confirm"
	}
	a.audit(r, action, acct.Email+" "+addr)
	a.aliasesChanged(r.Context(), acct)
	a.redirectAddresses(w, r, acct, msg, addr)
}

// addressRemove removes a manual alias. Gmail's send-as aliases can't be
// removed here: the next refresh would bring them back.
func (a *Admin) addressRemove(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.addressAccount(w, r)
	if !ok {
		return
	}
	addr := strings.TrimSpace(r.PostFormValue("address"))
	err := a.store.RemoveManualAlias(r.Context(), acct.ID, addr)
	if errors.Is(err, store.ErrNotFound) {
		a.renderAddresses(w, r, http.StatusNotFound, acct,
			View{Error: "That address isn't one you added, so it can't be removed here."}, "")
		return
	}
	if err != nil {
		a.pageError(w, "remove alias", err)
		return
	}
	a.audit(r, "admin.account.alias.remove", acct.Email+" "+addr)
	a.aliasesChanged(r.Context(), acct)
	a.redirectAddresses(w, r, acct, "removed", addr)
}

// aliasesChanged recomputes every thread's status against the account's
// new identity. A failure is logged; the next sync pass recomputes anyway.
func (a *Admin) aliasesChanged(ctx context.Context, acct store.Account) {
	if err := mbsync.RecomputeAllStatus(context.WithoutCancel(ctx), a.store); err != nil {
		log.Printf("admin: recompute status after alias change of %s: %v", acct.Email, err)
	}
}

func (a *Admin) redirectAddresses(w http.ResponseWriter, r *http.Request, acct store.Account, msg, addr string) {
	http.Redirect(w, r, addressesURL(acct.ID)+"?msg="+msg+"&address="+url.QueryEscape(addr), http.StatusSeeOther)
}
