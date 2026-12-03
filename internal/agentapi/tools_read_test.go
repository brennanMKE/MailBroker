package agentapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

func TestReadToolsListed(t *testing.T) {
	e := newTestEnv(t)
	cs := e.session(t, tokBoat)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"list_groups": false, "list_threads": false, "get_thread": false, "search": false}
	for _, tool := range res.Tools {
		if _, ok := want[tool.Name]; !ok {
			continue
		}
		want[tool.Name] = true
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s: not marked read-only", tool.Name)
		}
		if tool.OutputSchema == nil {
			t.Errorf("%s: no output schema", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("%s: no description", tool.Name)
		}
		if tool.Name == "get_thread" || tool.Name == "search" {
			if !strings.Contains(tool.Description, "trimmed") || !strings.Contains(tool.Description, "attachments") {
				t.Errorf("%s: description doesn't say bodies are trimmed and attachments unavailable: %q", tool.Name, tool.Description)
			}
		}
	}
	for name, ok := range want {
		if !ok {
			t.Errorf("tool %s not listed", name)
		}
	}
	// Output schemas carry field descriptions.
	b, _ := json.Marshal(res.Tools)
	if !strings.Contains(string(b), "whole business days past due_at") {
		t.Errorf("output schema lacks field descriptions")
	}
}

func TestListGroupsScopedWithCounts(t *testing.T) {
	e := newTestEnv(t)

	var boat ListGroupsOut
	callTool(t, e.session(t, tokBoat), "list_groups", nil, &boat)
	if len(boat.Groups) != 1 {
		t.Fatalf("boat key sees %d groups, want 1: %+v", len(boat.Groups), boat)
	}
	g := boat.Groups[0]
	wantCounts := StatusCounts{NeedsReply: 1, WaitingOnThem: 1, Overdue: 1}
	if g.Name != "Boat Project" || g.ID != e.Boat.ID || g.DeadlineBusinessDays != 1 || g.Threads != 2 || g.Counts != wantCounts {
		t.Errorf("boat group = %+v", g)
	}

	var both ListGroupsOut
	callTool(t, e.session(t, tokBoth), "list_groups", nil, &both)
	if len(both.Groups) != 2 || both.Groups[1].Name != "Taxes" {
		t.Fatalf("both key groups = %+v", both)
	}
	if tax := both.Groups[1]; tax.Counts != (StatusCounts{NeedsReply: 1, Done: 1}) || tax.DeadlineBusinessDays != 2 {
		t.Errorf("tax group = %+v", tax)
	}

	res := callTool(t, e.session(t, tokNone), "list_groups", nil, nil)
	if b, _ := json.Marshal(res.StructuredContent); string(b) != `{"groups":[]}` {
		t.Errorf("no-group key: got %s, want an empty (non-null) list", b)
	}
}

func TestListThreads(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	if err := e.St.SetTimeZone(ctx, "UTC"); err != nil {
		t.Fatal(err)
	}
	// Make the boat thread 3 business days overdue: due Thu 2026-11-26 15:00.
	due := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	if err := e.St.SetThreadStatus(ctx, store.ThreadStatus{ThreadID: e.BoatThread, GroupID: e.Boat.ID,
		Status: store.StatusNeedsReply, AwaitingSince: &due, DueAt: &due}); err != nil {
		t.Fatal(err)
	}
	cs := e.session(t, tokBoat)

	var all ListThreadsOut
	callTool(t, cs, "list_threads", nil, &all)
	if len(all.Threads) != 2 {
		t.Fatalf("boat key: %d threads, want 2: %+v", len(all.Threads), all)
	}
	// Newest activity first: boat thread (26h ago), then shared (48h ago).
	bt, sh := all.Threads[0], all.Threads[1]
	if bt.ThreadID != e.BoatThread || bt.Group != "Boat Project" || bt.Subject != "Hull survey" ||
		bt.Status != "needs_reply" || bt.DueAt == nil || !bt.DueAt.Equal(due) || !bt.Overdue ||
		bt.OverdueBusinessDays != 3 || bt.MessageCount != 1 ||
		!slices.Equal(bt.Participants, []string{"alice@boatyard.com", "me@example.com"}) ||
		!bt.LastMessageAt.Equal(testNow.Add(-26*time.Hour)) {
		t.Errorf("boat thread = %+v", bt)
	}
	if sh.ThreadID != e.SharedThread || sh.Status != "waiting_on_them" || sh.DueAt != nil || sh.Overdue ||
		sh.OverdueBusinessDays != 0 || sh.MessageCount != 2 ||
		!slices.Equal(sh.Participants, []string{"alice@boatyard.com", "me@example.com", "bob@cpa.example"}) {
		t.Errorf("shared thread = %+v", sh)
	}

	ids := func(args map[string]any) []int64 {
		t.Helper()
		var out ListThreadsOut
		if res := callTool(t, cs, "list_threads", args, &out); res.IsError {
			t.Fatalf("list_threads %v: %s", args, resultText(res))
		}
		var ids []int64
		for _, th := range out.Threads {
			ids = append(ids, th.ThreadID)
		}
		return ids
	}
	if got := ids(map[string]any{"status": "needs_reply"}); !slices.Equal(got, []int64{e.BoatThread}) {
		t.Errorf("status=needs_reply: %v", got)
	}
	if got := ids(map[string]any{"group": "boat project", "status": "waiting_on_them"}); !slices.Equal(got, []int64{e.SharedThread}) {
		t.Errorf("group+status: %v", got)
	}
	if got := ids(map[string]any{"since": testNow.Add(-30 * time.Hour).Format(time.RFC3339)}); !slices.Equal(got, []int64{e.BoatThread}) {
		t.Errorf("since: %v", got)
	}
	if got := ids(map[string]any{"since": "2026-11-28"}); len(got) != 2 {
		t.Errorf("since date: %v", got)
	}
	if got := ids(map[string]any{"limit": 1}); !slices.Equal(got, []int64{e.BoatThread}) {
		t.Errorf("limit: %v", got)
	}

	// A group outside the key's scope looks the same as a missing one.
	hidden := callTool(t, cs, "list_threads", map[string]any{"group": "Taxes"}, nil)
	missing := callTool(t, cs, "list_threads", map[string]any{"group": "Nope"}, nil)
	if !hidden.IsError || resultText(hidden) != groupNotFoundText("Taxes", "Boat Project") || resultText(missing) != groupNotFoundText("Nope", "Boat Project") {
		t.Errorf("hidden group: %q, missing group: %q", resultText(hidden), resultText(missing))
	}
	for _, args := range []map[string]any{{"status": "late"}, {"since": "yesterday"}, {"limit": -1}} {
		if res := callTool(t, cs, "list_threads", args, nil); !res.IsError {
			t.Errorf("list_threads %v: want an error", args)
		}
	}
}

func TestDismissedThreadHasNoDueAt(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	// Dismissal keeps the stale due_at in the row; agents must not see it.
	if err := e.St.Dismiss(ctx, e.BoatThread, e.Boat.ID, "admin", "handled by phone"); err != nil {
		t.Fatal(err)
	}
	cs := e.session(t, tokBoat)
	var out ListThreadsOut
	callTool(t, cs, "list_threads", map[string]any{"status": "dismissed"}, &out)
	if len(out.Threads) != 1 {
		t.Fatalf("dismissed threads = %+v", out)
	}
	th := out.Threads[0]
	if th.DueAt != nil || th.Overdue || th.OverdueBusinessDays != 0 || th.DismissNote != "handled by phone" {
		t.Errorf("dismissed thread = %+v", th)
	}
	var groups ListGroupsOut
	callTool(t, cs, "list_groups", nil, &groups)
	if c := groups.Groups[0].Counts; c != (StatusCounts{WaitingOnThem: 1, Dismissed: 1}) {
		t.Errorf("counts after dismissal = %+v", c)
	}
}

func TestGetThread(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	// Add a reply with an attachment to the shared thread.
	if _, err := e.St.UpsertMessage(ctx, store.Message{
		AccountID: e.Account.ID, ThreadID: e.SharedThread, SourceID: "t-shared-m3",
		From: "Alice <alice@boatyard.com>", To: "me@example.com", Subject: "Re: Mooring invoice",
		Date: "Mon, 30 Nov 2026 15:00:00 +0000", Labels: []string{"INBOX", "UNREAD"},
		InternalDate: testNow.Add(-24 * time.Hour), BodyText: "Receipt attached.",
		Attachments: []store.Attachment{{Name: "receipt.pdf", MIMEType: "application/pdf", Size: 1234}},
	}); err != nil {
		t.Fatal(err)
	}

	cs := e.session(t, tokBoat)
	var th GetThreadOut
	if res := callTool(t, cs, "get_thread", map[string]any{"thread_id": e.SharedThread}, &th); res.IsError {
		t.Fatal(resultText(res))
	}
	if th.ThreadID != e.SharedThread || th.Subject != "Mooring invoice" {
		t.Errorf("thread = %+v", th)
	}
	// Only the Boat status: Taxes is outside this key's scope.
	if len(th.Groups) != 1 || th.Groups[0].Group != "Boat Project" || th.Groups[0].Status != "waiting_on_them" {
		t.Errorf("groups = %+v", th.Groups)
	}
	if len(th.Messages) != 3 {
		t.Fatalf("messages = %+v", th.Messages)
	}
	m1, m2, m3 := th.Messages[0], th.Messages[1], th.Messages[2]
	if m1.From != "Alice <alice@boatyard.com>" || m1.Cc != "bob@cpa.example" || m1.FromMe ||
		m1.Text != "Attached is the mooring invoice for the season." || m1.Attachments == nil || len(m1.Attachments) != 0 {
		t.Errorf("message 1 = %+v", m1)
	}
	if !m2.FromMe || m2.Text != "Thanks, paying this week." {
		t.Errorf("message 2 = %+v", m2)
	}
	if !m3.Unread || m3.Date != "Mon, 30 Nov 2026 15:00:00 +0000" || !m3.ReceivedAt.Equal(testNow.Add(-24*time.Hour)) ||
		len(m3.Attachments) != 1 || m3.Attachments[0] != (AttachmentInfo{Name: "receipt.pdf", MIMEType: "application/pdf", Size: 1234}) {
		t.Errorf("message 3 = %+v", m3)
	}

	// With both groups the key sees both statuses.
	var both GetThreadOut
	callTool(t, e.session(t, tokBoth), "get_thread", map[string]any{"thread_id": e.SharedThread}, &both)
	if len(both.Groups) != 2 || both.Groups[1].Group != "Taxes" || both.Groups[1].Status != "done" {
		t.Errorf("both-key groups = %+v", both.Groups)
	}

	// Out of scope and missing threads are indistinguishable.
	hidden := callTool(t, cs, "get_thread", map[string]any{"thread_id": e.TaxThread}, nil)
	missing := callTool(t, cs, "get_thread", map[string]any{"thread_id": 999999}, nil)
	if !hidden.IsError || resultText(hidden) != resultText(missing) {
		t.Errorf("hidden: %q, missing: %q", resultText(hidden), resultText(missing))
	}
}

func TestSearch(t *testing.T) {
	e := newTestEnv(t)
	search := func(tok string, args map[string]any) []SearchHitOut {
		t.Helper()
		var out SearchOut
		if res := callTool(t, e.session(t, tok), "search", args, &out); res.IsError {
			t.Fatalf("search %v: %s", args, resultText(res))
		}
		return out.Hits
	}

	// "invoice" is in both shared-thread messages and the tax thread; the
	// boat key sees only the shared thread.
	hits := search(tokBoat, map[string]any{"text": "invoice"})
	if len(hits) != 2 || hits[0].ThreadID != e.SharedThread || hits[1].ThreadID != e.SharedThread ||
		hits[1].Subject != "Mooring invoice" || !strings.Contains(hits[1].Snippet, "[invoice]") {
		t.Errorf("boat hits = %+v", hits)
	}
	hits = search(tokBoth, map[string]any{"text": "invoice"})
	if len(hits) != 3 || hits[1].ThreadID != e.TaxThread { // newest first
		t.Errorf("both hits = %+v", hits)
	}
	if hits := search(tokBoth, map[string]any{"text": "invoice", "group": "Taxes"}); len(hits) != 3 {
		// The shared thread is in Taxes too.
		t.Errorf("Taxes hits = %+v", hits)
	}
	if hits := search(tokBoth, map[string]any{"text": "invoice", "limit": 1}); len(hits) != 1 {
		t.Errorf("limit 1 hits = %+v", hits)
	}
	if hits := search(tokBoat, map[string]any{"text": "keel"}); len(hits) != 1 || hits[0].ThreadID != e.BoatThread {
		t.Errorf("keel hits = %+v", hits)
	}
	if hits := search(tokBoat, map[string]any{"text": "zeppelin"}); hits == nil || len(hits) != 0 {
		t.Errorf("no-match hits = %#v", hits)
	}
	if hits := search(tokNone, map[string]any{"text": "invoice"}); len(hits) != 0 {
		t.Errorf("no-group key hits = %+v", hits)
	}

	cs := e.session(t, tokBoat)
	hidden := callTool(t, cs, "search", map[string]any{"text": "invoice", "group": "Taxes"}, nil)
	missing := callTool(t, cs, "search", map[string]any{"text": "invoice", "group": "Nope"}, nil)
	if !hidden.IsError || resultText(hidden) != groupNotFoundText("Taxes", "Boat Project") || resultText(missing) != groupNotFoundText("Nope", "Boat Project") {
		t.Errorf("hidden: %q, missing: %q", resultText(hidden), resultText(missing))
	}
	if res := callTool(t, cs, "search", map[string]any{"text": "  "}, nil); !res.IsError || !strings.Contains(resultText(res), "text is required") {
		t.Errorf("empty text: %q", resultText(res))
	}
	if res := callTool(t, cs, "search", map[string]any{"text": `"unclosed`}, nil); !res.IsError ||
		!strings.Contains(resultText(res), "invalid search text") {
		t.Errorf("bad query text should be a bad-argument error, got %q", resultText(res))
	}
}

func TestReadToolsREST(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t)

	code, body := rest(t, srv, http.MethodGet, "/api/groups", tokBoat, nil)
	var groups ListGroupsOut
	if code != http.StatusOK || json.Unmarshal(body, &groups) != nil || len(groups.Groups) != 1 || groups.Groups[0].Name != "Boat Project" {
		t.Errorf("GET /api/groups: %d %s", code, body)
	}

	code, body = rest(t, srv, http.MethodGet, "/api/threads?status=needs_reply&group=Boat%20Project", tokBoat, nil)
	var threads ListThreadsOut
	if code != http.StatusOK || json.Unmarshal(body, &threads) != nil || len(threads.Threads) != 1 ||
		threads.Threads[0].ThreadID != e.BoatThread || threads.Threads[0].DueAt == nil {
		t.Errorf("GET /api/threads: %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/threads?status=late", tokBoat, nil); code != http.StatusBadRequest {
		t.Errorf("bad status: %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/threads?group=Taxes", tokBoat, nil); code != http.StatusNotFound ||
		!strings.Contains(string(body), "it can see: Boat Project") {
		t.Errorf("hidden group: %d %s", code, body)
	}

	code, body = rest(t, srv, http.MethodGet, "/api/threads/"+strconv.FormatInt(e.BoatThread, 10), tokBoat, nil)
	var th GetThreadOut
	if code != http.StatusOK || json.Unmarshal(body, &th) != nil || len(th.Messages) != 1 || th.Messages[0].Subject != "Hull survey" ||
		!strings.Contains(string(body), `"attachments":[]`) {
		t.Errorf("GET /api/threads/{id}: %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/threads/"+strconv.FormatInt(e.TaxThread, 10), tokBoat, nil); code != http.StatusNotFound {
		t.Errorf("hidden thread: %d %s", code, body)
	}

	code, body = rest(t, srv, http.MethodGet, "/api/search?text="+url.QueryEscape("mooring invoice"), tokBoat, nil)
	var hits SearchOut
	if code != http.StatusOK || json.Unmarshal(body, &hits) != nil || len(hits.Hits) != 2 || hits.Hits[0].ThreadID != e.SharedThread {
		t.Errorf("GET /api/search: %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/search", tokBoat, nil); code != http.StatusBadRequest {
		t.Errorf("search without text: %d %s", code, body)
	}

	// Every call is audited, under its REST route.
	log := e.auditLog(t)
	if len(log) != 8 || log[0].Action != "GET /api/groups" || log[4].Action != "GET /api/threads/{thread_id}" {
		var actions []string
		for _, l := range log {
			actions = append(actions, l.Action)
		}
		t.Errorf("audit actions = %v", actions)
	}
}

// TestGroupNotFoundNamesVisibleGroups covers #0044: a group the key can't see
// gets an error naming the key's own groups (none, for a key with no groups),
// so the agent tells the user instead of answering about another group.
func TestGroupNotFoundNamesVisibleGroups(t *testing.T) {
	e := newTestEnv(t)
	none := e.session(t, tokNone)
	res := callTool(t, none, "list_threads", map[string]any{"group": "Small Sharp Tools"}, nil)
	if want := groupNotFoundText("Small Sharp Tools"); !res.IsError || resultText(res) != want {
		t.Fatalf("no-group key: %q, want %q", resultText(res), want)
	}
	if !strings.Contains(resultText(res), "it can see no groups") || !strings.Contains(resultText(res), "Agent keys page") {
		t.Errorf("message lacks guidance: %q", resultText(res))
	}
	// The descriptions warn that other groups may exist outside the key.
	tools, err := e.session(t, tokBoat).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "list_groups", "list_threads", "search", "overdue":
			if !strings.Contains(tool.Description, "never answer with another group's mail") {
				t.Errorf("%s description lacks the scope note: %q", tool.Name, tool.Description)
			}
		}
	}
}
