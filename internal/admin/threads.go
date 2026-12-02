package admin

// Threads: review thread status by group, dismiss ("no reply needed") and
// undo, and a read-only view of a thread's stored messages.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/bizdays"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/threads", a.threadsPage)
		rt.Page("GET "+Prefix+"/threads/{thread}", a.threadPage)
		rt.Action("POST "+Prefix+"/threads/{thread}/groups/{group}/dismiss", a.dismissThread)
		rt.Action("POST "+Prefix+"/threads/{thread}/groups/{group}/undo", a.undoDismissal)
	})
	registerNav(NavItem{Label: "Threads", Path: Prefix + "/threads", Order: 10})
}

// AdminActor is how the web UI admin is recorded as an actor, e.g. in
// thread_group_status.dismissed_by. Agents are "key:<id>" (agentapi
// Principal.Actor).
const AdminActor = "admin"

// threadListLimit caps the threads page; narrow the filter to see more.
const threadListLimit = 200

// maxNoteLen caps a dismissal note, in runes.
const maxNoteLen = 500

// statusFilters are the choices on the threads page, in display order.
var statusFilters = []struct {
	Value string
	Label string
}{
	{string(store.StatusNeedsReply), "Needs reply"},
	{string(store.StatusWaitingOnThem), "Waiting on them"},
	{string(store.StatusDismissed), "Dismissed"},
	{string(store.StatusDone), "Done"},
	{"all", "All"},
}

var statusLabels = map[store.Status]string{
	store.StatusNeedsReply:    "Needs reply",
	store.StatusWaitingOnThem: "Waiting on them",
	store.StatusDismissed:     "Dismissed",
	store.StatusDone:          "Done",
}

// threadRow is one (thread, group) row on the threads page, or one group's
// status on the thread page.
type threadRow struct {
	ThreadID     int64
	GroupID      int64
	GroupName    string
	Subject      string
	Participants string
	LastMessage  time.Time
	Status       store.Status
	StatusLabel  string
	DueAt        *time.Time // nil for dismissed threads and statuses without a deadline
	Overdue      bool
	OverdueDays  int
	GmailURL     string
	DismissedBy  string // "you", "agent <name>" or the raw actor
	DismissedAt  *time.Time
	DismissNote  string

	// For the dismiss and undo forms: the session's CSRF token (read by
	// {{template "csrf" .}}) and the page to return to.
	CSRF   string
	Return string
}

type threadsData struct {
	Groups    []store.Group
	Group     int64 // 0 = all groups
	Statuses  []struct{ Value, Label string }
	Status    string
	Rows      []threadRow
	Truncated bool
	NoAccount bool // no mail account is connected
}

type messageView struct {
	From        string
	To          string
	Cc          string
	Date        time.Time
	Sent        bool
	Body        string
	Attachments []store.Attachment
}

type threadData struct {
	Thread   store.Thread
	Account  string
	GmailURL string
	Rows     []threadRow
	Messages []messageView
}

// threadsView is the Data for threads.html, which renders either the list
// or one thread.
type threadsView struct {
	List   *threadsData
	Thread *threadData
}

var flashMessages = map[string]string{
	"dismissed": "Marked as no reply needed.",
	"undone":    "Dismissal undone.",
}

// gmailThreadURL links to a thread in Gmail's web UI for the given account.
// The thread's source ID is a Gmail thread ID for Gmail API accounts.
func gmailThreadURL(account, gmailThreadID string) string {
	if account == "" || gmailThreadID == "" {
		return ""
	}
	return "https://mail.google.com/mail/u/" + url.PathEscape(account) + "/#all/" + url.PathEscape(gmailThreadID)
}

// threadLink is the "Open in Gmail" link for a thread of acct, or "" when
// the account doesn't read through the Gmail API: an IMAP account's source
// IDs aren't Gmail thread IDs, and it may not be a Gmail account at all.
func threadLink(acct store.Account, sourceID string) string {
	if acct.Provider != mailsrc.ProviderGmailAPI && acct.Provider != "" {
		return ""
	}
	return gmailThreadURL(acct.Email, sourceID)
}

func (a *Admin) threadsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	d := threadsData{Status: string(store.StatusNeedsReply)}
	for _, s := range statusFilters {
		d.Statuses = append(d.Statuses, struct{ Value, Label string }{s.Value, s.Label})
	}
	if s := q.Get("status"); s != "" {
		if !validStatusFilter(s) {
			http.Error(w, "unknown status", http.StatusBadRequest)
			return
		}
		d.Status = s
	}
	var err error
	if d.Groups, err = a.store.ListGroups(ctx, nil); err != nil {
		a.pageError(w, "list groups", err)
		return
	}
	n, err := a.liveAccounts(ctx)
	if err != nil {
		a.pageError(w, "list accounts", err)
		return
	}
	d.NoAccount = n == 0
	filter := store.StatusFilter{Scope: store.AllGroups, Limit: threadListLimit + 1}
	if g := q.Get("group"); g != "" {
		id, perr := strconv.ParseInt(g, 10, 64)
		if perr != nil || id <= 0 {
			http.Error(w, "bad group", http.StatusBadRequest)
			return
		}
		d.Group = id
		filter.Scope = store.GroupScope(id)
	}
	if d.Status != "all" {
		filter.Statuses = []store.Status{store.Status(d.Status)}
	}
	statuses, err := a.store.ListThreadStatuses(ctx, filter)
	if err != nil {
		a.pageError(w, "list threads", err)
		return
	}
	if len(statuses) > threadListLimit {
		statuses, d.Truncated = statuses[:threadListLimit], true
	}
	rb := a.newRowBuilder(ctx)
	if rb.err != nil {
		a.pageError(w, "load calendar", rb.err)
		return
	}
	for _, ts := range statuses {
		row, err := rb.row(ctx, ts)
		if err != nil {
			a.pageError(w, "build thread row", err)
			return
		}
		d.Rows = append(d.Rows, row)
	}
	if d.Status == string(store.StatusNeedsReply) {
		// Most overdue (earliest due) first.
		sort.SliceStable(d.Rows, func(i, j int) bool {
			di, dj := d.Rows[i].DueAt, d.Rows[j].DueAt
			if di == nil || dj == nil {
				return di != nil
			}
			return di.Before(*dj)
		})
	}
	setRowForms(a.csrf, d.Rows, r.URL.RequestURI())
	a.render(w, r, http.StatusOK, "threads.html", View{
		Title: "Threads · MailBroker", Active: Prefix + "/threads",
		Flash: flashMessages[q.Get("flash")], Data: threadsView{List: &d},
	})
}

// setRowForms fills in what each row's dismiss and undo forms need.
func setRowForms(csrf string, rows []threadRow, ret string) {
	for i := range rows {
		rows[i].CSRF, rows[i].Return = csrf, ret
	}
}

func validStatusFilter(s string) bool {
	for _, f := range statusFilters {
		if f.Value == s {
			return true
		}
	}
	return false
}

func (a *Admin) threadPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("thread"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	t, err := a.store.GetThread(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.pageError(w, "get thread", err)
		return
	}
	rb := a.newRowBuilder(ctx)
	if rb.err != nil {
		a.pageError(w, "load calendar", rb.err)
		return
	}
	acct, err := rb.account(ctx, t.AccountID)
	if err != nil {
		a.pageError(w, "get account", err)
		return
	}
	d := threadData{Thread: t, Account: acct.Email, GmailURL: threadLink(acct, t.SourceID)}
	groupIDs, err := a.store.ThreadGroupIDs(ctx, id)
	if err != nil {
		a.pageError(w, "thread groups", err)
		return
	}
	for _, gid := range groupIDs {
		ts, err := a.store.GetThreadStatus(ctx, id, gid)
		if err != nil {
			a.pageError(w, "thread status", err)
			return
		}
		row, err := rb.row(ctx, ts)
		if err != nil {
			a.pageError(w, "build thread row", err)
			return
		}
		d.Rows = append(d.Rows, row)
	}
	setRowForms(a.csrf, d.Rows, r.URL.Path)
	msgs, err := a.store.ListThreadMessages(ctx, id)
	if err != nil {
		a.pageError(w, "thread messages", err)
		return
	}
	for _, m := range msgs {
		d.Messages = append(d.Messages, messageView{
			From: m.From, To: m.To, Cc: m.Cc, Date: m.InternalDate,
			Sent: m.FromMe, Body: m.BodyText, Attachments: m.Attachments,
		})
	}
	title := t.Subject
	if title == "" {
		title = "(no subject)"
	}
	a.render(w, r, http.StatusOK, "threads.html", View{
		Title: title + " · MailBroker", Active: Prefix + "/threads",
		Flash: flashMessages[r.URL.Query().Get("flash")], Data: threadsView{Thread: &d},
	})
}

// threadGroupParams reads the {thread} and {group} path values.
func threadGroupParams(r *http.Request) (threadID, groupID int64, ok bool) {
	t, err1 := strconv.ParseInt(r.PathValue("thread"), 10, 64)
	g, err2 := strconv.ParseInt(r.PathValue("group"), 10, 64)
	return t, g, err1 == nil && err2 == nil && t > 0 && g > 0
}

func (a *Admin) dismissThread(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	tid, gid, ok := threadGroupParams(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	note := strings.TrimSpace(r.PostFormValue("note"))
	if rs := []rune(note); len(rs) > maxNoteLen {
		note = string(rs[:maxNoteLen])
	}
	err := mbsync.DismissThread(r.Context(), a.store, tid, gid, AdminActor, note)
	a.auditThread(r, "admin.thread.dismiss", tid, gid, note, err)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.pageError(w, "dismiss thread", err)
		return
	}
	http.Redirect(w, r, withFlash(safeReturn(r.PostFormValue("return")), "dismissed"), http.StatusSeeOther)
}

func (a *Admin) undoDismissal(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	tid, gid, ok := threadGroupParams(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	err := mbsync.UndoDismissal(r.Context(), a.store, tid, gid)
	a.auditThread(r, "admin.thread.undo", tid, gid, "", err)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.pageError(w, "undo dismissal", err)
		return
	}
	http.Redirect(w, r, withFlash(safeReturn(r.PostFormValue("return")), "undone"), http.StatusSeeOther)
}

// auditThread records an admin dismiss or undo in the audit log, in the same
// table agent calls go to.
func (a *Admin) auditThread(r *http.Request, action string, threadID, groupID int64, note string, err error) {
	args := map[string]any{"thread_id": threadID, "group_id": groupID}
	if note != "" {
		args["note"] = note
	}
	b, _ := json.Marshal(args)
	outcome := "ok"
	switch {
	case errors.Is(err, store.ErrNotFound):
		outcome = "not_found"
	case err != nil:
		outcome = "error: " + err.Error()
	}
	if _, aerr := a.store.AppendAudit(context.WithoutCancel(r.Context()), store.AuditEntry{
		At: a.now(), ActorKind: store.ActorAdmin, ActorName: AdminActor,
		Action: action, Args: string(b), Outcome: outcome,
	}); aerr != nil {
		log.Printf("admin: audit %s: %v", action, aerr)
	}
}

// safeReturn keeps a post-action redirect on the threads pages.
func safeReturn(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil ||
		strings.Contains(s, `\`) || strings.HasPrefix(s, "//") ||
		!(u.Path == Prefix+"/threads" || strings.HasPrefix(u.Path, Prefix+"/threads/")) {
		return Prefix + "/threads"
	}
	return u.RequestURI()
}

func withFlash(target, flash string) string {
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	q := u.Query()
	q.Set("flash", flash)
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

func (a *Admin) pageError(w http.ResponseWriter, what string, err error) {
	log.Printf("admin: %s: %v", what, err)
	http.Error(w, "server error", http.StatusInternalServerError)
}

// rowBuilder turns status rows into threadRows, caching lookups.
type rowBuilder struct {
	a        *Admin
	cal      bizdays.Calendar
	now      time.Time
	err      error
	groups   map[int64]string
	accounts map[int64]store.Account
	keys     map[string]string
}

func (a *Admin) newRowBuilder(ctx context.Context) *rowBuilder {
	rb := &rowBuilder{a: a, now: a.now(), groups: map[int64]string{}, accounts: map[int64]store.Account{}, keys: map[string]string{}}
	rb.cal, rb.err = mbsync.StatusCalendar(ctx, a.store)
	return rb
}

func (rb *rowBuilder) account(ctx context.Context, id int64) (store.Account, error) {
	if acct, ok := rb.accounts[id]; ok {
		return acct, nil
	}
	acct, err := rb.a.store.GetAccount(ctx, id)
	if err != nil {
		return store.Account{}, err
	}
	rb.accounts[id] = acct
	return acct, nil
}

func (rb *rowBuilder) group(ctx context.Context, id int64) (string, error) {
	if n, ok := rb.groups[id]; ok {
		return n, nil
	}
	g, err := rb.a.store.GetGroup(ctx, id)
	if err != nil {
		return "", err
	}
	rb.groups[id] = g.Name
	return g.Name, nil
}

// actor describes who dismissed a thread: "you" for the admin, "agent
// <name>" for an agent key.
func (rb *rowBuilder) actor(ctx context.Context, by string) string {
	if by == AdminActor {
		return "you"
	}
	if n, ok := rb.keys[by]; ok {
		return n
	}
	out := by
	if idStr, ok := strings.CutPrefix(by, "key:"); ok {
		if id, err := strconv.ParseInt(idStr, 10, 64); err == nil {
			if k, err := rb.a.store.GetAgentKey(ctx, id); err == nil {
				out = "agent " + k.Name
			} else {
				out = "agent key " + idStr
			}
		}
	}
	rb.keys[by] = out
	return out
}

func (rb *rowBuilder) row(ctx context.Context, ts store.ThreadStatus) (threadRow, error) {
	t, err := rb.a.store.GetThread(ctx, ts.ThreadID)
	if err != nil {
		return threadRow{}, fmt.Errorf("thread %d: %w", ts.ThreadID, err)
	}
	acct, err := rb.account(ctx, t.AccountID)
	if err != nil {
		return threadRow{}, fmt.Errorf("account %d: %w", t.AccountID, err)
	}
	gname, err := rb.group(ctx, ts.GroupID)
	if err != nil {
		return threadRow{}, fmt.Errorf("group %d: %w", ts.GroupID, err)
	}
	msgs, err := rb.a.store.ListThreadMessages(ctx, ts.ThreadID)
	if err != nil {
		return threadRow{}, fmt.Errorf("messages of thread %d: %w", ts.ThreadID, err)
	}
	row := threadRow{
		ThreadID: ts.ThreadID, GroupID: ts.GroupID, GroupName: gname,
		Subject: t.Subject, Participants: participants(msgs, acct.Email), LastMessage: t.LastMessageAt,
		Status: ts.Status, StatusLabel: statusLabels[ts.Status], GmailURL: threadLink(acct, t.SourceID),
	}
	if row.StatusLabel == "" {
		row.StatusLabel = string(ts.Status)
	}
	if ts.Status != store.StatusDismissed {
		// due_at is frozen while dismissed, so it isn't shown then.
		row.DueAt = ts.DueAt
	}
	row.Overdue, row.OverdueDays = mbsync.StatusOverdue(rb.cal, ts, rb.now)
	if ts.DismissedAt != nil {
		row.DismissedBy = rb.actor(ctx, ts.DismissedBy)
		row.DismissedAt = ts.DismissedAt
		row.DismissNote = ts.DismissNote
	}
	return row, nil
}

// participants lists the people on a thread other than the account owner,
// by display name where known, senders first.
func participants(msgs []store.Message, me string) string {
	seen := map[string]bool{strings.ToLower(me): true}
	var names []string
	add := func(h string) {
		list, err := mail.ParseAddressList(h)
		if err != nil {
			for _, p := range strings.Split(h, ",") {
				if p = strings.TrimSpace(p); p != "" {
					list = append(list, &mail.Address{Address: p})
				}
			}
		}
		for _, ad := range list {
			k := strings.ToLower(ad.Address)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			if ad.Name != "" {
				names = append(names, ad.Name)
			} else {
				names = append(names, ad.Address)
			}
		}
	}
	for _, m := range msgs {
		if !m.FromMe {
			add(m.From)
		}
	}
	for _, m := range msgs {
		add(m.From)
		add(m.To)
		add(m.Cc)
	}
	const show = 4
	if len(names) > show {
		return strings.Join(names[:show], ", ") + fmt.Sprintf(" +%d", len(names)-show)
	}
	return strings.Join(names, ", ")
}
