// Package agentapi is MailBroker's agent-facing API: MCP (streamable HTTP at
// /mcp, which stdio `mailbroker mcp` forwards to) and REST (/api/...). Every call is authenticated with a
// per-agent key (Authorization: Bearer mb_…), which is hashed and looked up in
// the store, and every query is limited to that key's groups. A group outside
// a key's scope, and anything reachable only through it, looks as if it
// doesn't exist.
//
// Tools are defined once (see tools.go) and exposed over both MCP and REST.
// Each tool group lives in its own file and registers itself with
// addToolGroup from an init function.
package agentapi

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is reported as the MCP server version.
const Version = "0.1.0"

// Option configures Handler.
type Option func(*config)

type config struct {
	now    func() time.Time
	logger *slog.Logger
	extra  []func(*Registry) // tool groups beyond the registered ones (tests)
}

// WithClock sets the clock used for last_used and audit times.
func WithClock(now func() time.Time) Option { return func(c *config) { c.now = now } }

// WithLogger sets the logger for internal errors (audit write failures and the like).
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.logger = l } }

// withToolGroups adds tool groups to this instance only. Used by tests.
func withToolGroups(fns ...func(*Registry)) Option {
	return func(c *config) { c.extra = append(c.extra, fns...) }
}

func newConfig(opts []Option) *config {
	c := &config{now: time.Now, logger: slog.Default()}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Handler serves the agent API: /mcp (MCP streamable HTTP) and /api/ (REST),
// both behind key authentication and the loopback Host guard. Other paths
// get 404, so it can be mounted on a larger mux for exactly those prefixes.
func Handler(st *store.Store, opts ...Option) http.Handler {
	a := newAPI(st, newConfig(opts))

	// The MCP server is shared by all sessions: tools read the Principal from
	// each request's TokenInfo, so a key's scope is checked on every call.
	srv := a.newMCPServer(principalFromTokenInfo)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	// RequireBearerToken hands the SDK a TokenInfo whose UserID is the key, so
	// a session created by one key can't be used with another.
	bearer := auth.RequireBearerToken(a.tokenInfoVerifier, nil)

	mux := http.NewServeMux()
	mux.Handle("/mcp", a.authenticate(bearer(mcpHandler)))
	mux.Handle("/api/", a.authenticate(a.restMux()))
	return localOnly(mux)
}

// localOnly rejects requests whose Host isn't loopback, which blocks DNS
// rebinding attacks from web pages open in your browser. (The server in
// internal/app applies the same check to every route.)
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		switch strings.Trim(host, "[]") {
		case "localhost", "127.0.0.1", "::1":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden host", http.StatusForbidden)
		}
	})
}

// api holds what the handlers and tools share.
type api struct {
	st  *store.Store
	cfg *config
	reg *Registry
}

func newAPI(st *store.Store, cfg *config) *api {
	return &api{st: st, cfg: cfg, reg: newRegistry(cfg.extra)}
}
