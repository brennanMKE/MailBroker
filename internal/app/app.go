// Package app assembles MailBroker's server components: the encrypted store
// (keyed from the secrets store), the Gmail sync engine with its background
// Runner, the agent API handler and the web admin. The agent API and the admin
// are served on separate loopback ports (AgentHandler and AdminHandler), so an
// agent sandbox can allow one and deny the other (docs/design.md, "Trust
// boundary").
// cmd/mailbroker serve and the end-to-end test (internal/e2e) build the
// server through New, so both run the same wiring.
package app

import (
	"context"
	"crypto/tls"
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
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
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
	// LoadOAuth, used when OAuth is nil, loads the client on each use, so a
	// credentials file added while the server runs is picked up without a
	// restart (an error wrapping fs.ErrNotExist means no file yet).
	LoadOAuth func() (*oauth2.Config, error)
	// CredentialsFile is the client JSON's path, shown in the admin's setup
	// steps.
	CredentialsFile string
	// GmailOptions are appended to every Gmail client's options. Tests point
	// them at a fake Gmail server with option.WithEndpoint.
	GmailOptions []option.ClientOption
	// IMAPTLSConfig is used for every IMAP connection: syncing an IMAP
	// account and the admin's connection test. Nil means the system roots;
	// tests pass one that trusts their in-process IMAP server.
	IMAPTLSConfig *tls.Config
	// SyncInterval is the history poll interval; zero means
	// mbsync.DefaultInterval.
	SyncInterval time.Duration
	// AgentOptions configure the agent API handler (e.g. agentapi.WithClock).
	AgentOptions []agentapi.Option
	// AgentPort is the loopback port the agent API (/mcp, /api/) listens
	// on. The admin's MCP client snippets point at it.
	AgentPort int
	// AdminPort is the loopback port the web admin listens on. When set,
	// New also builds the admin, whose origin is http://localhost:<AdminPort>;
	// AgentPort must then be set too, and differ. Zero leaves Admin nil (the
	// agent API and sync only).
	AdminPort int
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
	// Admin serves /admin/. Nil when Config.AdminPort is zero.
	Admin *admin.Admin

	logf func(format string, args ...any)

	mu     gosync.Mutex
	runCtx context.Context // set by Start; account loops started later use it
}

// New opens the store and builds the syncer, runner, agent handler and (with
// an AdminPort) the admin. It does not start syncing; call Start.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.Secrets == nil {
		return nil, errors.New("app: no secrets store")
	}
	if cfg.AdminPort > 0 && (cfg.AgentPort <= 0 || cfg.AgentPort == cfg.AdminPort) {
		return nil, fmt.Errorf("app: the admin port (%d) needs a different agent port (got %d)", cfg.AdminPort, cfg.AgentPort)
	}
	gmailConfigured := cfg.OAuth != nil || cfg.LoadOAuth != nil
	oauthFor := func() (*oauth2.Config, error) {
		switch {
		case cfg.OAuth != nil:
			return cfg.OAuth, nil
		case cfg.LoadOAuth != nil:
			return cfg.LoadOAuth()
		}
		return nil, errors.New("no Google OAuth client is configured")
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
	syncer := mbsync.New(st, func(ctx context.Context, acct store.Account) (mailsrc.Source, error) {
		switch acct.Provider {
		case mailsrc.ProviderGmailAPI, "":
			oc, err := oauthFor()
			if err != nil {
				return nil, err
			}
			c, err := gmailsrc.NewAccountClient(ctx, oc, tokens, acct.Email, cfg.GmailOptions...)
			if err != nil {
				return nil, err
			}
			return gmailsrc.NewSource(c), nil
		case mailsrc.ProviderIMAP:
			return imapSource(ctx, st, cfg.Secrets, acct, cfg.IMAPTLSConfig)
		default:
			return nil, fmt.Errorf("mail provider %q is not supported", acct.Provider)
		}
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
	if cfg.AdminPort > 0 {
		adm, err := admin.New(ctx, admin.Config{Store: st, Port: cfg.AdminPort, AgentPort: cfg.AgentPort, Now: cfg.AdminNow})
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
				LoadOAuth:       cfg.LoadOAuth,
				CredentialsFile: cfg.CredentialsFile,
				Secrets:         cfg.Secrets,
				ClientOptions:   cfg.GmailOptions,
				OnAccountChange: a.accountChanged,
			}); err != nil {
				st.Close()
				return nil, err
			}
		}
		// IMAP accounts need only the Keychain (for the app password), so
		// they can always be added. Saving one starts its sync through the
		// same hook as Gmail.
		if err := adm.SetIMAP(admin.IMAPConfig{
			Secrets:         cfg.Secrets,
			OnAccountChange: a.accountChanged,
			TLSConfig:       cfg.IMAPTLSConfig,
		}); err != nil {
			st.Close()
			return nil, err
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

// AgentHandler is the agent port's HTTP surface:
//
//   - /mcp and /api/ — the agent API, agent keys only
//   - /healthz — "ok", for launchd checks
//
// Everything else, including /admin/, is 404: the admin lives on its own
// port, which agent sandboxes must not allow. Every request must carry a
// loopback Host (localhost, 127.0.0.1 or ::1), which blocks DNS rebinding.
func (a *App) AgentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", a.Agent)
	mux.Handle("/api/", a.Agent)
	mux.HandleFunc("GET /healthz", healthz)
	return localOnly(mux)
}

// AdminHandler is the admin port's HTTP surface:
//
//   - /admin/ — the web admin (no login; see docs/design.md "Trust boundary")
//   - /healthz — "ok"
//   - / and /favicon.ico — redirects into /admin/
//
// /mcp and /api/ are 404 here. Every request must carry a loopback Host,
// and browser pages requested on 127.0.0.1 or ::1 are redirected to
// http://localhost:<admin port>, the one origin admin writes accept. With no
// admin built (AdminPort zero) only /healthz answers.
func (a *App) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	if a.Admin != nil {
		mux.Handle(admin.Prefix+"/", a.Admin)
		mux.Handle("GET "+admin.Prefix, http.RedirectHandler(admin.Prefix+"/", http.StatusFound))
		mux.Handle("GET /favicon.ico", http.RedirectHandler(admin.Prefix+"/static/favicon.png", http.StatusFound))
		mux.Handle("GET /{$}", http.RedirectHandler(admin.Prefix+"/", http.StatusFound))
	}
	return localOnly(a.toLocalhost(mux))
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok"))
}

// toLocalhost redirects browser GETs on a loopback IP to the same path on
// http://localhost:<admin port>, the only origin admin writes accept.
// /healthz answers on any loopback host.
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
