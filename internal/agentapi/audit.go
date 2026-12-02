package agentapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// Audit outcomes.
const (
	OutcomeOK       = "ok"
	OutcomeNotFound = "not_found"
)

// auditCall records one agent call: key, action (tool name for MCP, route for
// REST), JSON arguments, time and outcome.
func (a *api) auditCall(ctx context.Context, p Principal, action string, args any, err error) {
	argJSON := ""
	if args != nil {
		if b, merr := json.Marshal(args); merr == nil {
			argJSON = string(b)
		}
	}
	keyID := p.KeyID
	a.audit(ctx, store.AuditEntry{
		At:        a.cfg.now(),
		ActorKind: store.ActorAgent,
		KeyID:     &keyID,
		ActorName: p.Name,
		Action:    action,
		Args:      argJSON,
		Outcome:   outcome(err),
	})
}

func outcome(err error) string {
	var ae *ArgError
	switch {
	case err == nil:
		return OutcomeOK
	case errors.Is(err, ErrNotFound):
		return OutcomeNotFound
	case errors.As(err, &ae):
		return "bad_request: " + ae.Msg
	default:
		return "error: " + err.Error()
	}
}

// audit writes an entry. A failure is logged, not returned: the call itself
// has already happened.
func (a *api) audit(ctx context.Context, e store.AuditEntry) {
	// Write even if the request was cancelled after the work was done.
	if _, err := a.st.AppendAudit(context.WithoutCancel(ctx), e); err != nil {
		a.cfg.logger.Error("agentapi: write audit log", "action", e.Action, "err", err)
	}
}
