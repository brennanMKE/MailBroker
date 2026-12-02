// Command mailbroker is a localhost server that syncs mail from groups of
// senders out of Gmail into an encrypted local store, and lets AI agents
// query that store with group-scoped keys over MCP and REST.
//
//	mailbroker serve     run MCP (/mcp) and REST (/api/) on the agent port and the web admin (/admin/) on the admin port
//	mailbroker mcp       MCP over stdio, forwarded to the running server's agent port as the key in $MAILBROKER_KEY
//	mailbroker version   print the version
//
// serve reads an optional JSON config file (see Config), chosen with
// -config, $MAILBROKER_CONFIG, or ~/Library/Application Support/MailBroker/config.json.
// mcp reads only the agent port: -port, then $MAILBROKER_PORT, then the
// config file's port, then 8025.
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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/app"
	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
	"github.com/brennanMKE/mailbroker/internal/mcpproxy"
	"github.com/brennanMKE/mailbroker/internal/secrets"
)

// version is the release version; override with -ldflags "-X main.version=…".
var version = agentapi.Version

const usage = `usage: mailbroker [-config path] <command>

commands:
  serve     run MCP (/mcp) and REST (/api/) on http://localhost:<port> (default 8025)
            and the web admin on http://localhost:<admin_port>/admin/ (default 8026)
  mcp       MCP over stdin/stdout for agents: forwards to the running server's
            agent port (http://localhost:<port>/mcp) as the key in $MAILBROKER_KEY
  version   print the version

flags:
  -config path       the config file
  -port N            the agent port (overrides $MAILBROKER_PORT and the config's port)
  -admin-port N      the admin port (overrides the config's admin_port; serve only)

The config file is optional; see the README for its settings. Agent sandboxes
may allow the agent port but must not allow the admin port: the admin has no
login.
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
	portFlag := global.Int("port", 0, "agent port")
	adminPortFlag := global.Int("admin-port", 0, "admin port")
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
	sub.IntVar(portFlag, "port", *portFlag, "agent port")
	sub.IntVar(adminPortFlag, "admin-port", *adminPortFlag, "admin port")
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
	case "mcp":
		if *adminPortFlag != 0 {
			return usageError{"-admin-port does not apply to mcp: it connects to the agent port"}
		}
		return runMCP(ctx, *cfgFlag, *portFlag, nil)
	case "serve":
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
	if err := cfg.overridePorts(*portFlag, *adminPortFlag); err != nil {
		return usageError{err.Error()}
	}
	agentLn, err := listen(cfg.Port)
	if err != nil {
		return err
	}
	adminLn, err := listen(cfg.AdminPort)
	if err != nil {
		agentLn.Close()
		return err
	}
	return serve(ctx, cfg, keychain(), agentLn, adminLn, stdout)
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

// oauthLoader reads the OAuth client file on each use, so a file added or
// replaced while the server runs takes effect without a restart. A missing
// file is not fatal: the Accounts page shows how to create one.
func oauthLoader(path string) func() (*oauth2.Config, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		log.Printf("no Google OAuth client at %s: only the older Gmail API connection needs one (IMAP accounts don't)", path)
	}
	return func() (*oauth2.Config, error) { return gmailsrc.OAuthConfig(path) }
}

// serve runs the agent API on agentLs and the web admin on adminLs until ctx
// is done.
func serve(ctx context.Context, cfg *Config, sec secrets.Store, agentLs, adminLs listeners, stdout io.Writer) error {
	defer agentLs.Close()
	defer adminLs.Close()
	if err := os.MkdirAll(filepath.Dir(cfg.Database), 0o700); err != nil {
		return fmt.Errorf("create database folder: %w", err)
	}
	a, err := app.New(ctx, app.Config{
		Secrets:         sec,
		DBPath:          cfg.Database,
		LoadOAuth:       oauthLoader(cfg.CredentialsFile),
		CredentialsFile: cfg.CredentialsFile,
		SyncInterval:    time.Duration(cfg.SyncInterval),
		AgentPort:       cfg.Port,
		AdminPort:       cfg.AdminPort,
		Logf:            log.Printf,
	})
	if err != nil {
		return err
	}
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		return err
	}

	servers := []*http.Server{
		{Handler: a.AgentHandler(), ReadHeaderTimeout: 10 * time.Second},
		{Handler: a.AdminHandler(), ReadHeaderTimeout: 10 * time.Second},
	}
	errc := make(chan error, len(agentLs)+len(adminLs))
	for i, ls := range []listeners{agentLs, adminLs} {
		for _, l := range ls {
			go func(srv *http.Server, l net.Listener) { errc <- srv.Serve(l) }(servers[i], l)
		}
	}
	agent := fmt.Sprintf("http://localhost:%d", cfg.Port)
	fmt.Fprintf(stdout, "MailBroker %s\n  admin:  %s/admin/  (open in your browser; agent sandboxes must not allow this port)\n  agents: %s/mcp (MCP), %s/api/ (REST)\n",
		version, a.Admin.Origin(), agent, agent)

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return errors.Join(servers[0].Shutdown(shutdown), servers[1].Shutdown(shutdown))
}

// runMCP runs the stdio MCP client: it forwards stdin/stdout (or stdio, in
// tests) to the server's agent port as the key in $MAILBROKER_KEY. It reads
// only the key and the agent port, and never opens the database, the
// Keychain or the rest of the config, so an agent sandbox can run it while
// denying MailBroker's data folder.
func runMCP(ctx context.Context, cfgFlag string, portFlag int, stdio mcp.Transport) error {
	key, err := mcpproxy.KeyFromEnv()
	if err != nil {
		return err
	}
	port, err := agentPort(cfgFlag, portFlag)
	if err != nil {
		return err
	}
	return mcpproxy.Run(ctx, mcpproxy.Config{Endpoint: mcpproxy.Endpoint(port), Key: key, Stdio: stdio})
}
