package agentapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TokenPrefix starts every agent key.
const TokenPrefix = "mb_"

// EnvKey is the environment variable stdio MCP mode reads the agent key from.
const EnvKey = "MAILBROKER_KEY"

var (
	// ErrUnknownKey means the token is missing, malformed or not in the store.
	ErrUnknownKey = errors.New("unknown agent key")
	// ErrRevokedKey means the token matches a revoked key.
	ErrRevokedKey = errors.New("agent key revoked")
)

// bearerToken extracts the token from "Authorization: Bearer <token>".
func bearerToken(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// lookupKey hashes the token and returns its key's Principal. Unknown and
// revoked keys fail; a revoked key is returned too, for the audit log. On
// success it records last_used.
func (a *api) lookupKey(ctx context.Context, token string) (Principal, error) {
	if !strings.HasPrefix(token, TokenPrefix) || len(token) == len(TokenPrefix) {
		return Principal{}, ErrUnknownKey
	}
	k, err := a.st.GetAgentKeyByHash(ctx, store.HashToken(token))
	if errors.Is(err, store.ErrNotFound) {
		return Principal{}, ErrUnknownKey
	}
	if err != nil {
		return Principal{}, fmt.Errorf("look up agent key: %w", err)
	}
	p := Principal{KeyID: k.ID, Name: k.Name, GroupIDs: k.GroupIDs}
	if k.Revoked() {
		return p, ErrRevokedKey
	}
	if err := a.st.TouchAgentKey(ctx, k.ID, a.cfg.now()); err != nil {
		a.cfg.logger.Error("agentapi: update last_used", "key", k.ID, "err", err)
	}
	return p, nil
}

// authenticate requires a valid, unrevoked agent key and puts its Principal
// in the request context. Failures get 401 and an audit row.
func (a *api) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := a.lookupKey(r.Context(), bearerToken(r))
		if err != nil {
			status, msg := http.StatusUnauthorized, "missing, unknown or revoked agent key"
			if !errors.Is(err, ErrUnknownKey) && !errors.Is(err, ErrRevokedKey) {
				status, msg = http.StatusInternalServerError, "internal error"
			}
			a.auditDenied(r, p, err)
			w.Header().Set("WWW-Authenticate", `Bearer realm="mailbroker"`)
			writeJSON(w, status, map[string]string{"error": msg})
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

func (a *api) auditDenied(r *http.Request, p Principal, err error) {
	e := store.AuditEntry{
		At:        a.cfg.now(),
		ActorKind: store.ActorAgent,
		Action:    r.Method + " " + r.URL.Path,
		Outcome:   "denied: " + err.Error(),
	}
	if p.KeyID != 0 {
		e.KeyID, e.ActorName = &p.KeyID, p.Name
	}
	a.audit(r.Context(), e)
}

// principalInfoKey is where the Principal rides in TokenInfo.Extra.
const principalInfoKey = "mailbroker.principal"

// tokenInfoVerifier adapts the Principal that authenticate already put in the
// context to the SDK's TokenInfo. The UserID binds MCP sessions to one key.
func (a *api) tokenInfoVerifier(ctx context.Context, _ string, r *http.Request) (*auth.TokenInfo, error) {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{
		UserID: p.Actor(),
		// The SDK checks this against the real clock; authenticate already
		// checked the key on this very request.
		Expiration: time.Now().Add(time.Hour),
		Extra:      map[string]any{principalInfoKey: p},
	}, nil
}

// principalResolver finds the Principal for one MCP tool call.
type principalResolver func(ctx context.Context, req *mcp.CallToolRequest) (Principal, error)

// principalFromTokenInfo reads the Principal of the HTTP request carrying this
// call, which authenticate resolved (and checked for revocation) moments ago.
func principalFromTokenInfo(_ context.Context, req *mcp.CallToolRequest) (Principal, error) {
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil {
		if p, ok := req.Extra.TokenInfo.Extra[principalInfoKey].(Principal); ok {
			return p, nil
		}
	}
	return Principal{}, ErrUnknownKey
}
