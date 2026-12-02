package admin

// The home page. Until MailBroker is set up it is a getting-started
// checklist computed from the store; after that it is a short status
// summary. ?setup=1 shows the checklist anyway.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/{$}", a.home)
	})
}

// setupStep is one row of the checklist.
type setupStep struct {
	ID       string // stable name, for tests
	Title    string
	Help     string // what to do, or what was done
	Link     string
	LinkText string
	Done     bool
	Optional bool
}

type homeAccount struct {
	Email   string
	State   string
	Problem bool
}

type homeGroup struct {
	ID         int64
	Name       string
	NeedsReply int
	Overdue    int
}

type homeData struct {
	Steps    []setupStep
	Setup    bool // show the checklist
	Next     int  // the 1-based number of the first undone required step
	Accounts []homeAccount
	Groups   []homeGroup
	LastSync *time.Time
	// ZoneSet is false while no time zone or holiday is set (the optional step).
	ZoneSet bool
}

func (a *Admin) home(w http.ResponseWriter, r *http.Request) {
	d, err := a.homeData(r.Context())
	if err != nil {
		a.pageError(w, "home", err)
		return
	}
	if r.URL.Query().Get("setup") != "" {
		d.Setup = true
	}
	a.render(w, r, http.StatusOK, "home.html", View{Title: "MailBroker", Data: d})
}

// setupDone reports whether the required steps are all done.
func setupDone(steps []setupStep) bool {
	for _, s := range steps {
		if !s.Done && !s.Optional {
			return false
		}
	}
	return true
}

func (a *Admin) homeData(ctx context.Context) (homeData, error) {
	var d homeData
	accts, err := a.store.ListAccounts(ctx)
	if err != nil {
		return d, err
	}
	groups, err := a.store.ListGroups(ctx, nil)
	if err != nil {
		return d, err
	}
	keys, err := a.store.ListAgentKeys(ctx)
	if err != nil {
		return d, err
	}
	_, agentCalled, err := a.store.LastAgentCall(ctx)
	if err != nil {
		return d, err
	}
	zone, err := a.store.TimeZone(ctx)
	if err != nil {
		return d, err
	}
	holidays, err := a.store.ListHolidays(ctx)
	if err != nil {
		return d, err
	}

	// 1. The OAuth client file loads (the same loader as the Accounts page).
	oauthOK := false
	if a.gmail != nil {
		_, err := a.gmail.oauth()
		oauthOK = err == nil
	}
	// 2. An account that isn't disconnected.
	haveAccount := false
	for _, ac := range accts {
		if ac.State != store.AccountDisconnected {
			haveAccount = true
		}
		label := stateLabels[ac.State]
		if label == "" {
			label = string(ac.State)
		}
		d.Accounts = append(d.Accounts, homeAccount{Email: ac.Email, State: label,
			Problem: ac.State == store.AccountNeedsReconnect || ac.State == store.AccountError})
		if ss, err := a.store.GetSyncState(ctx, ac.ID); err == nil {
			if d.LastSync == nil || ss.UpdatedAt.After(*d.LastSync) {
				t := ss.UpdatedAt
				d.LastSync = &t
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return d, err
		}
	}
	// 3. A group with at least one member (every group has a deadline).
	groupWithMembers := false
	for _, g := range groups {
		ms, err := a.store.ListMembers(ctx, g.ID)
		if err != nil {
			return d, err
		}
		if len(ms) > 0 {
			groupWithMembers = true
			break
		}
	}
	// 4. A key that isn't revoked and can see at least one group.
	scopedKey := false
	for _, k := range keys {
		if !k.Revoked() && len(k.GroupIDs) > 0 {
			scopedKey = true
		}
	}
	d.ZoneSet = zone != "" || len(holidays) > 0

	d.Steps = []setupStep{
		{ID: "oauth", Title: "Set up Google access",
			Help: "Make a free Google OAuth client and save its credentials.json file. The Accounts page walks you through it.",
			Link: Prefix + "/accounts", LinkText: "Open Accounts", Done: oauthOK},
		{ID: "account", Title: "Connect a Gmail account",
			Help: "Click Connect Gmail and approve read-only access. MailBroker can't send or delete mail.",
			Link: Prefix + "/accounts", LinkText: "Open Accounts", Done: haveAccount},
		{ID: "group", Title: "Create a group",
			Help: "A group is a set of people, such as everyone on one project. Add their addresses or domains and a reply deadline.",
			Link: Prefix + "/groups/new", LinkText: "New group", Done: groupWithMembers},
		{ID: "key", Title: "Create an agent key",
			Help: "Make a key for your AI agent and pick the groups it may see. The page then shows how to connect the agent.",
			Link: Prefix + "/keys", LinkText: "Open Agent keys", Done: scopedKey},
		{ID: "agent", Title: "Connect an agent",
			Help: "Add MailBroker to Claude Code, Codex or OpenCode with your key. This is done once the agent makes its first call.",
			Link: Prefix + "/audit", LinkText: "Open Audit log", Done: agentCalled},
		{ID: "settings", Title: "Set your time zone and holidays", Optional: true,
			Help: "Deadlines count business days. By default that's Monday to Friday in this Mac's time zone, with no holidays.",
			Link: Prefix + "/settings", LinkText: "Open Settings", Done: d.ZoneSet},
	}
	for i, s := range d.Steps {
		if !s.Done && !s.Optional {
			d.Next = i + 1
			break
		}
	}
	d.Setup = !setupDone(d.Steps)
	if d.Setup {
		return d, nil
	}

	// Summary: needs-reply and overdue counts per group.
	cal, err := mbsync.StatusCalendar(ctx, a.store)
	if err != nil {
		return d, err
	}
	now := a.now()
	for _, g := range groups {
		sts, err := a.store.ListThreadStatuses(ctx, store.StatusFilter{Scope: store.GroupScope(g.ID),
			Statuses: []store.Status{store.StatusNeedsReply}})
		if err != nil {
			return d, err
		}
		hg := homeGroup{ID: g.ID, Name: g.Name, NeedsReply: len(sts)}
		for _, ts := range sts {
			if over, _ := mbsync.StatusOverdue(cal, ts, now); over {
				hg.Overdue++
			}
		}
		d.Groups = append(d.Groups, hg)
	}
	return d, nil
}
