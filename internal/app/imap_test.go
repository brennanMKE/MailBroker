package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/imapsrc/imaptest"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
)

// TestIMAPAccountAddedInAdminStartsSync: the assembled server lets the
// admin add an IMAP account with no Google OAuth client configured, keeps
// its app password in the secrets store only, and starts the account's
// sync loop.
func TestIMAPAccountAddedInAdminStartsSync(t *testing.T) {
	const user, pass = "me@example.com", "app-pass-0034-app"
	srv := imaptest.NewServer(t, imaptest.Options{Username: user, Password: pass})
	sec := secrets.NewMemory()
	a, err := New(context.Background(), Config{
		Secrets:       sec,
		DBPath:        filepath.Join(t.TempDir(), "mailbroker.db"),
		AgentPort:     testAgentPort,
		AdminPort:     testAdminPort,
		IMAPTLSConfig: srv.ClientTLS,
		AdminAuth:     admintest.Allow(),
		Logf:          t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	tick := make(chan time.Time)
	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	h := a.AdminHandler()
	session := admintest.Login(t, h, "localhost:18026")
	cookie := session.Name + "=" + session.Value
	page := do(h, "GET", "localhost:18026", "/admin/accounts?add=other", "Cookie", cookie)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "data-imap-form") {
		t.Fatalf("accounts page: %d\n%s", page.Code, page.Body)
	}
	m := regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)">`).FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatal("no CSRF token")
	}
	form := url.Values{
		"csrf": {m[1]}, "preset": {"other"}, "email": {user}, "host": {srv.Host},
		"port": {strconv.Itoa(srv.Port)}, "tls": {"tls"}, "password": {pass},
	}
	r := httptest.NewRequest("POST", "/admin/accounts/imap", strings.NewReader(form.Encode()))
	r.Host = "localhost:18026"
	r.Header.Set("Origin", "http://localhost:18026")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Cookie", cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), pass) {
		t.Fatal("the response has the app password")
	}
	acct, err := a.Store.GetAccountByEmail(context.Background(), user)
	if err != nil || acct.Provider != mailsrc.ProviderIMAP {
		t.Fatalf("account %+v, %v", acct, err)
	}
	if got, err := secrets.LoadIMAPPassword(sec, user); err != nil || got != pass {
		t.Fatalf("stored password %q, %v", got, err)
	}
	if !a.Runner.Running(acct.ID) {
		t.Fatal("the new IMAP account isn't syncing")
	}
}
