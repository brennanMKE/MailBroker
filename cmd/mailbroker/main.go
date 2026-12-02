// Command mailbroker is a localhost server that syncs mail from groups of
// senders out of Gmail into an encrypted local store, and lets AI agents
// query that store with group-scoped keys over MCP and REST.
//
//	mailbroker serve     run the web admin (/admin/), MCP (/mcp) and REST (/api/) on localhost
//	mailbroker mcp       serve MCP over stdio as the agent key in $MAILBROKER_KEY
//	mailbroker version   print the version
//
// serve and mcp read an optional JSON config file (see Config), chosen with
// -config, $MAILBROKER_CONFIG, or ~/Library/Application Support/MailBroker/config.json.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/oauth2"

	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/app"
	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// version is the release version; override with -ldflags "-X main.version=…".
var version = agentapi.Version

const usage = `usage: mailbroker [-config path] <command>

commands:
  serve     run the web admin, MCP (/mcp) and REST (/api/) on http://localhost:<port>
  mcp       serve MCP over stdin/stdout as the agent key in $MAILBROKER_KEY
  version   print the version

The config file is optional; see the README for its settings.
`

func main() {
	log.SetFlags(log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprint(os.Stderr, usage)
			if ue.msg != "" {
				fmt.Fprintln(os.Stderr, "\n"+ue.msg)
			}
			os.Exit(2)
		}
		log.Fatal(err)
	}
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	global := flag.NewFlagSet("mailbroker", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	cfgFlag := global.String("config", "", "path to the config file")
	if err := global.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if global.NArg() == 0 {
		return usageError{}
	}
	cmd, rest := global.Arg(0), global.Args()[1:]
	// Flags are also accepted after the command: mailbroker serve -config x.
	sub := flag.NewFlagSet(cmd, flag.ContinueOnError)
	sub.SetOutput(io.Discard)
	sub.StringVar(cfgFlag, "config", *cfgFlag, "path to the config file")
	if err := sub.Parse(rest); err != nil {
		return usageError{err.Error()}
	}
	if sub.NArg() > 0 {
		return usageError{fmt.Sprintf("unexpected arguments: %q", sub.Args())}
	}

	switch cmd {
	case "version":
		fmt.Fprintln(stdout, "mailbroker", version)
		return nil
	case "serve", "mcp":
	default:
		return usageError{fmt.Sprintf("unknown command %q", cmd)}
	}
	path, err := configPath(*cfgFlag)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	if cmd == "mcp" {
		token, err := agentapi.KeyFromEnv()
		if err != nil {
			return err
		}
		return runMCP(ctx, cfg, keychain(), token)
	}
	ln, err := listen(cfg.Port)
	if err != nil {
		return err
	}
	return serve(ctx, cfg, keychain(), ln, stdout)
}

// keychain is the secrets store: the login Keychain under com.mailbroker,
// or under $MAILBROKER_KEYCHAIN_SERVICE when set (tests only).
func keychain() secrets.Store {
	service := secrets.Service
	if v := os.Getenv(envKeychainService); v != "" {
		service = v
	}
	return secrets.NewKeychain(service)
}

// listeners is the loopback listener set: 127.0.0.1, plus ::1 when the
// machine has IPv6 loopback (browsers may resolve localhost to either).
type listeners []net.Listener

func listen(port int) (listeners, error) {
	v4, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("listen on port %d: %w", port, err)
	}
	ls := listeners{v4}
	if v6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		ls = append(ls, v6)
	}
	return ls, nil
}

func (ls listeners) Close() {
	for _, l := range ls {
		l.Close()
	}
}

// oauthConfig loads the OAuth client. A missing file is not fatal: the
// server runs, and the Accounts page says Gmail isn't configured.
func oauthConfig(path string) (*oauth2.Config, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		log.Printf("no Google OAuth client at %s: Gmail accounts can't be connected until you put the Desktop-app client JSON there and restart", path)
		return nil, nil
	}
	return gmailsrc.OAuthConfig(path)
}

// serve runs the server on ls until ctx is done.
func serve(ctx context.Context, cfg *Config, sec secrets.Store, ls listeners, stdout io.Writer) error {
	defer ls.Close()
	oc, err := oauthConfig(cfg.CredentialsFile)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Database), 0o700); err != nil {
		return fmt.Errorf("create database folder: %w", err)
	}
	a, err := app.New(ctx, app.Config{
		Secrets:      sec,
		DBPath:       cfg.Database,
		OAuth:        oc,
		SyncInterval: time.Duration(cfg.SyncInterval),
		Port:         cfg.Port,
		Logf:         log.Printf,
	})
	if err != nil {
		return err
	}
	defer a.Close()
	if _, err := a.Admin.PrintSetupCode(stdout); err != nil {
		return err
	}
	if err := a.Start(ctx); err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, len(ls))
	for _, l := range ls {
		go func(l net.Listener) { errc <- srv.Serve(l) }(l)
	}
	origin := a.Admin.Origin()
	fmt.Fprintf(stdout, "MailBroker %s on %s/  (admin %s/admin/, MCP %s/mcp, REST %s/api/)\n",
		version, origin, origin, origin, origin)

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

// runMCP serves MCP over stdio. It opens the same database as serve, which
// may be running: the store uses WAL, a busy timeout and immediate
// transactions, so both processes can read and write it. It never creates
// the database or its key; run serve first.
func runMCP(ctx context.Context, cfg *Config, sec secrets.Store, token string) error {
	if _, err := os.Stat(cfg.Database); err != nil {
		return fmt.Errorf("no MailBroker database at %s: run `mailbroker serve` first (%w)", cfg.Database, err)
	}
	key, err := sec.Get(secrets.DatabaseKeyName)
	if errors.Is(err, secrets.ErrNotFound) {
		return errors.New("no database key in the Keychain: run `mailbroker serve` first")
	}
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.Database, key)
	if err != nil {
		return err
	}
	defer st.Close()
	return agentapi.RunStdio(ctx, st, token)
}
