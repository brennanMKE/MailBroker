package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

const testPort = 18025

func newTestApp(t *testing.T, oauth *oauth2.Config) *App {
	t.Helper()
	a, err := New(context.Background(), Config{
		Secrets: secrets.NewMemory(),
		DBPath:  filepath.Join(t.TempDir(), "mailbroker.db"),
		OAuth:   oauth,
		Port:    testPort,
		Logf:    t.Logf,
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

func TestHandlerRoutes(t *testing.T) {
	a := newTestApp(t, nil)
	if a.Admin == nil {
		t.Fatal("Admin is nil with a Port set")
	}
	if code, ok := a.Admin.SetupCode(); !ok || code == "" {
		t.Fatal("no setup code on first run")
	}
	h := a.Handler()
	local := "localhost:18025"

	tests := []struct {
		name, method, host, path string
		hdr                      []string
		code                     int
		location                 string // expected Location, if a redirect
		body                     string // substring of the body
	}{
		{name: "healthz", method: "GET", host: local, path: "/healthz", code: 200, body: "ok"},
		{name: "healthz on 127.0.0.1", method: "GET", host: "127.0.0.1:18025", path: "/healthz", code: 200, body: "ok"},
		{name: "root redirects to admin", method: "GET", host: local, path: "/", code: 302, location: "/admin/"},
		{name: "/admin redirects to /admin/", method: "GET", host: local, path: "/admin", code: 302, location: "/admin/"},
		{name: "admin home needs sign-in", method: "GET", host: local, path: "/admin/", code: 303, location: "/admin/login"},
		{name: "setup page", method: "GET", host: local, path: "/admin/setup", code: 200, body: "setup code"},
		{name: "favicon", method: "GET", host: local, path: "/admin/static/favicon.png", code: 200},
		{name: "apple touch icon", method: "GET", host: local, path: "/admin/static/apple-touch-icon.png", code: 200},
		{name: "favicon.ico", method: "GET", host: local, path: "/favicon.ico", code: 302, location: "/admin/static/favicon.png"},
		{name: "127.0.0.1 admin goes to localhost", method: "GET", host: "127.0.0.1:18025", path: "/admin/setup?x=1",
			code: 302, location: "http://localhost:18025/admin/setup?x=1"},
		{name: "::1 root goes to localhost", method: "GET", host: "[::1]:18025", path: "/",
			code: 302, location: "http://localhost:18025/"},
		{name: "mcp without key", method: "POST", host: local, path: "/mcp", code: 401},
		{name: "mcp on 127.0.0.1 without key", method: "POST", host: "127.0.0.1:18025", path: "/mcp", code: 401},
		{name: "rest without key", method: "GET", host: local, path: "/api/groups", code: 401},
		{name: "rest with a bad key", method: "GET", host: local, path: "/api/groups",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 401},
		{name: "admin refuses agent keys", method: "GET", host: local, path: "/admin/",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 403},
		{name: "foreign host", method: "GET", host: "evil.example:18025", path: "/healthz", code: 403},
		{name: "foreign host on mcp", method: "POST", host: "evil.example", path: "/mcp", code: 403},
		{name: "unknown path", method: "GET", host: local, path: "/nope", code: 404},
		{name: "old prototype REST is gone", method: "GET", host: local, path: "/api/messages",
			hdr: []string{"Authorization", "Bearer mb_nope"}, code: 401},
	}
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

func TestNoAdminWithoutPort(t *testing.T) {
	a, err := New(context.Background(), Config{
		Secrets: secrets.NewMemory(),
		DBPath:  filepath.Join(t.TempDir(), "mailbroker.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Admin != nil {
		t.Fatal("Admin built without a Port")
	}
	if w := do(a.Handler(), "GET", "localhost", "/admin/"); w.Code != 404 {
		t.Fatalf("/admin/ without admin = %d, want 404", w.Code)
	}
}

// TestAccountChangeStartsAndStopsSync checks the admin's OnAccountChange
// hook: connecting (or reconnecting) starts the account's sync loop under
// the server's context, not the request's, and disconnecting stops it.
func TestAccountChangeStartsAndStopsSync(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t, &oauth2.Config{ClientID: "test"})
	tick := make(chan time.Time)
	a.Runner.NewTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	acct, err := a.Store.CreateAccount(ctx, "me@mine.com")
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
