// Package app assembles MailBroker's server components: the encrypted store
// (keyed from the secrets store), the Gmail sync engine with its background
// Runner, the agent API handler and the passkey-protected web admin.
// cmd/mailbroker serve and the end-to-end test (internal/e2e) build the
// server through New, so both run the same wiring.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	gosync "sync"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/brennanMKE/mailbroker/internal/admin"
	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

// Config is what New needs to assemble the server.
type Config struct {
	// Secrets holds the database key and the Gmail OAuth tokens: the
	// Keychain in production, secrets.NewMemory() in tests.
	Secrets secrets.Store
	// DBPath is the SQLCipher database file. Its key is read from Secrets
	// (generated on first run).
	DBPath string
	// OAuth is the Gmail OAuth client config (gmailsrc.OAuthConfig), used
	// to connect accounts in the admin and to refresh tokens. Nil means no
	// client is configured: the admin then can't connect accounts.
	OAuth *oauth2.Config
	// GmailOptions are appended to every Gmail client's options. Tests point
	// them at a fake Gmail server with option.WithEndpoint.
	GmailOptions []option.ClientOption
	// SyncInterval is the history poll interval; zero means
	// mbsync.DefaultInterval.
	SyncInterval time.Duration
	// AgentOptions configure the agent API handler (e.g. agentapi.WithClock).
	AgentOptions []agentapi.Option
	// Port is the loopback port the server listens on. When set, New also
	// builds the web admin, whose passkey origin is http://localhost:<Port>.
	// Zero leaves Admin nil (the agent API and sync only).
	Port int
	// AdminNow overrides the admin's clock in tests.
	AdminNow func() time.Time
	// Logf logs sync progress; nil uses log.Printf.
	Logf func(format string, args ...any)
}

// App is the assembled server. Set any Runner hooks (NewTicker, OnPass)
// before calling Start.
type App struct {
	Store  *store.Store
	Syncer *mbsync.Syncer
	Runner *mbsync.Runner
	// Agent serves /mcp and /api/ (see agentapi.Handler).
	Agent http.Handler
	// Admin serves /admin/. Nil when Config.Port is zero.
	Admin *admin.Admin

	logf func(format string, args ...any)

	mu     gosync.Mutex
	runCtx context.Context // set by Start; account loops started later use it
}

// New opens the store and builds the syncer, runner, agent handler and (with
// a Port) the admin. It does not start syncing; call Start.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.Secrets == nil {
		return nil, errors.New("app: no secrets store")
	}
	gmailConfigured := cfg.OAuth != nil
	if cfg.OAuth == nil {
		cfg.OAuth = &oauth2.Config{}
	}
	key, err := secrets.DatabaseKey(cfg.Secrets)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, cfg.DBPath, key)
	if err != nil {
		return nil, err
	}
	tokens := gmailsrc.SecretsTokenStore{Store: cfg.Secrets}
	syncer := mbsync.New(st, func(ctx context.Context, acct store.Account) (gmailsrc.Client, error) {
		return gmailsrc.NewAccountClient(ctx, cfg.OAuth, tokens, acct.Email, cfg.GmailOptions...)
	})
	syncer.Logf = cfg.Logf
	a := &App{
		Store:  st,
		Syncer: syncer,
		// NewRunner hooks RecomputeStatus into every sync pass.
		Runner: mbsync.NewRunner(syncer, cfg.SyncInterval),
		Agent:  agentapi.Handler(st, cfg.AgentOptions...),
		logf:   cfg.Logf,
	}
	if a.logf == nil {
		a.logf = log.Printf
	}
	if cfg.Port > 0 {
		adm, err := admin.New(ctx, admin.Config{Store: st, Port: cfg.Port, Now: cfg.AdminNow})
		if err != nil {
			st.Close()
			return nil, err
		}
		// Group saves re-match and backfill right away. The Syncer's lock
		// keeps that from overlapping the Runner's passes.
		adm.SetGroupSync(admin.SyncerGroupSync(syncer))
		if gmailConfigured {
			if err := adm.SetGmail(admin.GmailConfig{
				OAuth:           cfg.OAuth,
				Secrets:         cfg.Secrets,
				ClientOptions:   cfg.GmailOptions,
				OnAccountChange: a.accountChanged,
			}); err != nil {
				st.Close()
				return nil, err
			}
		}
		a.Admin = adm
	}
	return a, nil
}

// Start starts the background sync loop for every connected account. The
// loops run until ctx is done or Close is called.
func (a *App) Start(ctx context.Context) error {
	a.mu.Lock()
	a.runCtx = ctx
	a.mu.Unlock()
	if err := a.Runner.Start(ctx); err != nil {
		return fmt.Errorf("app: start sync: %w", err)
	}
	return nil
}

// accountChanged is the admin's OnAccountChange hook: an account that is
// connected (newly, or again after a reconnect or a successful check)
// starts syncing; one that is disconnected or needs reconnecting stops.
func (a *App) accountChanged(_ context.Context, acct store.Account) {
	a.mu.Lock()
	ctx := a.runCtx
	a.mu.Unlock()
	switch acct.State {
	case store.AccountConnected, store.AccountError:
		if ctx == nil {
			return // not started; Start picks it up
		}
		// The request's context ends with the request, so the loop runs
		// under the server's context from Start.
		a.Runner.StartAccount(ctx, acct.ID)
	case store.AccountDisconnected, store.AccountNeedsReconnect:
		a.Runner.StopAccount(acct.ID)
	default:
		a.logf("app: account %s has unknown state %q", acct.Email, acct.State)
	}
}

// Handler is the whole HTTP surface on one loopback port:
//
//   - /admin/ — the web admin (when built), passkey sign-in
//   - /mcp and /api/ — the agent API, agent keys only
//   - /healthz — "ok", for launchd checks
//   - / — redirects to /admin/
//
// Every request must carry a loopback Host (localhost, 127.0.0.1 or ::1),
// which blocks DNS rebinding. Browser pages requested on 127.0.0.1 or ::1
// are redirected to http://localhost:<port>, because passkeys only work on
// the localhost origin.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", a.Agent)
	mux.Handle("/api/", a.Agent)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("ok"))
	})
	if a.Admin != nil {
		mux.Handle(admin.Prefix+"/", a.Admin)
		mux.Handle("GET "+admin.Prefix, http.RedirectHandler(admin.Prefix+"/", http.StatusFound))
		mux.Handle("GET /favicon.ico", http.RedirectHandler(admin.Prefix+"/static/favicon.png", http.StatusFound))
		mux.Handle("GET /{$}", http.RedirectHandler(admin.Prefix+"/", http.StatusFound))
	}
	return localOnly(a.toLocalhost(mux))
}

// toLocalhost redirects browser GETs on a loopback IP to the same path on
// http://localhost:<port>, the only origin passkeys accept. The agent API
// and /healthz answer on any loopback host.
func (a *App) toLocalhost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := hostOnly(r.Host)
		if a.Admin != nil && host != "localhost" && (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(r.URL.Path == "/" || r.URL.Path == admin.Prefix || strings.HasPrefix(r.URL.Path, admin.Prefix+"/")) {
			http.Redirect(w, r, a.Admin.Origin()+r.URL.RequestURI(), http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localOnly rejects requests whose Host isn't loopback, which blocks DNS
// rebinding attacks from web pages open in your browser.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hostOnly(r.Host) {
		case "localhost", "127.0.0.1", "::1":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden host", http.StatusForbidden)
		}
	})
}

func hostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

// Close stops syncing and closes the store.
func (a *App) Close() error {
	a.Runner.Stop()
	return a.Store.Close()
}
