package store

// Provider-specific views of stored mail: what a label means and where a
// thread can be opened depend on how the account reads mail. The admin and
// the agent API both use these, so they agree.

import (
	"net/url"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// isGmailAPI reports whether p reads through the Gmail API. Accounts created
// before providers existed have an empty provider and are Gmail API accounts.
func isGmailAPI(p mailsrc.Provider) bool {
	return p == mailsrc.ProviderGmailAPI || p == ""
}

// GmailThreadURL links to a thread in Gmail's web UI for the given account
// address and Gmail thread ID, or "" if either is empty.
func GmailThreadURL(account, gmailThreadID string) string {
	if account == "" || gmailThreadID == "" {
		return ""
	}
	return "https://mail.google.com/mail/u/" + url.PathEscape(account) + "/#all/" + url.PathEscape(gmailThreadID)
}

// GmailLink is the "Open in Gmail" link for the account's thread with the
// given source ID, or "" when the account doesn't read through the Gmail API:
// an IMAP account's source IDs aren't Gmail thread IDs, and it may not be a
// Gmail account at all.
func (a Account) GmailLink(threadSourceID string) string {
	if !isGmailAPI(a.Provider) {
		return ""
	}
	return GmailThreadURL(a.Email, threadSourceID)
}

// Unread reports whether a message with these labels is unread for an
// account of provider p. Gmail API messages carry the UNREAD label; IMAP
// messages carry the \Seen flag once read (IMAP flags are case-insensitive).
// The value is as of the last sync.
func Unread(p mailsrc.Provider, labels []string) bool {
	if isGmailAPI(p) {
		for _, l := range labels {
			if l == "UNREAD" {
				return true
			}
		}
		return false
	}
	for _, l := range labels {
		if strings.EqualFold(l, `\Seen`) {
			return false
		}
	}
	return true
}
