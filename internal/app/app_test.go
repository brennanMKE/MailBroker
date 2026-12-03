package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

const (
	testAgentPort = 18025
	testAdminPort = 18026
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	a, err := New(context.Background(), Config{
		Secrets:   secrets.NewMemory(),
		DBPath:    filepath.Join(t.TempDir(), "mailbroker.db"),
		AgentPort: testAgentPort,
		AdminPort: testAdminPort,
		AdminAuth: admintest.Allow(),
		Logf:      t.Logf,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func do(h http.Handler, method, host, path string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = host
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type routeCase struct {
	name, method, host, path string
	hdr                      []string
	code                     int
	location                 string // expected Location, if a redirect
	body                     string // substring of the body
}

func runRoutes(t *testing.T, h http.Handler, tests []routeCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := do(h, tc.method, tc.host, tc.path, tc.hdr...)
			if w.Code != tc.code {
				t.Fatalf("%s %s (Host %s) = %d, want %d; body %q", tc.method, tc.path, tc.host, w.Code, tc.code, w.Body.String())
			}
			if tc.location != "" && w.Header().Get("Location") != tc.location {
				t.Errorf("Location = %q, want %q", w.Header().Get("Location"), tc.location)
			}
			if tc.body != "" && !strings.Contains(w.Body.String(), tc.body) {
				t.Errorf("body %q does not contain %q", w.Body.String(), tc.body)
			}
		})
	}
}

// TestAgentHandlerRoutes: the agent port serves only the agent API and
// /healthz. The admin is 404 there, so a sandbox that allows the agent port
// doesn't reach the admin.
func TestAgentHandlerRoutes(t *testing.T) {
	a := newTestApp(t)
	local := "localhost:18025"
	runRoutes(t, a.AgentHandler(), []routeCase{
		{name: "healthz", method: "GET", host: local, path: "/healthz", code: 200, body: "ok"},
		{name: "healthz on 127.0.0.1", method: "GET", host: "127.0.0.1:18025", path: "/healthz", code: 200, body: "ok"},
		{name: "mcp without key", method: "POST", host: local, path: "/mcp", code: 401},
		{name: "mcp on 127.0.0.1 without key", method: "POST", host: "127.0.0.1:18025", path: "/mcp", code: 401},
		{name: "rest without key", method: "GET", host: local, path: "/api/groups", code: 401},
		{name: "rest with a bad key", method: "GET", host: local, path: "/api/groups",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 401},
		{name: "old prototype REST is gone", method: "GET", host: local, path: "/api/messages",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 401},
		{name: "no admin on the agent port", method: "GET", host: local, path: "/admin/", code: 404},
		{name: "no admin pages on the agent port", method: "GET", host: local, path: "/admin/keys", code: 404},
		{name: "no admin writes on the agent port", method: "POST", host: local, path: "/admin/keys", code: 404},
		{name: "no admin assets on the agent port", method: "GET", host: local, path: "/admin/static/admin.js", code: 404},
		{name: "no accounts page on the agent port", method: "GET", host: local, path: "/admin/accounts", code: 404},
		{name: "root is 404", method: "GET", host: local, path: "/", code: 404},
		{name: "foreign host", method: "GET", host: "evil.example:18025", path: "/healthz", code: 403},
		{name: "foreign host on mcp", method: "POST", host: "evil.example", path: "/mcp", code: 403},
	})
}

// TestAdminHandlerRoutes: the admin port serves the admin only after a
// login, and the agent API is 404 there.
func TestAdminHandlerRoutes(t *testing.T) {
	a := newTestApp(t)
	if a.Admin == nil {
		t.Fatal("Admin is nil with an AdminPort set")
	}
	if got := a.Admin.Origin(); got != "http://localhost:18026" {
		t.Fatalf("admin origin %q", got)
	}
	local := "localhost:18026"
	session := admintest.Login(t, a.AdminHandler(), local)
	cookie := session.Name + "=" + session.Value
	runRoutes(t, a.AdminHandler(), []routeCase{
		{name: "healthz", method: "GET", host: local, path: "/healthz", code: 200, body: "ok"},
		{name: "root redirects to admin", method: "GET", host: local, path: "/", code: 302, location: "/admin/"},
		{name: "/admin redirects to /admin/", method: "GET", host: local, path: "/admin", code: 302, location: "/admin/"},
		{name: "admin home without a login", method: "GET", host: local, path: "/admin/", code: 303,
			location: "/admin/login?next=%2Fadmin%2F"},
		{name: "keys page without a login", method: "GET", host: local, path: "/admin/keys", code: 303,
			location: "/admin/login?next=%2Fadmin%2Fkeys"},
		{name: "keys fetch without a login", method: "GET", host: local, path: "/admin/keys",
			hdr: []string{"Accept", "application/json"}, code: 401},
		{name: "admin write without a login", method: "POST", host: local, path: "/admin/keys",
			hdr: []string{"Origin", "http://localhost:18026"}, code: 401},
		{name: "admin home, logged in", method: "GET", host: local, path: "/admin/", hdr: []string{"Cookie", cookie},
			code: 200, body: "Agent keys"},
		{name: "keys page, logged in", method: "GET", host: local, path: "/admin/keys", hdr: []string{"Cookie", cookie}, code: 200},
		{name: "login page", method: "GET", host: local, path: "/admin/login", code: 200, body: "Unlock with Touch ID"},
		{name: "no setup page", method: "GET", host: local, path: "/admin/setup", code: 404},
		{name: "favicon", method: "GET", host: local, path: "/admin/static/favicon.png", code: 200},
		{name: "apple touch icon", method: "GET", host: local, path: "/admin/static/apple-touch-icon.png", code: 200},
		{name: "favicon.ico", method: "GET", host: local, path: "/favicon.ico", code: 302, location: "/admin/static/favicon.png"},
		{name: "127.0.0.1 admin goes to localhost", method: "GET", host: "127.0.0.1:18026", path: "/admin/keys?x=1",
			code: 302, location: "http://localhost:18026/admin/keys?x=1"},
		{name: "::1 root goes to localhost", method: "GET", host: "[::1]:18026", path: "/",
			code: 302, location: "http://localhost:18026/"},
		{name: "admin refuses agent keys", method: "GET", host: local, path: "/admin/",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 403},
		{name: "cross-origin admin write", method: "POST", host: local, path: "/admin/keys",
			hdr: []string{"Origin", "http://evil.example"}, code: 403},
		{name: "admin write without Origin", method: "POST", host: local, path: "/admin/keys", code: 403},
		{name: "same-origin admin write without CSRF", method: "POST", host: local, path: "/admin/keys",
			hdr: []string{"Origin", "http://localhost:18026", "Cookie", cookie}, code: 403, body: "CSRF"},
		{name: "no mcp on the admin port", method: "POST", host: local, path: "/mcp", code: 404},
		{name: "no mcp GET on the admin port", method: "GET", host: local, path: "/mcp", code: 404},
		{name: "no REST on the admin port", method: "GET", host: local, path: "/api/groups",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 404},
		{name: "foreign host", method: "GET", host: "evil.example:18026", path: "/admin/", code: 403},
		{name: "unknown path", method: "GET", host: local, path: "/nope", code: 404},
	})
}

func TestAdminPortNeedsDistinctAgentPort(t *testing.T) {
	for _, agent := range []int{0, testAdminPort} {
		_, err := New(context.Background(), Config{
			Secrets:   secrets.NewMemory(),
			DBPath:    filepath.Join(t.TempDir(), "mailbroker.db"),
			AgentPort: agent,
			AdminPort: testAdminPort,
		})
		if err == nil {
			t.Errorf("New with admin port %d and agent port %d succeeded", testAdminPort, agent)
		}
	}
}

func TestNoAdminWithoutAdminPort(t *testing.T) {
	a, err := New(context.Background(), Config{
		Secrets:   secrets.NewMemory(),
		DBPath:    filepath.Join(t.TempDir(), "mailbroker.db"),
		AgentPort: testAgentPort,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Admin != nil {
		t.Fatal("Admin built without an AdminPort")
	}
	if w := do(a.AdminHandler(), "GET", "localhost", "/admin/"); w.Code != 404 {
		t.Fatalf("/admin/ without admin = %d, want 404", w.Code)
	}
}

// TestAccountChangeStartsAndStopsSync checks the admin's OnAccountChange
// hook: connecting (or reconnecting) starts the account's sync loop under
// the server's context, not the request's, and disconnecting stops it.
func TestAccountChangeStartsAndStopsSync(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t)
	tick := make(chan time.Time)
	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	// A source that is offline: each pass fails without ending the loop.
	a.Syncer.Source = func(context.Context, store.Account) (mailsrc.Source, error) {
		return nil, errors.New("offline")
	}
	acct, err := a.Store.CreateIMAPAccount(ctx, "me@mine.com", store.IMAPSettings{
		Host: "imap.mine.com", Port: 993, Username: "me@mine.com", TLS: store.IMAPTLSImplicit})
	if err != nil {
		t.Fatal(err)
	}
	// Before Start, a change does nothing: Start picks connected accounts up.
	a.accountChanged(ctx, acct)
	if a.Runner.Running(acct.ID) {
		t.Fatal("loop started before Start")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := a.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	if !a.Runner.Running(acct.ID) {
		t.Fatal("Start did not start the connected account")
	}

	a.Runner.StopAccount(acct.ID)
	acct.State = store.AccountDisconnected
	a.accountChanged(ctx, acct)
	if a.Runner.Running(acct.ID) {
		t.Fatal("disconnected account still syncing")
	}

	// A reconnect from an admin request: the request context ends right
	// after the hook, but the loop must keep running.
	reqCtx, endRequest := context.WithCancel(ctx)
	acct.State = store.AccountConnected
	a.accountChanged(reqCtx, acct)
	endRequest()
	time.Sleep(20 * time.Millisecond)
	if !a.Runner.Running(acct.ID) {
		t.Fatal("reconnected account is not syncing after its request ended")
	}

	acct.State = store.AccountNeedsReconnect
	a.accountChanged(ctx, acct)
	if a.Runner.Running(acct.ID) {
		t.Fatal("account needing reconnect still syncing")
	}
}
