package agentapi

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// KeyFromEnv returns the agent key from MAILBROKER_KEY, or an error if unset.
func KeyFromEnv() (string, error) {
	key := strings.TrimSpace(os.Getenv(EnvKey))
	if key == "" {
		return "", fmt.Errorf("%s must be set to an agent key (mb_…) for stdio MCP mode", EnvKey)
	}
	return key, nil
}

// NewKeyServer returns an MCP server that acts as the agent key token, for
// stdio and other single-client transports. The key must be valid now; it is
// looked up again on every tool call, so revoking it or changing its groups
// takes effect immediately, and each call updates last_used.
func NewKeyServer(ctx context.Context, st *store.Store, token string, opts ...Option) (*mcp.Server, error) {
	a := newAPI(st, newConfig(opts))
	if _, err := a.lookupKey(ctx, token); err != nil {
		return nil, err
	}
	resolve := func(ctx context.Context, req *mcp.CallToolRequest) (Principal, error) {
		p, err := a.lookupKey(ctx, token)
		if err != nil {
			action := "mcp"
			if req != nil && req.Params != nil {
				action = req.Params.Name
			}
			e := store.AuditEntry{At: a.cfg.now(), ActorKind: store.ActorAgent, Action: action,
				Outcome: "denied: " + err.Error()}
			if p.KeyID != 0 {
				e.KeyID, e.ActorName = &p.KeyID, p.Name
			}
			a.audit(ctx, e)
			return Principal{}, err
		}
		return p, nil
	}
	return a.newMCPServer(resolve), nil
}

// RunStdio serves MCP over stdin/stdout as the agent key token (normally from
// KeyFromEnv) until the client disconnects or ctx is done. It applies the same
// scoping and audit logging as the HTTP API.
func RunStdio(ctx context.Context, st *store.Store, token string, opts ...Option) error {
	srv, err := NewKeyServer(ctx, st, token, opts...)
	if err != nil {
		return fmt.Errorf("agentapi: %w", err)
	}
	return srv.Run(ctx, &mcp.StdioTransport{})
}
