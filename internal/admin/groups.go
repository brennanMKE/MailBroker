package admin

// Groups: list, create, edit and delete the groups of senders that
// MailBroker syncs. Only the web UI can change groups; agents never can.
//
// Member and start-date changes go through store.EditGroup, which applies
// them and queues store.GroupChange rows in one transaction. Name and
// deadline go through store.UpdateGroup. After a save the handler asks
// GroupSync (SetGroupSync) to apply the queued changes to stored mail:
// re-match, backfill new members and recompute status. Without a GroupSync
// the changes stay queued for whoever runs sync.Syncer.ProcessGroupChanges.
// Deleting a group also deletes the threads that were in no other group.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/groups", a.groupsPage)
		rt.Page("GET "+Prefix+"/groups/new", a.newGroupPage)
		rt.Action("POST "+Prefix+"/groups", a.createGroup)
		rt.Page("GET "+Prefix+"/groups/{id}", a.editGroupPage)
		rt.Action("POST "+Prefix+"/groups/{id}", a.saveGroup)
		rt.Page("GET "+Prefix+"/groups/{id}/delete", a.deleteGroupPage)
		rt.Action("POST "+Prefix+"/groups/{id}/delete", a.deleteGroup)
	})
	registerNav(NavItem{Label: "Groups", Path: Prefix + "/groups", Order: 20})
}

// GroupSync applies saved group edits to the stored mail. The server wires
// one with a.SetGroupSync(admin.SyncerGroupSync(syncer)).
type GroupSync interface {
	// ProcessGroupChanges handles every queued store.GroupChange: re-match
	// stored mail, backfill what was added, recompute status.
	ProcessGroupChanges(ctx context.Context) error
	// RecomputeGroupStatus recomputes the group's thread status, after a
	// deadline-only change.
	RecomputeGroupStatus(ctx context.Context, groupID int64) error
}

// SetGroupSync makes saving a group apply it to stored mail right away.
// Call it before serving. Without it, saved changes stay queued (store
// group_changes) until sync.Syncer.ProcessGroupChanges runs, and a
// deadline-only change recomputes status directly.
func (a *Admin) SetGroupSync(gs GroupSync) { a.groupSync = gs }

// SyncerGroupSync adapts a sync.Syncer to GroupSync. Calls are serialized,
// so two saves never re-match the same queue at once.
func SyncerGroupSync(s *mbsync.Syncer) GroupSync { return &syncerGroupSync{s: s} }

type syncerGroupSync struct {
	mu gosync.Mutex
	s  *mbsync.Syncer
}

func (g *syncerGroupSync) ProcessGroupChanges(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.s.ProcessGroupChanges(ctx)
	return err
}

func (g *syncerGroupSync) RecomputeGroupStatus(ctx context.Context, groupID int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return mbsync.RecomputeGroupStatus(ctx, g.s.Store, groupID)
}

const (
	defaultStartDays    = 90
	defaultDeadline     = 1
	maxDeadline         = 260 // about a year of business days
	maxGroupName        = 80
	maxMembersPerGroup  = 2000
	groupsDateLayoutStr = "2006-01-02"
)

// groupForm is the create/edit form, as submitted or as stored.
type groupForm struct {
	ID        int64 // 0 for a new group
	Name      string
	Members   string // one per line
	StartDate string
	Deadline  string
	Keys      []keyChoice // unrevoked agent keys, ticked if they can see the group
}

// keyChoice is one agent key on the group form (#0045).
type keyChoice struct {
	ID      int64
	Name    string
	Checked bool
}

// keyChoices lists the unrevoked agent keys, ticking those in checked.
func (a *Admin) keyChoices(ctx context.Context, checked map[int64]bool) ([]keyChoice, error) {
	keys, err := a.store.ListAgentKeys(ctx)
	if err != nil {
		return nil, err
	}
	var out []keyChoice
	for _, k := range keys {
		if !k.Revoked() {
			out = append(out, keyChoice{ID: k.ID, Name: k.Name, Checked: checked[k.ID]})
		}
	}
	return out, nil
}

// groupKeyIDs returns the unrevoked keys that can see the group.
func (a *Admin) groupKeyIDs(ctx context.Context, groupID int64) (map[int64]bool, error) {
	keys, err := a.store.ListAgentKeys(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for _, k := range keys {
		if !k.Revoked() && slices.Contains(k.GroupIDs, groupID) {
			out[k.ID] = true
		}
	}
	return out, nil
}

// setGroupKeys gives exactly the ticked keys access to the group and audits
// the change. Nothing is granted that wasn't ticked.
func (a *Admin) setGroupKeys(r *http.Request, g store.Group, keyIDs []int64) error {
	added, removed, err := a.store.SetGroupKeys(r.Context(), g.ID, keyIDs)
	if err != nil {
		return err
	}
	if len(added)+len(removed) > 0 {
		a.audit(r, "admin.group.keys", fmt.Sprintf("%s (group %d); keys added %v, removed %v", g.Name, g.ID, added, removed))
	}
	return nil
}

type groupRow struct {
	ID        int64
	Name      string
	Members   []string
	StartDate string
	Deadline  int
	Threads   int
}

type groupsData struct {
	Mode    string // "list", "edit" or "delete"
	Groups  []groupRow
	Form    groupForm
	Errors  []string
	Pending int // queued changes not yet applied to stored mail
	// Delete confirmation.
	Group  store.Group
	Purge  int // threads only in this group
	Shared int // threads also in other groups
	// NoAccount is set while no mail account is connected, so there is no
	// mail for a group to find yet.
	NoAccount bool
}

// liveAccounts counts the mail accounts that aren't disconnected.
func (a *Admin) liveAccounts(ctx context.Context) (int, error) {
	accts, err := a.store.ListAccounts(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, ac := range accts {
		if ac.State != store.AccountDisconnected {
			n++
		}
	}
	return n, nil
}

func groupPath(id int64) string { return Prefix + "/groups/" + strconv.FormatInt(id, 10) }

func groupsFlash(r *http.Request) string {
	q := r.URL.Query()
	switch q.Get("done") {
	case "created":
		return "Group created and applied to stored mail."
	case "saved":
		return "Group saved and applied to stored mail."
	case "queued":
		return "Group saved. Stored mail is re-matched when sync next runs."
	case "retry":
		return "Group saved, but applying it to stored mail failed. It is retried when sync next runs."
	case "deleted":
		n, _ := strconv.Atoi(q.Get("purged"))
		return fmt.Sprintf("Group deleted. %d %s in no other group %s removed.", n, plural(n, "thread", "threads"), plural(n, "was", "were"))
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (a *Admin) renderGroups(w http.ResponseWriter, r *http.Request, status int, v View, d groupsData) {
	v.Active = Prefix + "/groups"
	if v.Title == "" {
		v.Title = "Groups"
	}
	if v.Flash == "" {
		v.Flash = groupsFlash(r)
	}
	if n, err := a.liveAccounts(r.Context()); err == nil {
		d.NoAccount = n == 0
	} else {
		log.Printf("admin: groups: list accounts: %v", err)
	}
	v.Data = d
	a.render(w, r, status, "groups.html", v)
}

func (a *Admin) groupsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groups, err := a.store.ListGroups(ctx, nil)
	if err != nil {
		a.pageError(w, "list groups", err)
		return
	}
	d := groupsData{Mode: "list", Groups: []groupRow{}}
	for _, g := range groups {
		ms, err := a.store.ListMembers(ctx, g.ID)
		if err != nil {
			a.pageError(w, "list members", err)
			return
		}
		threads, err := a.store.GroupThreadIDs(ctx, g.ID)
		if err != nil {
			a.pageError(w, "group threads", err)
			return
		}
		d.Groups = append(d.Groups, groupRow{ID: g.ID, Name: g.Name, Members: memberLines(ms),
			StartDate: g.StartDate, Deadline: g.DeadlineBusinessDays, Threads: len(threads)})
	}
	a.renderGroups(w, r, http.StatusOK, View{}, d)
}

// defaultStartDate is defaultStartDays before today in the configured time
// zone (the server's own when none is set).
func (a *Admin) defaultStartDate(ctx context.Context) string {
	loc := time.Local
	if name, err := a.store.TimeZone(ctx); err == nil && name != "" {
		if l, err := time.LoadLocation(name); err == nil {
			loc = l
		}
	}
	return a.now().In(loc).AddDate(0, 0, -defaultStartDays).Format(groupsDateLayoutStr)
}

func (a *Admin) newGroupPage(w http.ResponseWriter, r *http.Request) {
	f := groupForm{StartDate: a.defaultStartDate(r.Context()), Deadline: strconv.Itoa(defaultDeadline)}
	keys, err := a.keyChoices(r.Context(), nil) // none ticked: a new group is visible to no key until chosen
	if err != nil {
		a.pageError(w, "list keys", err)
		return
	}
	f.Keys = keys
	a.renderGroups(w, r, http.StatusOK, View{Title: "New group"}, groupsData{Mode: "edit", Form: f})
}

// pathGroup loads the group named by the {id} path value, answering 404 itself.
func (a *Admin) pathGroup(w http.ResponseWriter, r *http.Request) (store.Group, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return store.Group{}, false
	}
	g, err := a.store.GetGroup(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return store.Group{}, false
	}
	if err != nil {
		a.pageError(w, "get group", err)
		return store.Group{}, false
	}
	return g, true
}

func (a *Admin) pendingChanges(ctx context.Context, groupID int64) (int, error) {
	all, err := a.store.PendingGroupChanges(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range all {
		if c.GroupID == groupID {
			n++
		}
	}
	return n, nil
}

func (a *Admin) editGroupPage(w http.ResponseWriter, r *http.Request) {
	g, ok := a.pathGroup(w, r)
	if !ok {
		return
	}
	ms, err := a.store.ListMembers(r.Context(), g.ID)
	if err != nil {
		a.pageError(w, "list members", err)
		return
	}
	pending, err := a.pendingChanges(r.Context(), g.ID)
	if err != nil {
		a.pageError(w, "pending changes", err)
		return
	}
	f := groupForm{ID: g.ID, Name: g.Name, Members: strings.Join(memberLines(ms), "\n"),
		StartDate: g.StartDate, Deadline: strconv.Itoa(g.DeadlineBusinessDays)}
	has, err := a.groupKeyIDs(r.Context(), g.ID)
	if err == nil {
		f.Keys, err = a.keyChoices(r.Context(), has)
	}
	if err != nil {
		a.pageError(w, "list keys", err)
		return
	}
	a.renderGroups(w, r, http.StatusOK, View{Title: g.Name}, groupsData{Mode: "edit", Form: f, Pending: pending})
}

// memberLines shows members one per line, addresses first, as the form takes them.
func memberLines(ms []store.Member) []string {
	out := make([]string, 0, len(ms))
	for _, kind := range []store.MemberKind{store.MemberAddress, store.MemberDomain} {
		for _, m := range ms {
			if m.Kind == kind {
				out = append(out, m.Value)
			}
		}
	}
	return out
}

// domainRe accepts a hostname with at least two labels.
var domainRe = regexp.MustCompile(`^([\p{L}\p{N}]([\p{L}\p{N}-]*[\p{L}\p{N}])?\.)+[\p{L}\p{N}]([\p{L}\p{N}-]*[\p{L}\p{N}])?$`)

// ParseMembers parses the members textarea: one address or domain per line.
// A line with a local part ("ann@boat.com", "Ann <ann@boat.com>") is an
// address, parsed with net/mail. Anything else ("boat.com", "@boat.com") is a
// domain, lowercased without the leading "@". Blank lines are skipped and
// duplicates dropped, keeping the first. It returns one error per bad line.
func ParseMembers(text string) ([]store.Member, []string) {
	var out []store.Member
	var errs []string
	seen := map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m store.Member
		if strings.Contains(strings.TrimPrefix(line, "@"), "@") {
			addr, err := mail.ParseAddress(line)
			if err != nil {
				errs = append(errs, fmt.Sprintf("Line %d: %q is not an email address.", i+1, line))
				continue
			}
			m = store.Member{Kind: store.MemberAddress, Value: strings.ToLower(addr.Address)}
		} else {
			d := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(line), "@"), ".")
			if !domainRe.MatchString(d) {
				errs = append(errs, fmt.Sprintf("Line %d: %q is not a domain such as example.com.", i+1, line))
				continue
			}
			m = store.Member{Kind: store.MemberDomain, Value: d}
		}
		key := string(m.Kind) + ":" + m.Value
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	if len(out) > maxMembersPerGroup {
		errs = append(errs, fmt.Sprintf("A group can have at most %d members.", maxMembersPerGroup))
	}
	return out, errs
}

// parsedGroup is a validated form.
type parsedGroup struct {
	name     string
	members  []store.Member
	start    string
	deadline int
	keys     []int64 // agent keys ticked to see the group
}

// parseGroupForm reads and validates the form. It returns the submitted
// form (to redisplay) and the errors, if any.
func (a *Admin) parseGroupForm(r *http.Request, id int64) (groupForm, parsedGroup, []string) {
	f := groupForm{ID: id, Name: strings.TrimSpace(r.PostFormValue("name")),
		Members:   strings.ReplaceAll(r.PostFormValue("members"), "\r\n", "\n"),
		StartDate: strings.TrimSpace(r.PostFormValue("start_date")),
		Deadline:  strings.TrimSpace(r.PostFormValue("deadline"))}
	p := parsedGroup{name: f.Name, start: f.StartDate}
	var errs []string
	switch {
	case f.Name == "":
		errs = append(errs, "Give the group a name.")
	case len([]rune(f.Name)) > maxGroupName:
		errs = append(errs, fmt.Sprintf("The name can be at most %d characters.", maxGroupName))
	default:
		other, err := a.store.GetGroupByName(r.Context(), f.Name)
		if err == nil && other.ID != id {
			errs = append(errs, fmt.Sprintf("A group named %q already exists.", other.Name))
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, "Could not check the name; try again.")
			log.Printf("admin: groups: name check: %v", err)
		}
	}
	var merrs []string
	p.members, merrs = ParseMembers(f.Members)
	errs = append(errs, merrs...)
	if _, err := time.Parse(groupsDateLayoutStr, f.StartDate); err != nil {
		errs = append(errs, "The start date must be a date (YYYY-MM-DD).")
	}
	n, err := strconv.Atoi(f.Deadline)
	if err != nil || n < 0 || n > maxDeadline {
		errs = append(errs, fmt.Sprintf("The deadline must be a whole number of business days from 0 to %d.", maxDeadline))
	}
	p.deadline = n
	ticked := map[int64]bool{}
	for _, v := range r.PostForm["key"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			errs = append(errs, "Unknown agent key.")
			continue
		}
		ticked[id] = true
	}
	keys, err := a.keyChoices(r.Context(), ticked)
	if err != nil {
		errs = append(errs, "Could not list agent keys; try again.")
		log.Printf("admin: groups: list keys: %v", err)
	}
	f.Keys = keys
	listed := map[int64]bool{}
	for _, k := range keys {
		listed[k.ID] = true
	}
	for id := range ticked {
		if !listed[id] {
			errs = append(errs, "Unknown or revoked agent key; reload the page and try again.")
			break
		}
		p.keys = append(p.keys, id)
	}
	return f, p, errs
}

func (a *Admin) parseGroupRequest(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

func (a *Admin) createGroup(w http.ResponseWriter, r *http.Request) {
	if !a.parseGroupRequest(w, r) {
		return
	}
	f, p, errs := a.parseGroupForm(r, 0)
	if len(errs) > 0 {
		a.renderGroups(w, r, http.StatusBadRequest, View{Title: "New group"}, groupsData{Mode: "edit", Form: f, Errors: errs})
		return
	}
	ctx := r.Context()
	g, err := a.store.CreateGroup(ctx, store.Group{Name: p.name, StartDate: p.start, DeadlineBusinessDays: p.deadline})
	if err != nil {
		a.pageError(w, "create group", err)
		return
	}
	changes, err := a.store.EditGroup(ctx, store.GroupEdit{GroupID: g.ID, Add: p.members})
	if err != nil {
		// Don't leave a half-made group behind.
		if _, derr := a.store.DeleteGroupAndPurge(ctx, g.ID); derr != nil {
			log.Printf("admin: groups: undo create %d: %v", g.ID, derr)
		}
		a.pageError(w, "add members", err)
		return
	}
	a.audit(r, "admin.group.create", fmt.Sprintf("%s (group %d); %d members; start %s; deadline %d",
		g.Name, g.ID, len(p.members), p.start, p.deadline))
	if err := a.setGroupKeys(r, g, p.keys); err != nil {
		a.pageError(w, "set group keys", err)
		return
	}
	done := a.applyGroupEdit(ctx, g.ID, len(changes) > 0, false)
	if done == "saved" {
		done = "created"
	}
	http.Redirect(w, r, groupPath(g.ID)+"?done="+done, http.StatusSeeOther)
}

func (a *Admin) saveGroup(w http.ResponseWriter, r *http.Request) {
	if !a.parseGroupRequest(w, r) {
		return
	}
	g, ok := a.pathGroup(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	f, p, errs := a.parseGroupForm(r, g.ID)
	if len(errs) > 0 {
		pending, _ := a.pendingChanges(ctx, g.ID)
		a.renderGroups(w, r, http.StatusBadRequest, View{Title: g.Name},
			groupsData{Mode: "edit", Form: f, Errors: errs, Pending: pending})
		return
	}
	current, err := a.store.ListMembers(ctx, g.ID)
	if err != nil {
		a.pageError(w, "list members", err)
		return
	}
	add, remove := memberDelta(current, p.members)
	edit := store.GroupEdit{GroupID: g.ID, Add: add, Remove: remove}
	if p.start != g.StartDate {
		edit.StartDate = p.start
	}
	changes, err := a.store.EditGroup(ctx, edit)
	if err != nil {
		a.pageError(w, "edit group", err)
		return
	}
	deadlineChanged := p.deadline != g.DeadlineBusinessDays
	if p.name != g.Name || deadlineChanged {
		// The start date is already current (EditGroup set it).
		if err := a.store.UpdateGroup(ctx, store.Group{ID: g.ID, Name: p.name, StartDate: p.start,
			DeadlineBusinessDays: p.deadline}); err != nil {
			a.pageError(w, "update group", err)
			return
		}
	}
	a.audit(r, "admin.group.update", fmt.Sprintf("%s (group %d); +%d -%d members; start %s; deadline %d",
		p.name, g.ID, len(add), len(remove), p.start, p.deadline))
	if err := a.setGroupKeys(r, store.Group{ID: g.ID, Name: p.name}, p.keys); err != nil {
		a.pageError(w, "set group keys", err)
		return
	}
	done := a.applyGroupEdit(ctx, g.ID, len(changes) > 0, deadlineChanged)
	http.Redirect(w, r, groupPath(g.ID)+"?done="+done, http.StatusSeeOther)
}

// memberDelta returns the members to add and remove to go from current to want.
func memberDelta(current, want []store.Member) (add, remove []store.Member) {
	key := func(m store.Member) string { return string(m.Kind) + ":" + m.Value }
	have := map[string]bool{}
	for _, m := range current {
		have[key(m)] = true
	}
	keep := map[string]bool{}
	for _, m := range want {
		keep[key(m)] = true
		if !have[key(m)] {
			add = append(add, store.Member{Kind: m.Kind, Value: m.Value})
		}
	}
	for _, m := range current {
		if !keep[key(m)] {
			remove = append(remove, store.Member{Kind: m.Kind, Value: m.Value})
		}
	}
	return add, remove
}

// applyGroupEdit applies a saved edit to stored mail and returns the "done"
// flash key. queued says EditGroup queued changes; deadlineChanged says the
// deadline changed, which needs a status recompute on its own.
func (a *Admin) applyGroupEdit(ctx context.Context, groupID int64, queued, deadlineChanged bool) string {
	// Finish even if the browser goes away; the work is idempotent anyway.
	ctx = context.WithoutCancel(ctx)
	switch {
	case queued && a.groupSync == nil:
		if deadlineChanged {
			if err := mbsync.RecomputeGroupStatus(ctx, a.store, groupID); err != nil {
				log.Printf("admin: groups: recompute status of group %d: %v", groupID, err)
			}
		}
		return "queued"
	case queued:
		// Re-matching recomputes the group's status, deadline included.
		if err := a.groupSync.ProcessGroupChanges(ctx); err != nil {
			log.Printf("admin: groups: apply changes to group %d: %v", groupID, err)
			return "retry"
		}
	case deadlineChanged:
		var err error
		if a.groupSync != nil {
			err = a.groupSync.RecomputeGroupStatus(ctx, groupID)
		} else {
			err = mbsync.RecomputeGroupStatus(ctx, a.store, groupID)
		}
		if err != nil {
			log.Printf("admin: groups: recompute status of group %d: %v", groupID, err)
			return "retry"
		}
	}
	return "saved"
}

func (a *Admin) deleteGroupPage(w http.ResponseWriter, r *http.Request) {
	g, ok := a.pathGroup(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	purge, err := a.store.GroupOnlyThreadCount(ctx, g.ID)
	if err != nil {
		a.pageError(w, "count threads", err)
		return
	}
	all, err := a.store.GroupThreadIDs(ctx, g.ID)
	if err != nil {
		a.pageError(w, "group threads", err)
		return
	}
	a.renderGroups(w, r, http.StatusOK, View{Title: "Delete " + g.Name},
		groupsData{Mode: "delete", Group: g, Purge: purge, Shared: len(all) - purge})
}

func (a *Admin) deleteGroup(w http.ResponseWriter, r *http.Request) {
	if !a.parseGroupRequest(w, r) {
		return
	}
	g, ok := a.pathGroup(w, r)
	if !ok {
		return
	}
	if r.PostFormValue("confirm") != "delete" {
		http.Redirect(w, r, groupPath(g.ID)+"/delete", http.StatusSeeOther)
		return
	}
	purged, err := a.store.DeleteGroupAndPurge(r.Context(), g.ID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.pageError(w, "delete group", err)
		return
	}
	a.audit(r, "admin.group.delete", fmt.Sprintf("%s (group %d); %d threads purged", g.Name, g.ID, purged))
	http.Redirect(w, r, Prefix+"/groups?done=deleted&purged="+strconv.Itoa(purged), http.StatusSeeOther)
}
