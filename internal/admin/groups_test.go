package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

// fakeGroupSync records calls and the queue it saw.
type fakeGroupSync struct {
	st        *store.Store
	processed [][]store.GroupChange
	recompute []int64
	err       error
}

func (f *fakeGroupSync) ProcessGroupChanges(ctx context.Context) error {
	pending, err := f.st.PendingGroupChanges(ctx)
	if err != nil {
		return err
	}
	f.processed = append(f.processed, pending)
	if f.err != nil {
		return f.err
	}
	ids := make([]int64, len(pending))
	for i, c := range pending {
		ids[i] = c.ID
	}
	return f.st.DeleteGroupChanges(ctx, ids)
}

func (f *fakeGroupSync) RecomputeGroupStatus(ctx context.Context, groupID int64) error {
	f.recompute = append(f.recompute, groupID)
	return f.err
}

func (e *testEnv) members(id int64) []string {
	e.t.Helper()
	ms, err := e.store.ListMembers(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, string(m.Kind)+":"+m.Value)
	}
	return out
}

func groupURL(id int64) string { return "/admin/groups/" + strconv.FormatInt(id, 10) }

func TestParseMembers(t *testing.T) {
	ms, errs := ParseMembers("Ann@Boat.com\r\n\n  @Marina.CO.uk \nBob Smith <bob@yard.example>\nboat.com\nann@boat.com\nmarina.co.uk.\n")
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	var got []string
	for _, m := range ms {
		got = append(got, string(m.Kind)+":"+m.Value)
	}
	want := []string{"address:ann@boat.com", "domain:marina.co.uk", "address:bob@yard.example", "domain:boat.com"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}

	_, errs = ParseMembers("ok.com\nnot an address@\nlocalhost\nfoo@bar@baz\nexa mple.com\n@\n")
	if len(errs) != 5 {
		t.Fatalf("errors = %q, want 5", errs)
	}
	for i, line := range []int{2, 3, 4, 5, 6} {
		if !strings.HasPrefix(errs[i], fmt.Sprintf("Line %d:", line)) {
			t.Errorf("error %d = %q, want line %d", i, errs[i], line)
		}
	}
}

func TestCreateGroupQueuesMembershipChanges(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	ctx := context.Background()
	if err := e.store.SetTimeZone(ctx, "America/Los_Angeles"); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("America/Los_Angeles")

	page := b.get("/admin/groups/new")
	wantStatus(t, "new group page", page, http.StatusOK)
	wantStart := e.now().In(loc).AddDate(0, 0, -90).Format("2006-01-02")
	for _, want := range []string{`name="start_date" required value="` + wantStart + `"`, `name="deadline" required min="0" max="260" value="1"`} {
		if !strings.Contains(string(page.body), want) {
			t.Errorf("new group page lacks default %q", want)
		}
	}

	r := b.postForm("/admin/groups", url.Values{"name": {"Boat Project"}, "members": {"ann@boat.com\nBOAT.com\n@boat.com"},
		"start_date": {"2026-09-01"}, "deadline": {"2"}})
	g, err := e.store.GetGroupByName(ctx, "Boat Project")
	if err != nil {
		t.Fatalf("group not created: %v (response %d %s)", err, r.status, r.body)
	}
	// No GroupSync wired: the changes stay queued.
	wantRedirect(t, "create", r, groupURL(g.ID)+"?done=queued")
	if g.StartDate != "2026-09-01" || g.DeadlineBusinessDays != 2 {
		t.Errorf("group = %+v", g)
	}
	if got := e.members(g.ID); !reflect.DeepEqual(got, []string{"address:ann@boat.com", "domain:boat.com"}) {
		t.Errorf("members = %v", got)
	}
	pending, _ := e.store.PendingGroupChanges(ctx)
	if len(pending) != 2 || pending[0].Kind != store.GroupMemberAdded || pending[1].Kind != store.GroupMemberAdded {
		t.Errorf("queued changes = %+v, want two member_added", pending)
	}
	edit := string(b.get(groupURL(g.ID) + "?done=queued").body)
	for _, want := range []string{"Stored mail is re-matched when sync next runs.", "2 saved changes are waiting", "ann@boat.com\nboat.com</textarea>"} {
		if !strings.Contains(edit, want) {
			t.Errorf("edit page lacks %q", want)
		}
	}
	list := string(b.get("/admin/groups").body)
	if !strings.Contains(list, `<a href="/admin/groups/`+strconv.FormatInt(g.ID, 10)+`">Boat Project</a>`) ||
		!strings.Contains(list, "<span>boat.com</span>") || !strings.Contains(list, "2 business days") {
		t.Errorf("groups list doesn't show the group:\n%s", list)
	}

	// Rejected forms keep the input and change nothing.
	r = b.postForm("/admin/groups", url.Values{"name": {"boat project"}, "members": {"bad@@x\nok.com"},
		"start_date": {"09/01/2026"}, "deadline": {"-1"}})
	wantStatus(t, "invalid create", r, http.StatusBadRequest)
	for _, want := range []string{"already exists", "Line 1:", "start date must be a date", "deadline must be a whole number", "bad@@x\nok.com</textarea>"} {
		if !strings.Contains(string(r.body), want) {
			t.Errorf("invalid create response lacks %q", want)
		}
	}
	if gs, _ := e.store.ListGroups(ctx, nil); len(gs) != 1 {
		t.Errorf("%d groups after a rejected create, want 1", len(gs))
	}
}

func TestEditGroupAppliesChanges(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	ctx := context.Background()
	fake := &fakeGroupSync{st: e.store}
	e.admin.SetGroupSync(fake)
	g := e.group("Boat Project")
	if _, err := e.store.EditGroup(ctx, store.GroupEdit{GroupID: g.ID, Add: []store.Member{
		{Kind: store.MemberAddress, Value: "ann@boat.com"}, {Kind: store.MemberDomain, Value: "old.com"}}}); err != nil {
		t.Fatal(err)
	}
	if err := fake.ProcessGroupChanges(ctx); err != nil { // as if sync already ran
		t.Fatal(err)
	}
	fake.processed = nil
	path := groupURL(g.ID)
	wantStatus(t, "edit page", b.get(path), http.StatusOK)

	// Members and start date: one EditGroup, then ProcessGroupChanges.
	r := b.postForm(path, url.Values{"name": {"Boat Project"}, "members": {"ann@boat.com\nnew.com"},
		"start_date": {"2026-08-01"}, "deadline": {"1"}})
	wantRedirect(t, "save members", r, path+"?done=saved")
	if len(fake.processed) != 1 {
		t.Fatalf("ProcessGroupChanges called %d times, want 1", len(fake.processed))
	}
	var kinds []string
	for _, c := range fake.processed[0] {
		kinds = append(kinds, fmt.Sprintf("%s %s%s%s", c.Kind, c.Value, c.OldStartDate, c.NewStartDate))
	}
	if want := []string{"member_added new.com", "member_removed old.com", "start_date 2026-09-012026-08-01"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("queued changes = %v, want %v", kinds, want)
	}
	if got := e.members(g.ID); !reflect.DeepEqual(got, []string{"address:ann@boat.com", "domain:new.com"}) {
		t.Errorf("members = %v", got)
	}
	if len(fake.recompute) != 0 {
		t.Errorf("RecomputeGroupStatus called %v; ProcessGroupChanges already recomputes", fake.recompute)
	}

	// Name and deadline only: UpdateGroup with the current start date, and a recompute.
	r = b.postForm(path, url.Values{"name": {"Boat"}, "members": {"ann@boat.com\nnew.com"},
		"start_date": {"2026-08-01"}, "deadline": {"3"}})
	wantRedirect(t, "save deadline", r, path+"?done=saved")
	got, _ := e.store.GetGroup(ctx, g.ID)
	if got.Name != "Boat" || got.DeadlineBusinessDays != 3 || got.StartDate != "2026-08-01" {
		t.Errorf("group = %+v", got)
	}
	if len(fake.processed) != 1 || !reflect.DeepEqual(fake.recompute, []int64{g.ID}) {
		t.Errorf("process calls %d, recompute %v; want 1 and [%d]", len(fake.processed), fake.recompute, g.ID)
	}

	// Saving unchanged does nothing.
	r = b.postForm(path, url.Values{"name": {"Boat"}, "members": {"new.com\nann@boat.com"},
		"start_date": {"2026-08-01"}, "deadline": {"3"}})
	wantRedirect(t, "save unchanged", r, path+"?done=saved")
	if len(fake.processed) != 1 || len(fake.recompute) != 1 {
		t.Errorf("unchanged save called sync: process %d, recompute %d", len(fake.processed), len(fake.recompute))
	}

	// A failing sync keeps the changes queued and says so.
	fake.err = errors.New("gmail down")
	r = b.postForm(path, url.Values{"name": {"Boat"}, "members": {"ann@boat.com"},
		"start_date": {"2026-08-01"}, "deadline": {"3"}})
	wantRedirect(t, "save with failing sync", r, path+"?done=retry")
	if pending, _ := e.store.PendingGroupChanges(ctx); len(pending) != 1 || pending[0].Kind != store.GroupMemberRemoved {
		t.Errorf("queue after failed sync = %+v, want the removal", pending)
	}
	if !strings.Contains(string(b.get(path+"?done=retry").body), "It is retried when sync next runs.") {
		t.Error("no retry notice")
	}

	// Another group's name is refused; unknown groups are 404.
	e.group("Taxes")
	r = b.postForm(path, url.Values{"name": {"TAXES"}, "members": {""}, "start_date": {"2026-08-01"}, "deadline": {"3"}})
	wantStatus(t, "duplicate name", r, http.StatusBadRequest)
	if got, _ := e.store.GetGroup(ctx, g.ID); got.Name != "Boat" {
		t.Errorf("name changed to %q", got.Name)
	}
	wantStatus(t, "unknown group page", b.get("/admin/groups/999"), http.StatusNotFound)
	wantStatus(t, "unknown group save", b.postForm("/admin/groups/999", url.Values{"name": {"x"}}), http.StatusNotFound)

	var actions []string
	entries, _ := e.store.ListAudit(ctx, 0, 50)
	for _, a := range entries {
		if strings.HasPrefix(a.Action, "admin.group.") {
			actions = append(actions, a.Action)
		}
	}
	if len(actions) != 4 {
		t.Errorf("group audit actions = %v, want 4 updates", actions)
	}
}

// storedThread stores a one-message thread from "from" in group gid.
func (e *testEnv) storedThread(acct store.Account, gmailID, from, subject string, groups ...int64) int64 {
	e.t.Helper()
	ctx := context.Background()
	id, err := e.store.UpsertThread(ctx, acct.ID, gmailID)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.UpsertMessage(ctx, store.Message{AccountID: acct.ID, GmailID: "m-" + gmailID, ThreadID: id,
		From: from, To: acct.Email, Subject: subject, BodyText: subject,
		InternalDate: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}); err != nil {
		e.t.Fatal(err)
	}
	for _, g := range groups {
		if err := e.store.AddThreadToGroup(ctx, id, g); err != nil {
			e.t.Fatal(err)
		}
	}
	return id
}

func TestEditGroupWithRealSyncerPurgesUnmatchedThreads(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	ctx := context.Background()
	acct, err := e.store.CreateAccount(ctx, "me@mine.com")
	if err != nil {
		t.Fatal(err)
	}
	// Removing members needs no Gmail: a client call would fail the test.
	syncer := mbsync.New(e.store, nil)
	syncer.Logf = t.Logf
	e.admin.SetGroupSync(SyncerGroupSync(syncer))
	g := e.group("Boat Project")
	if _, err := e.store.EditGroup(ctx, store.GroupEdit{GroupID: g.ID, Add: []store.Member{
		{Kind: store.MemberAddress, Value: "ann@boat.com"}, {Kind: store.MemberDomain, Value: "yard.com"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ := e.store.PendingGroupChanges(ctx)
	ids := []int64{}
	for _, c := range pending {
		ids = append(ids, c.ID)
	}
	e.store.DeleteGroupChanges(ctx, ids)
	keep := e.storedThread(acct, "t1", "Ann <ann@boat.com>", "hull", g.ID)
	drop := e.storedThread(acct, "t2", "bob@yard.com", "mast", g.ID)

	wantStatus(t, "edit page", b.get(groupURL(g.ID)), http.StatusOK)
	r := b.postForm(groupURL(g.ID), url.Values{"name": {"Boat Project"}, "members": {"ann@boat.com"},
		"start_date": {g.StartDate}, "deadline": {"1"}})
	wantRedirect(t, "remove member", r, groupURL(g.ID)+"?done=saved")
	if _, err := e.store.GetThread(ctx, drop); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("thread from the removed member: err %v, want it purged", err)
	}
	if _, err := e.store.GetThreadStatus(ctx, keep, g.ID); err != nil {
		t.Errorf("matching thread lost its group: %v", err)
	}
	if pending, _ := e.store.PendingGroupChanges(ctx); len(pending) != 0 {
		t.Errorf("queue not drained: %+v", pending)
	}
}

func TestDeleteGroupConfirmsAndPurges(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	ctx := context.Background()
	acct, _ := e.store.CreateAccount(ctx, "me@mine.com")
	boat, tax := e.group("Boat Project"), e.group("Taxes")
	only := e.storedThread(acct, "t1", "ann@boat.com", "hull", boat.ID)
	shared := e.storedThread(acct, "t2", "ann@boat.com", "invoice", boat.ID, tax.ID)
	b.createKey("Claude", boat.ID, tax.ID)
	path := groupURL(boat.ID) + "/delete"

	page := b.get(path)
	wantStatus(t, "confirm page", page, http.StatusOK)
	body := string(page.body)
	for _, want := range []string{"Delete “Boat Project”?", "1 thread is in no other group", "1 other thread stays", `name="confirm" value="delete"`} {
		if !strings.Contains(body, want) {
			t.Errorf("confirm page lacks %q", want)
		}
	}

	// Without the confirmation field nothing happens.
	wantRedirect(t, "unconfirmed delete", b.postForm(path, nil), path)
	if _, err := e.store.GetGroup(ctx, boat.ID); err != nil {
		t.Fatalf("group deleted without confirmation: %v", err)
	}

	wantRedirect(t, "delete", b.postForm(path, url.Values{"confirm": {"delete"}}), "/admin/groups?done=deleted&purged=1")
	if _, err := e.store.GetGroup(ctx, boat.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("group still there: %v", err)
	}
	if _, err := e.store.GetThread(ctx, only); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("thread only in the group: err %v, want purged", err)
	}
	if got, _ := e.store.ThreadGroupIDs(ctx, shared); !reflect.DeepEqual(got, []int64{tax.ID}) {
		t.Errorf("shared thread groups = %v, want [%d]", got, tax.ID)
	}
	if k := e.onlyKey(); !reflect.DeepEqual(k.GroupIDs, []int64{tax.ID}) {
		t.Errorf("key groups = %v, want [%d]", k.GroupIDs, tax.ID)
	}
	if !strings.Contains(string(b.get("/admin/groups?done=deleted&purged=1").body), "Group deleted. 1 thread in no other group was removed.") {
		t.Error("no deletion notice")
	}
	entries, _ := e.store.ListAudit(ctx, 0, 50)
	found := false
	for _, a := range entries {
		found = found || (a.Action == "admin.group.delete" && strings.Contains(a.Args, "1 threads purged"))
	}
	if !found {
		t.Error("deletion not audited")
	}
	wantStatus(t, "delete again", b.postForm(path, url.Values{"confirm": {"delete"}}), http.StatusNotFound)
}

func TestGroupsRequireSessionAndCSRF(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	g := e.group("Boat Project")
	anon := e.browser()
	for _, p := range []string{"/admin/groups", "/admin/groups/new", groupURL(g.ID), groupURL(g.ID) + "/delete"} {
		wantRedirect(t, p+" signed out", anon.get(p), "/admin/login")
	}
	form := url.Values{"name": {"x"}, "start_date": {"2026-09-01"}, "deadline": {"1"}, "confirm": {"delete"}, "csrf": {"x"}}
	wantStatus(t, "create signed out", anon.postForm("/admin/groups", form), http.StatusUnauthorized)
	wantStatus(t, "delete signed out", anon.postForm(groupURL(g.ID)+"/delete", form), http.StatusUnauthorized)

	wantStatus(t, "groups page", b.get("/admin/groups"), http.StatusOK)
	form.Set("csrf", "wrong")
	wantStatus(t, "create with wrong CSRF", b.postForm("/admin/groups", form), http.StatusForbidden)
	wantStatus(t, "save with wrong CSRF", b.postForm(groupURL(g.ID), form), http.StatusForbidden)
	wantStatus(t, "delete with wrong CSRF", b.postForm(groupURL(g.ID)+"/delete", form), http.StatusForbidden)
	if gs, _ := e.store.ListGroups(context.Background(), nil); len(gs) != 1 || gs[0].Name != "Boat Project" {
		t.Errorf("groups changed by refused requests: %+v", gs)
	}

	for _, p := range []string{"/admin/groups", "/admin/groups/new", groupURL(g.ID), groupURL(g.ID) + "/delete"} {
		page := string(b.get(p).body)
		if !strings.Contains(page, `class="active" aria-current="page">Groups`) {
			t.Errorf("%s: Groups nav entry not active", p)
		}
		if p != "/admin/groups" && !strings.Contains(page, `name="csrf" value="`+b.csrf+`"`) {
			t.Errorf("%s: form lacks the CSRF field", p)
		}
		if strings.Contains(page, "<script>") || strings.Contains(page, "style=") {
			t.Errorf("%s has inline script or style", p)
		}
	}
}
