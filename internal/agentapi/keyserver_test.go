package agentapi

import (
	"context"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newKeyServer returns an MCP server that acts as the agent key token, for
// in-memory test sessions. The key must be valid now; it is looked up again
// on every tool call, so revoking it or changing its groups takes effect
// immediately, and each call updates last_used. (Agents reach MCP only over
// HTTP: stdio `mailbroker mcp` forwards to /mcp, see internal/mcpproxy.)
func newKeyServer(ctx context.Context, st *store.Store, token string, opts ...Option) (*mcp.Server, error) {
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
