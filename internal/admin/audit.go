package admin

// Audit log: agent calls (written by agentapi) and admin actions, newest
// first, paginated by entry ID.

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/audit", a.auditPage)
	})
	registerNav(NavItem{Label: "Audit log", Path: Prefix + "/audit", Order: 60})
}

// auditPageSize is how many entries one audit page shows.
const auditPageSize = 50

type auditRow struct {
	ID      int64
	At      time.Time
	Actor   string // "you", "agent <name>" or "system"
	KeyID   *int64
	Agent   bool
	Action  string
	Args    string
	Outcome string
}

type auditData struct {
	Rows  []auditRow
	Newer bool   // not on the first page
	Older string // URL of the next (older) page, if any
}

func (a *Admin) auditPage(w http.ResponseWriter, r *http.Request) {
	var before int64
	if s := r.URL.Query().Get("before"); s != "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v <= 0 {
			http.Error(w, "bad before", http.StatusBadRequest)
			return
		}
		before = v
	}
	entries, err := a.store.ListAudit(r.Context(), before, auditPageSize+1)
	if err != nil {
		a.pageError(w, "list audit", err)
		return
	}
	d := auditData{Newer: before > 0}
	if len(entries) > auditPageSize {
		entries = entries[:auditPageSize]
		q := url.Values{"before": {strconv.FormatInt(entries[len(entries)-1].ID, 10)}}
		d.Older = Prefix + "/audit?" + q.Encode()
	}
	for _, e := range entries {
		d.Rows = append(d.Rows, auditRow{
			ID: e.ID, At: e.At, Actor: auditActor(e), KeyID: e.KeyID, Agent: e.ActorKind == store.ActorAgent,
			Action: e.Action, Args: e.Args, Outcome: e.Outcome,
		})
	}
	a.render(w, r, http.StatusOK, "audit.html", View{Title: "Audit log · MailBroker", Data: d})
}

func auditActor(e store.AuditEntry) string {
	switch e.ActorKind {
	case store.ActorAdmin:
		return "you"
	case store.ActorAgent:
		if e.ActorName != "" {
			return "agent " + e.ActorName
		}
		return "agent"
	}
	if e.ActorName != "" {
		return string(e.ActorKind) + " " + e.ActorName
	}
	return string(e.ActorKind)
}
