package store

import (
	"testing"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

func TestAccountGmailLink(t *testing.T) {
	for _, tc := range []struct {
		provider mailsrc.Provider
		want     string
	}{
		{mailsrc.ProviderGmailAPI, "https://mail.google.com/mail/u/me@gmail.com/#all/18c2f"},
		{"", "https://mail.google.com/mail/u/me@gmail.com/#all/18c2f"}, // created before providers
		{mailsrc.ProviderIMAP, ""},
	} {
		a := Account{Email: "me@gmail.com", Provider: tc.provider}
		if got := a.GmailLink("18c2f"); got != tc.want {
			t.Errorf("%q: GmailLink = %q, want %q", tc.provider, got, tc.want)
		}
	}
	if got := (Account{Email: "me@gmail.com", Provider: mailsrc.ProviderGmailAPI}).GmailLink(""); got != "" {
		t.Errorf("GmailLink with no thread ID = %q", got)
	}
}

func TestUnread(t *testing.T) {
	for _, tc := range []struct {
		provider mailsrc.Provider
		labels   []string
		want     bool
	}{
		{mailsrc.ProviderGmailAPI, []string{"INBOX", "UNREAD"}, true},
		{mailsrc.ProviderGmailAPI, []string{"INBOX"}, false},
		{mailsrc.ProviderGmailAPI, nil, false},
		{"", []string{"UNREAD"}, true},
		{mailsrc.ProviderGmailAPI, []string{`\Seen`}, false}, // not a Gmail label
		{mailsrc.ProviderIMAP, nil, true},
		{mailsrc.ProviderIMAP, []string{`\Flagged`}, true},
		{mailsrc.ProviderIMAP, []string{`\Seen`, `\Answered`}, false},
		{mailsrc.ProviderIMAP, []string{`\SEEN`}, false},
		{mailsrc.ProviderIMAP, []string{"UNREAD", `\Seen`}, false},
	} {
		if got := Unread(tc.provider, tc.labels); got != tc.want {
			t.Errorf("Unread(%q, %q) = %v, want %v", tc.provider, tc.labels, got, tc.want)
		}
	}
}
