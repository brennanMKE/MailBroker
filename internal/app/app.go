// Package app assembles MailBroker's server components: the encrypted store
// (keyed from the secrets store), the Gmail sync engine with its background
// Runner, and the agent API handler. cmd/mailbroker serve (0021) and the
// end-to-end test (internal/e2e) build the server through New, so both run
// the same wiring.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"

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
	// OAuth is the Gmail OAuth client config, used to refresh tokens.
	OAuth *oauth2.Config
	// GmailOptions are appended to every Gmail client's options. Tests point
	// them at a fake Gmail server with option.WithEndpoint.
	GmailOptions []option.ClientOption
	// SyncInterval is the history poll interval; zero means
	// mbsync.DefaultInterval.
	SyncInterval time.Duration
	// AgentOptions configure the agent API handler (e.g. agentapi.WithClock).
	AgentOptions []agentapi.Option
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
}

// New opens the store and builds the syncer, runner and agent handler. It
// does not start syncing; call Start.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.Secrets == nil {
		return nil, errors.New("app: no secrets store")
	}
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
	return &App{
		Store:  st,
		Syncer: syncer,
		// NewRunner hooks RecomputeStatus into every sync pass.
		Runner: mbsync.NewRunner(syncer, cfg.SyncInterval),
		Agent:  agentapi.Handler(st, cfg.AgentOptions...),
	}, nil
}

// Start starts the background sync loop for every connected account.
func (a *App) Start(ctx context.Context) error {
	if err := a.Runner.Start(ctx); err != nil {
		return fmt.Errorf("app: start sync: %w", err)
	}
	return nil
}

// Close stops syncing and closes the store.
func (a *App) Close() error {
	a.Runner.Stop()
	return a.Store.Close()
}
