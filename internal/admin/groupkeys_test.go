package admin

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// TestGroupFormChoosesKeys covers #0045: the group form lists unrevoked keys,
// none ticked for a new group; saving grants exactly the ticked keys, leaves
// their other groups alone, and rejects unknown or revoked keys.
func TestGroupFormChoosesKeys(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()

	other, err := e.store.CreateGroup(ctx, store.Group{Name: "Other", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(name string, groups ...int64) store.AgentKey {
		k, err := e.store.CreateAgentKey(ctx, name, store.HashToken("mb_"+name), groups)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	joey, claude, gone := mk("Joey", other.ID), mk("Claude"), mk("Gone")
	if err := e.store.RevokeAgentKey(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	groupsOf := func(k store.AgentKey) []int64 {
		got, err := e.store.GetAgentKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.GroupIDs
	}
	id := func(k store.AgentKey) string { return strconv.FormatInt(k.ID, 10) }
	box := func(k store.AgentKey, checked bool) string {
		s := `name="key" value="` + id(k) + `"`
		if checked {
			s += " checked"
		}
		return s + ">"
	}

	page := string(b.get("/admin/groups/new").body)
	for _, want := range []string{"Agent keys that can see this group", box(joey, false), box(claude, false)} {
		if !strings.Contains(page, want) {
			t.Errorf("new group page lacks %q", want)
		}
	}
	if strings.Contains(page, `value="`+id(gone)+`"`) || strings.Contains(page, " checked>") {
		t.Errorf("new group page lists a revoked key or ticks one:\n%s", page)
	}

	form := url.Values{"name": {"Small Sharp Tools"}, "members": {"smallsharptools.com"},
		"start_date": {"2026-09-01"}, "deadline": {"3"}}

	// A revoked or unknown key is rejected, and nothing is created.
	for _, bad := range []string{id(gone), "9999"} {
		f := cloneValues(form)
		f["key"] = []string{id(joey), bad}
		wantStatus(t, "create with key "+bad, b.postForm("/admin/groups", f), http.StatusBadRequest)
	}
	if _, err := e.store.GetGroupByName(ctx, "Small Sharp Tools"); err == nil {
		t.Fatal("group created despite a bad key")
	}

	// Create, ticking only Joey.
	f := cloneValues(form)
	f["key"] = []string{id(joey)}
	r := b.postForm("/admin/groups", f)
	g, err := e.store.GetGroupByName(ctx, "Small Sharp Tools")
	if err != nil {
		t.Fatalf("not created: %d %s", r.status, r.body)
	}
	if got := groupsOf(joey); !slices.Equal(got, []int64{other.ID, g.ID}) {
		t.Errorf("Joey groups = %v, want Other and the new group", got)
	}
	if got := groupsOf(claude); len(got) != 0 {
		t.Errorf("Claude gained groups %v without being ticked", got)
	}
	if got := groupsOf(gone); len(got) != 0 {
		t.Errorf("revoked key groups = %v", got)
	}

	// The edit page ticks the keys that see the group.
	page = string(b.get(groupURL(g.ID)).body)
	if !strings.Contains(page, box(joey, true)) || !strings.Contains(page, box(claude, false)) {
		t.Errorf("edit page ticks wrong keys:\n%s", page)
	}

	// Edit: swap Joey for Claude. Joey keeps Other.
	f = url.Values{"name": {"Small Sharp Tools"}, "members": {"smallsharptools.com"},
		"start_date": {"2026-09-01"}, "deadline": {"3"}, "key": {id(claude)}}
	b.postForm(groupURL(g.ID), f)
	if got := groupsOf(joey); !slices.Equal(got, []int64{other.ID}) {
		t.Errorf("after edit Joey groups = %v, want only Other", got)
	}
	if got := groupsOf(claude); !slices.Equal(got, []int64{g.ID}) {
		t.Errorf("after edit Claude groups = %v", got)
	}

	// Create with no keys ticked: no key sees it.
	f = url.Values{"name": {"Quiet"}, "members": {"quiet.com"}, "start_date": {"2026-09-01"}, "deadline": {"1"}}
	b.postForm("/admin/groups", f)
	q, err := e.store.GetGroupByName(ctx, "Quiet")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []store.AgentKey{joey, claude} {
		if slices.Contains(groupsOf(k), q.ID) {
			t.Errorf("%s gained Quiet without being ticked", k.Name)
		}
	}

	// Access changes are audited.
	entries, err := e.store.ListAudit(ctx, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range entries {
		if a.Action == "admin.group.keys" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("admin.group.keys audit rows = %d, want 2 (create, edit)", n)
	}
}

// TestGroupFormWithoutKeys says how to make a key when there are none.
func TestGroupFormWithoutKeys(t *testing.T) {
	e := newEnv(t)
	page := string(e.open().get("/admin/groups/new").body)
	if !strings.Contains(page, "No agent keys yet") || !strings.Contains(page, `href="/admin/keys"`) {
		t.Errorf("no-keys guidance missing:\n%s", page)
	}
}
