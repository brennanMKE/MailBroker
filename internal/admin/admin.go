// Package admin is MailBroker's web admin: the pages under /admin/ and the
// middleware that keeps browsers' cross-site requests out of them.
//
// Every admin route except the login page and the static assets needs a
// session, and a session needs Touch ID or the Mac password (login.go,
// docs/design.md "Trust boundary"). Any local process can reach the admin
// port, including an agent's sandboxed shell, so reaching it is not enough.
// The person at the Mac approves each login in a system prompt that shows
// the code their browser shows.
//
// The browser checks stay in place on top of the session, since any web
// page can make your browser send requests to localhost: every request must
// carry a loopback Host (no DNS rebinding), every write must come from the
// admin's own origin (Origin or Sec-Fetch-Site), and every write must carry
// the CSRF token, which is derived from a random secret made when the
// process starts.
//
// The package builds a mountable http.Handler. The server (internal/app)
// mounts it at /admin/ on the admin port:
//
//	a, err := admin.New(ctx, admin.Config{Store: st, Port: 8026, AgentPort: 8025,
//		Authenticator: localauth.New()})
//	mux.Handle("/admin/", a)
//
// Structure for feature pages (accounts, groups, keys, settings, threads):
//
//   - Each feature adds one file, e.g. groups.go, with an init function that
//     calls registerRoutes (and registerNav for a top-level nav entry).
//   - Routes go through Router: Page for GET pages, Action for
//     state-changing requests, which need the CSRF token. Both need a
//     session. PublicPage and PublicAction (no session) are only for the
//     login page and the static assets.
//   - Templates live in templates/. Each page file defines "content" (and
//     optionally "title") and is rendered inside layout.html with
//     Admin.render. Files named _*.html are shared partials available to
//     every page ({{template "csrf" .}}, {{template "flash" .}}).
//   - Static assets live in static/ and are served at /admin/static/.
package admin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"net/http"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// Prefix is the path every admin route lives under.
const Prefix = "/admin"

// Config configures the admin handler.
type Config struct {
	// Store is the encrypted database.
	Store *store.Store
	// Port is the admin port. The admin's origin is http://localhost:<Port>;
	// writes from any other origin are refused.
	Port int
	// AgentPort is the agent API's port, used in the MCP client snippets
	// shown when a key is created (http://localhost:<AgentPort>/mcp).
	AgentPort int
	// Authenticator approves logins: localauth.New() (Touch ID or the Mac
	// password) in production, a fake in tests. Nil refuses every login.
	Authenticator Authenticator
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Admin is the web admin handler. It is safe for concurrent use.
type Admin struct {
	store     *store.Store
	groupSync GroupSync // set by SetGroupSync (groups.go)
	origin    string
	agentURL  string // http://localhost:<AgentPort>
	port      int    // the admin port
	agentPort int
	newKeys   createdKeys // keys created but not yet shown (keys.go)
	now       func() time.Time
	csrf      string // this process's CSRF token (see csrfToken)
	pages     *pageSet
	handler   http.Handler
	imap      *IMAPConfig // set by SetIMAP (imap.go)
	auth      Authenticator
	logins    logins  // login codes, sessions and the rate limit (login.go)
	routeList []Route // every registered route (router.go)
}

// New builds the admin handler.
func New(ctx context.Context, cfg Config) (*Admin, error) {
	if cfg.Store == nil {
		return nil, errors.New("admin: Store is required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("admin: bad port %d", cfg.Port)
	}
	if cfg.AgentPort <= 0 || cfg.AgentPort > 65535 {
		return nil, fmt.Errorf("admin: bad agent port %d", cfg.AgentPort)
	}
	if cfg.AgentPort == cfg.Port {
		return nil, fmt.Errorf("admin: the admin and agent ports must differ (both %d)", cfg.Port)
	}
	a := &Admin{
		store:     cfg.Store,
		origin:    fmt.Sprintf("http://localhost:%d", cfg.Port),
		agentURL:  fmt.Sprintf("http://localhost:%d", cfg.AgentPort),
		port:      cfg.Port,
		agentPort: cfg.AgentPort,
		now:       cfg.Now,
		auth:      cfg.Authenticator,
	}
	if a.now == nil {
		a.now = time.Now
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("admin: CSRF secret: %w", err)
	}
	a.csrf = csrfToken(secret, a.origin)
	var err error
	if a.pages, err = parsePages(); err != nil {
		return nil, err
	}
	a.handler = a.guard(a.routes())
	return a, nil
}

// csrfToken derives the CSRF token from the per-process secret. It is bound
// to the admin origin, and it changes on every restart, so a token copied out
// of an old page stops working.
func csrfToken(secret []byte, origin string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("mailbroker admin csrf\x00" + origin))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// ServeHTTP serves the admin routes under /admin/.
func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.handler.ServeHTTP(w, r) }

// Origin is the admin's origin, http://localhost:<port>.
func (a *Admin) Origin() string { return a.origin }

// randomToken returns n random bytes as base64url.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("admin: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
