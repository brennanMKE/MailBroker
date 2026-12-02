// Package admin is MailBroker's web admin: passkey (WebAuthn) sign-in, the
// session and CSRF middleware, and the admin pages under /admin/.
//
// The package builds a mountable http.Handler. The server mounts it at
// /admin/ behind its loopback and Host checks:
//
//	a, err := admin.New(ctx, admin.Config{Store: st, Port: 8787})
//	a.PrintSetupCode(os.Stdout) // first run only: prints nothing once a passkey exists
//	mux.Handle("/admin/", a)
//
// Structure for feature pages (accounts, groups, keys, settings, threads):
//
//   - Each feature adds one file, e.g. groups.go, with an init function that
//     calls registerRoutes (and registerNav for a top-level nav entry).
//   - Routes go through Router: Page for signed-in GET pages, Action for
//     signed-in state-changing requests (session + CSRF), Public for the few
//     pages reachable without a session.
//   - Templates live in templates/. Each page file defines "content" (and
//     optionally "title") and is rendered inside layout.html with
//     Admin.render. Files named _*.html are shared partials available to
//     every page ({{template "csrf" .}}, {{template "flash" .}}).
//   - Static assets live in static/ and are served at /admin/static/.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Prefix is the path every admin route lives under.
const Prefix = "/admin"

// DefaultSessionTTL is how long a sign-in lasts when Config.SessionTTL is zero.
const DefaultSessionTTL = 12 * time.Hour

// settingUserHandle is the settings key for the WebAuthn user handle (the
// single admin user's opaque ID, base64url).
const settingUserHandle = "admin_webauthn_user_id"

// Config configures the admin handler.
type Config struct {
	// Store is the encrypted database holding passkeys and sessions.
	Store *store.Store
	// Port is the server's loopback port. The WebAuthn origin is
	// http://localhost:<Port> and the relying-party ID is localhost.
	Port int
	// SessionTTL is how long a sign-in lasts. Zero means DefaultSessionTTL.
	SessionTTL time.Duration
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Admin is the web admin handler. It is safe for concurrent use.
type Admin struct {
	store      *store.Store
	groupSync  GroupSync // set by SetGroupSync (groups.go)
	origin     string
	ttl        time.Duration
	now        func() time.Time
	wa         *webauthn.WebAuthn
	userID     []byte
	setup      *setupCode
	ceremonies *ceremonyStore
	pages      *pageSet
	handler    http.Handler
	gmail      *gmailAccounts // set by SetGmail (accounts.go)
}

// New builds the admin handler. When no passkey is registered yet it creates
// the one-time setup code; show it with PrintSetupCode.
func New(ctx context.Context, cfg Config) (*Admin, error) {
	if cfg.Store == nil {
		return nil, errors.New("admin: Store is required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("admin: bad port %d", cfg.Port)
	}
	a := &Admin{
		store:  cfg.Store,
		origin: fmt.Sprintf("http://localhost:%d", cfg.Port),
		ttl:    cfg.SessionTTL,
		now:    cfg.Now,
	}
	if a.ttl <= 0 {
		a.ttl = DefaultSessionTTL
	}
	if a.now == nil {
		a.now = time.Now
	}
	var err error
	a.wa, err = webauthn.New(&webauthn.Config{
		RPID:          "localhost",
		RPDisplayName: "MailBroker",
		RPOrigins:     []string{a.origin},
	})
	if err != nil {
		return nil, fmt.Errorf("admin: webauthn: %w", err)
	}
	if a.userID, err = loadUserHandle(ctx, cfg.Store); err != nil {
		return nil, err
	}
	n, err := cfg.Store.CountPasskeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("admin: count passkeys: %w", err)
	}
	a.setup = &setupCode{}
	if n == 0 {
		if err := a.setup.generate(); err != nil {
			return nil, err
		}
	}
	a.ceremonies = newCeremonyStore(a.now)
	if a.pages, err = parsePages(); err != nil {
		return nil, err
	}
	a.handler = a.guard(a.routes())
	return a, nil
}

// ServeHTTP serves the admin routes under /admin/.
func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.handler.ServeHTTP(w, r) }

// Origin is the WebAuthn origin, http://localhost:<port>.
func (a *Admin) Origin() string { return a.origin }

// SetupCode returns the one-time setup code needed to register the first
// passkey. ok is false once a passkey exists, the code has been used, or too
// many wrong codes were tried (restart the server for a new one then).
func (a *Admin) SetupCode() (code string, ok bool) { return a.setup.current() }

// PrintSetupCode writes the setup code and where to use it to w, if there is
// one. It reports whether anything was printed. Print only to the server's
// own terminal: anyone holding the code can register the first passkey.
func (a *Admin) PrintSetupCode(w io.Writer) (bool, error) {
	code, ok := a.SetupCode()
	if !ok {
		return false, nil
	}
	_, err := fmt.Fprintf(w, "MailBroker first-run setup code: %s\nOpen %s%s/setup and enter it to register your first passkey. It works once.\n",
		code, a.origin, Prefix)
	return true, err
}

func loadUserHandle(ctx context.Context, st *store.Store) ([]byte, error) {
	v, err := st.GetSetting(ctx, settingUserHandle)
	if err == nil {
		if id, derr := base64.RawURLEncoding.DecodeString(v); derr == nil && len(id) > 0 {
			return id, nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("admin: read user handle: %w", err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	if err := st.SetSetting(ctx, settingUserHandle, base64.RawURLEncoding.EncodeToString(id)); err != nil {
		return nil, fmt.Errorf("admin: save user handle: %w", err)
	}
	return id, nil
}

// randomToken returns n random bytes as base64url.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("admin: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
