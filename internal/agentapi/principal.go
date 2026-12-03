package agentapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// Principal is the authenticated agent key behind a request.
type Principal struct {
	KeyID    int64
	Name     string
	GroupIDs []int64
}

// Scope is the store scope for this principal: exactly its groups. A key with
// no groups gets the zero-match scope, never AllGroups.
func (p Principal) Scope() store.Scope { return ScopeFor(p) }

// ScopeFor turns a Principal into a store.Scope. Every store query an agent
// call makes must use it.
func ScopeFor(p Principal) store.Scope {
	return store.GroupScope(slices.Clone(p.GroupIDs)...)
}

// CanSee reports whether the group is in the principal's scope.
func (p Principal) CanSee(groupID int64) bool { return slices.Contains(p.GroupIDs, groupID) }

// Actor is how this key is recorded as an actor, e.g. in thread_group_status.dismissed_by: "key:<id>".
func (p Principal) Actor() string { return "key:" + strconv.FormatInt(p.KeyID, 10) }

type principalKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the Principal in ctx, if any.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// ErrNotFound is returned for anything missing or outside the key's scope;
// the two are deliberately indistinguishable. REST maps it to 404.
var ErrNotFound = errors.New("not found")

// VisibleGroups returns the groups in p's scope, ordered by name.
func VisibleGroups(ctx context.Context, st *store.Store, p Principal) ([]store.Group, error) {
	if len(p.GroupIDs) == 0 {
		return []store.Group{}, nil
	}
	return st.ListGroups(ctx, slices.Clone(p.GroupIDs))
}

// GroupNotFoundError is a group argument that names no group the key can see
// (#0044). It lists the groups the key can see, so an agent tells the user
// instead of substituting another group, and reads the same whether the group
// exists outside the scope or not at all. It matches ErrNotFound (REST 404).
type GroupNotFoundError struct {
	Ref     string   // the group argument as given
	Visible []string // names of the groups the key can see
}

func (e *GroupNotFoundError) Error() string {
	msg := fmt.Sprintf("no group %q for this key; ", e.Ref)
	if len(e.Visible) == 0 {
		msg += "it can see no groups"
	} else {
		msg += "it can see: " + strings.Join(e.Visible, ", ")
	}
	return msg + ". Don't answer with another group's mail: tell the user this key can't see it. " +
		"They can add groups to this key on the MailBroker admin's Agent keys page."
}

// Is makes a GroupNotFoundError match ErrNotFound.
func (e *GroupNotFoundError) Is(target error) bool { return target == ErrNotFound }

func groupNotFound(ctx context.Context, st *store.Store, p Principal, ref string) error {
	visible, err := VisibleGroups(ctx, st, p)
	if err != nil {
		return err
	}
	gerr := &GroupNotFoundError{Ref: ref}
	for _, g := range visible {
		gerr.Visible = append(gerr.Visible, g.Name)
	}
	return gerr
}

// ResolveGroup finds a group in p's scope by name (case-insensitive) or by
// numeric ID. A group outside the scope, or missing, returns a
// *GroupNotFoundError (which matches ErrNotFound).
func ResolveGroup(ctx context.Context, st *store.Store, p Principal, ref string) (store.Group, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Group{}, ErrNotFound
	}
	if id, perr := strconv.ParseInt(ref, 10, 64); perr == nil && p.CanSee(id) {
		g, err := st.GetGroup(ctx, id)
		if err == nil {
			return g, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.Group{}, err
		}
	}
	// By name (also covers a group named like a number, e.g. "2024").
	g, err := st.GetGroupByName(ctx, ref)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !p.CanSee(g.ID)) {
		return store.Group{}, groupNotFound(ctx, st, p, ref)
	}
	if err != nil {
		return store.Group{}, err
	}
	return g, nil
}

// VisibleThread returns a thread and the groups it belongs to that p can see.
// A thread that is in none of p's groups (even if it exists in another group)
// returns ErrNotFound.
func VisibleThread(ctx context.Context, st *store.Store, p Principal, threadID int64) (store.Thread, []int64, error) {
	groups, err := st.ThreadGroupIDs(ctx, threadID)
	if err != nil {
		return store.Thread{}, nil, err
	}
	var visible []int64
	for _, g := range groups {
		if p.CanSee(g) {
			visible = append(visible, g)
		}
	}
	if len(visible) == 0 {
		return store.Thread{}, nil, ErrNotFound
	}
	t, err := st.GetThread(ctx, threadID)
	if err != nil {
		return store.Thread{}, nil, mapNotFound(err)
	}
	return t, visible, nil
}

func mapNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	return err
}
