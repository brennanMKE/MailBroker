package admin

// Switch to IMAP (issue 0038): MailBroker no longer reads mail through the
// Gmail API, so an account an older version connected that way stops
// syncing. Its row on the Accounts page has a Switch to IMAP form: a Gmail
// app password and, under Server settings, Gmail's IMAP server. Switching
//
//  1. tests the login, as Add account does, and changes nothing if it fails;
//  2. saves the app password in the Keychain;
//  3. converts the same account row to IMAP (store.SwitchToIMAP): its
//     threads keep their internal IDs, so thread status, dismissals, group
//     membership and agent keys stay; messages and threads are re-keyed to
//     the IDs the IMAP source gives the same mail (by Message-ID and Gmail's
//     thread ID), and the sync cursor is cleared so IMAP backfills;
//  4. deletes the old OAuth token from the Keychain;
//  5. starts the account's sync and says the Google Cloud app can go.
//
// The forms follow the IMAP forms' conventions (imap.go): same-origin and
// CSRF checked by the router, the password never echoed or logged.

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/brennanMKE/mailbroker/internal/imapsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Action("POST "+Prefix+"/accounts/{id}/switch-imap/test", a.switchTest)
		rt.Action("POST "+Prefix+"/accounts/{id}/switch-imap", a.switchIMAP)
	})
}

// switchedMessage is the flash after a switch (%s is the address).
const switchedMessage = "Switched %s to IMAP. MailBroker is reading its mail over IMAP now; " +
	"thread status, dismissals, groups and agent keys were kept. Its Gmail API sign-in was removed from the Keychain. " +
	"You can now remove MailBroker's Google access at https://myaccount.google.com/permissions, " +
	"delete the Google Cloud project you made for it, and delete credentials.json from MailBroker's folder."

// switchedTokenMessage is the flash after a switch whose token couldn't be
// deleted.
const switchedTokenMessage = "Switched %s to IMAP. MailBroker is reading its mail over IMAP now; " +
	"thread status, dismissals, groups and agent keys were kept. Removing its old Gmail API sign-in from the Keychain failed: " +
	"delete the Keychain item gmail-token/… under com.mailbroker in Keychain Access. " +
	"You can also remove MailBroker's Google access at https://myaccount.google.com/permissions and delete credentials.json."

// legacyMessage explains why a Gmail API account doesn't sync.
func legacyMessage(acct store.Account) string {
	return acct.Email + " was connected through the Gmail API, which MailBroker no longer uses, so it doesn't sync. " +
		"Use its Switch to IMAP form in the list: thread status, dismissals, groups and agent keys are kept."
}

// legacyFromPath returns the Gmail API account named in the path, or
// renders why it can't be switched.
func (a *Admin) legacyFromPath(w http.ResponseWriter, r *http.Request) (store.Account, bool) {
	if a.imapDisabled(w, r) {
		return store.Account{}, false
	}
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return acct, false
	}
	if !isLegacy(acct) {
		a.accountsError(w, r, http.StatusConflict, acct.Email+" already reads mail over IMAP.")
		return acct, false
	}
	return acct, true
}

// switchForm reads the Switch to IMAP form: the app password and the
// server settings, which default to Gmail's.
func switchForm(r *http.Request, acct store.Account) imapForm {
	f := readIMAPForm(r)
	f.Email = acct.Email
	f.Preset = "gmail"
	if f.Host != "" {
		f.Preset = "other"
	}
	return f
}

// switchTest is the form's "Test connection": it signs in and lists the
// mailboxes, and changes nothing. A fetch call gets JSON (see imapTest).
func (a *Admin) switchTest(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.legacyFromPath(w, r)
	if !ok {
		return
	}
	res, status := a.runFormTest(r, switchForm(r, acct), nil)
	if wantsJSON(r) {
		writeJSON(w, status, res)
		return
	}
	if !res.OK {
		a.accountsError(w, r, status, "Nothing was changed for "+acct.Email+". "+res.Message)
		return
	}
	a.renderAccounts(w, r, status, View{Flash: res.Message +
		" Nothing was changed yet: paste the app password again and click Switch to IMAP."})
}

// switchIMAP converts a Gmail API account to IMAP in place.
func (a *Admin) switchIMAP(w http.ResponseWriter, r *http.Request) {
	acct, ok := a.legacyFromPath(w, r)
	if !ok {
		return
	}
	f := switchForm(r, acct)
	res, status := a.runFormTest(r, f, nil)
	if !res.OK {
		a.accountsError(w, r, status, "Nothing was changed for "+acct.Email+". "+res.Message)
		return
	}
	s, _ := f.settings() // checked by runFormTest
	if err := secrets.SaveIMAPPassword(a.imap.Secrets, acct.Email, f.Password); err != nil {
		log.Printf("admin: save IMAP password for %s: %v", acct.Email, err)
		a.accountsError(w, r, http.StatusInternalServerError,
			"Saving the app password in the Keychain failed. Nothing was changed for "+acct.Email+".")
		return
	}
	sw, err := a.store.SwitchToIMAP(r.Context(), acct.ID, store.IMAPSwitch{
		IMAP:      s,
		MessageID: imapsrc.MessageSourceID,
		ThreadID:  imapsrc.GmailAPIThreadSourceID,
	})
	if err != nil {
		log.Printf("admin: switch %s to IMAP: %v", acct.Email, err)
		if derr := secrets.DeleteIMAPPassword(a.imap.Secrets, acct.Email); derr != nil && !errors.Is(derr, secrets.ErrNotFound) {
			log.Printf("admin: remove IMAP password for %s: %v", acct.Email, derr)
		}
		a.accountsError(w, r, http.StatusInternalServerError, "Switching "+acct.Email+" to IMAP failed. Nothing was changed.")
		return
	}
	msg := "switched"
	if err := secrets.DeleteToken(a.imap.Secrets, acct.Email); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		log.Printf("admin: delete the Gmail API token of %s: %v", acct.Email, err)
		msg = "switched-token"
	}
	acct, err = a.store.GetAccount(r.Context(), acct.ID)
	if err != nil {
		writeServerError(w, "get account", err)
		return
	}
	detail := fmt.Sprintf("%s %s:%d: %d messages and %d threads re-keyed, %d duplicates merged, %d without a Message-ID",
		acct.Email, s.Host, s.Port, sw.Messages, sw.Threads, sw.Duplicates, sw.NoMessageID)
	log.Printf("admin: switched %s", detail)
	a.audit(r, "admin.account.imap.switch", detail)
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=%s&account=%d", Prefix, msg, acct.ID), http.StatusSeeOther)
}
