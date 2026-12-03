package agentapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// newOverdueEnv is newTestEnv with the time zone set to UTC (so the business
// day calendar doesn't depend on the machine) plus:
//
//   - Late: a Boat thread due Thu 2026-11-26 10:00, 3 business days overdue
//   - Later: a Boat thread due Wed 2026-12-09, not due soon
//   - Dismissed: a Boat thread that was overdue but is dismissed
type overdueEnv struct {
	*testEnv
	Late, Later, Dismissed int64
}

func newOverdueEnv(t *testing.T) *overdueEnv {
	t.Helper()
	ctx := context.Background()
	e := &overdueEnv{testEnv: newTestEnv(t)}
	st := e.St
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.SetTimeZone(ctx, "UTC"))
	add := func(gmailID, from, subject, body string, arrived, due time.Time) int64 {
		id, err := st.UpsertThread(ctx, e.Account.ID, gmailID)
		must(err)
		_, err = st.UpsertMessage(ctx, store.Message{
			AccountID: e.Account.ID, ThreadID: id, SourceID: gmailID + "-m1",
			From: from, To: "me@example.com", Subject: subject, Labels: []string{"INBOX"},
			InternalDate: arrived, BodyText: body,
		})
		must(err)
		must(st.AddThreadToGroup(ctx, id, e.Boat.ID))
		must(st.SetThreadStatus(ctx, store.ThreadStatus{
			ThreadID: id, GroupID: e.Boat.ID, Status: store.StatusNeedsReply, AwaitingSince: &arrived, DueAt: &due,
		}))
		return id
	}
	e.Late = add("t-late", "Carol Diaz <carol@yard.boatyard.com>", "Rigging quote",
		strings.Repeat("The rigging quote is attached.\n\n", 20),
		time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC), time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC))
	e.Later = add("t-later", "dave@boatyard.com", "Paint colors", "Which blue?",
		time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC))
	e.Dismissed = add("t-dismissed", "erin@boatyard.com", "FYI", "No action needed.",
		time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))
	must(st.Dismiss(ctx, e.Dismissed, e.Boat.ID, "admin", ""))
	return e
}

func overdueIDs(out overdueOut) []int64 {
	ids := []int64{}
	for _, it := range out.Threads {
		ids = append(ids, it.ThreadID)
	}
	return ids
}

func sameIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestOverdueSortedMostOverdueFirst(t *testing.T) {
	e := newOverdueEnv(t)
	cs := e.session(t, tokBoth)
	var out overdueOut
	if res := callTool(t, cs, "overdue", nil, &out); res.IsError {
		t.Fatalf("overdue: %s", resultText(res))
	}
	// Tax (due tomorrow), Later and Dismissed are not overdue.
	if want := []int64{e.Late, e.BoatThread}; !sameIDs(overdueIDs(out), want) {
		t.Fatalf("threads = %v, want %v", overdueIDs(out), want)
	}
	late, boat := out.Threads[0], out.Threads[1]
	if !late.Overdue || late.OverdueBusinessDays != 3 {
		t.Errorf("late: overdue=%v days=%d, want true 3", late.Overdue, late.OverdueBusinessDays)
	}
	// Due 2 hours ago: overdue, but not yet a whole business day.
	if !boat.Overdue || boat.OverdueBusinessDays != 0 {
		t.Errorf("boat: overdue=%v days=%d, want true 0", boat.Overdue, boat.OverdueBusinessDays)
	}
	if late.Group != "Boat Project" || late.GroupID != e.Boat.ID || late.Subject != "Rigging quote" {
		t.Errorf("late: group %q/%d subject %q", late.Group, late.GroupID, late.Subject)
	}
	if late.Waiting != (overduePerson{Name: "Carol Diaz", Address: "carol@yard.boatyard.com"}) {
		t.Errorf("late waiting = %+v", late.Waiting)
	}
	if !late.WroteAt.Equal(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)) ||
		!late.DueAt.Equal(time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("late wrote_at %v due_at %v", late.WroteAt, late.DueAt)
	}
	if late.GmailLink != "https://mail.google.com/mail/u/me@example.com/#all/t-late" {
		t.Errorf("late gmail link = %q", late.GmailLink)
	}
	if !strings.HasPrefix(late.Excerpt, "The rigging quote is attached. The rigging") ||
		!strings.HasSuffix(late.Excerpt, "…") || len([]rune(late.Excerpt)) > overdueExcerptLen+1 {
		t.Errorf("late excerpt = %q", late.Excerpt)
	}
	if boat.Waiting.Name != "Alice" || boat.Waiting.Address != "alice@boatyard.com" ||
		boat.Excerpt != "The surveyor found a soft spot near the keel. Can we haul out Friday?" {
		t.Errorf("boat item = %+v", boat)
	}
	if len(out.AccountsNeedingReconnect) != 0 {
		t.Errorf("accounts needing reconnect = %+v, want none", out.AccountsNeedingReconnect)
	}
	// SharedThread is waiting_on_them in Boat.
	want := []overdueGroupCount{{e.Boat.ID, "Boat Project", 1}, {e.Tax.ID, "Taxes", 0}}
	if len(out.WaitingOnThem) != 2 || out.WaitingOnThem[0] != want[0] || out.WaitingOnThem[1] != want[1] {
		t.Errorf("waiting_on_them = %+v, want %+v", out.WaitingOnThem, want)
	}
}

func TestOverdueIncludeDueSoon(t *testing.T) {
	e := newOverdueEnv(t)
	cs := e.session(t, tokBoth)
	var out overdueOut
	if res := callTool(t, cs, "overdue", map[string]any{"include_due_soon": true}, &out); res.IsError {
		t.Fatalf("overdue: %s", resultText(res))
	}
	// Tax is due in 22 hours (within 1 business day); Later is a week out.
	if want := []int64{e.Late, e.BoatThread, e.TaxThread}; !sameIDs(overdueIDs(out), want) {
		t.Fatalf("threads = %v, want %v", overdueIDs(out), want)
	}
	tax := out.Threads[2]
	if tax.Overdue || tax.OverdueBusinessDays != 0 || tax.Group != "Taxes" ||
		tax.Waiting.Address != "bob@cpa.example" || !tax.DueAt.Equal(testNow.Add(22*time.Hour)) {
		t.Errorf("tax item = %+v", tax)
	}
}

func TestOverdueScoping(t *testing.T) {
	e := newOverdueEnv(t)

	// A Taxes key sees no Boat threads and no Boat counts.
	var out overdueOut
	callTool(t, e.session(t, tokTax), "overdue", map[string]any{"include_due_soon": true}, &out)
	if want := []int64{e.TaxThread}; !sameIDs(overdueIDs(out), want) {
		t.Errorf("tax key threads = %v, want %v", overdueIDs(out), want)
	}
	if len(out.WaitingOnThem) != 1 || out.WaitingOnThem[0].Group != "Taxes" {
		t.Errorf("tax key waiting_on_them = %+v", out.WaitingOnThem)
	}

	// The group argument narrows a multi-group key.
	out = overdueOut{}
	callTool(t, e.session(t, tokBoth), "overdue", map[string]any{"group": "Taxes", "include_due_soon": true}, &out)
	if want := []int64{e.TaxThread}; !sameIDs(overdueIDs(out), want) {
		t.Errorf("group=Taxes threads = %v, want %v", overdueIDs(out), want)
	}

	// A group outside the key's scope is not found, the same as a missing one.
	cs := e.session(t, tokBoat)
	for _, g := range []string{"Taxes", "No Such Group"} {
		res := callTool(t, cs, "overdue", map[string]any{"group": g}, nil)
		if !res.IsError || resultText(res) != groupNotFoundText(g, "Boat Project") {
			t.Errorf("boat key group=%q: IsError=%v %q, want not found", g, res.IsError, resultText(res))
		}
	}

	// A key with no groups sees nothing.
	out = overdueOut{}
	callTool(t, e.session(t, tokNone), "overdue", map[string]any{"include_due_soon": true}, &out)
	if len(out.Threads) != 0 || len(out.WaitingOnThem) != 0 {
		t.Errorf("none key = %+v, want empty", out)
	}
}

func TestOverdueReportsReconnect(t *testing.T) {
	e := newOverdueEnv(t)
	ctx := context.Background()
	if err := e.St.SetAccountState(ctx, e.Account.ID, store.AccountNeedsReconnect, "invalid_grant"); err != nil {
		t.Fatal(err)
	}
	// A second, connected account is not reported.
	if _, err := e.St.CreateAccount(ctx, "work@example.com"); err != nil {
		t.Fatal(err)
	}
	var out overdueOut
	callTool(t, e.session(t, tokTax), "overdue", nil, &out)
	want := overdueAccount{Email: "me@example.com", State: "needs_reconnect"}
	if len(out.AccountsNeedingReconnect) != 1 || out.AccountsNeedingReconnect[0] != want {
		t.Errorf("accounts needing reconnect = %+v, want [%+v]", out.AccountsNeedingReconnect, want)
	}
}

func TestOverdueREST(t *testing.T) {
	e := newOverdueEnv(t)
	srv := e.httpServer(t)
	code, body := rest(t, srv, http.MethodGet, "/api/overdue?include_due_soon=true", tokBoat, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/overdue: %d %s", code, body)
	}
	var out overdueOut
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if want := []int64{e.Late, e.BoatThread}; !sameIDs(overdueIDs(out), want) {
		t.Errorf("REST threads = %v, want %v", overdueIDs(out), want)
	}
	if !strings.Contains(string(body), `"overdue_business_days":3`) ||
		!strings.Contains(string(body), `"accounts_needing_reconnect":[]`) {
		t.Errorf("REST body = %s", body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/overdue?group=Taxes", tokBoat, nil); code != http.StatusNotFound {
		t.Errorf("GET /api/overdue?group=Taxes as boat key: %d %s, want 404", code, body)
	}
	if code, _ := rest(t, srv, http.MethodGet, "/api/overdue", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /api/overdue without a key: %d, want 401", code)
	}
	// One audit row per call (the rejected one included), under the REST route.
	n := 0
	for _, a := range e.auditLog(t) {
		if a.Action == "GET /api/overdue" {
			n++
		}
	}
	if n != 3 {
		t.Errorf("audit rows for GET /api/overdue = %d, want 3", n)
	}
}

func TestOverdueExcerpt(t *testing.T) {
	if got := overdueExcerpt("  a\n\n b\tc ", 10); got != "a b c" {
		t.Errorf("short = %q", got)
	}
	if got := overdueExcerpt("héllo wörld again", 11); got != "héllo wörld…" {
		t.Errorf("cut = %q", got)
	}
}
