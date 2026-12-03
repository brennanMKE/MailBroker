package agentapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (e *testEnv) status(t *testing.T, thread, group int64) store.ThreadStatus {
	t.Helper()
	ts, err := e.St.GetThreadStatus(context.Background(), thread, group)
	if err != nil {
		t.Fatalf("GetThreadStatus(%d, %d): %v", thread, group, err)
	}
	return ts
}

func TestMarkNoReplyNeededMCP(t *testing.T) {
	e := newTestEnv(t)
	cs := e.session(t, tokBoat)

	var out MarkNoReplyNeededOut
	res := callTool(t, cs, "mark_no_reply_needed",
		map[string]any{"thread_id": e.BoatThread, "note": "  handled by phone  "}, &out)
	if res.IsError {
		t.Fatalf("mark_no_reply_needed: %s", resultText(res))
	}
	actor := fmt.Sprintf("key:%d", e.KeyIDs[tokBoat])
	if out.ThreadID != e.BoatThread || len(out.Groups) != 1 {
		t.Fatalf("out = %+v", out)
	}
	g := out.Groups[0]
	if g.GroupID != e.Boat.ID || g.Group != "Boat Project" || g.Status != store.StatusDismissed ||
		g.DismissedBy != actor || g.Note != "handled by phone" || g.DismissedAt == nil {
		t.Errorf("group out = %+v", g)
	}

	ts := e.status(t, e.BoatThread, e.Boat.ID)
	if ts.Status != store.StatusDismissed || ts.DismissedBy != actor || ts.DismissNote != "handled by phone" || ts.DismissedAt == nil {
		t.Errorf("stored status = %+v", ts)
	}

	// Audited with the key, tool name and arguments.
	log := e.auditLog(t)
	last := log[len(log)-1]
	if last.Action != "mark_no_reply_needed" || last.Outcome != "ok" || last.KeyID == nil ||
		*last.KeyID != e.KeyIDs[tokBoat] || last.ActorKind != store.ActorAgent {
		t.Errorf("audit row = %+v", last)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(last.Args), &args); err != nil || args["thread_id"] != float64(e.BoatThread) ||
		!strings.Contains(fmt.Sprint(args["note"]), "handled by phone") {
		t.Errorf("audit args = %s (%v)", last.Args, err)
	}
}

func TestMarkNoReplyNeededOutOfScope(t *testing.T) {
	e := newTestEnv(t)
	boat := e.session(t, tokBoat)
	none := e.session(t, tokNone)

	before := e.status(t, e.TaxThread, e.Tax.ID)
	missing := callTool(t, boat, "mark_no_reply_needed", map[string]any{"thread_id": 99999}, nil)
	cases := []struct {
		name string
		cs   *mcp.ClientSession
		args map[string]any
	}{
		{"other group's thread", boat, map[string]any{"thread_id": e.TaxThread}},
		{"shared thread, other group by name", boat, map[string]any{"thread_id": e.SharedThread, "group": "Taxes"}},
		{"shared thread, other group by ID", boat, map[string]any{"thread_id": e.SharedThread, "group": fmt.Sprint(e.Tax.ID)}},
		{"key with no groups", none, map[string]any{"thread_id": e.BoatThread}},
	}
	for _, tc := range cases {
		res := callTool(t, tc.cs, "mark_no_reply_needed", tc.args, nil)
		want := resultText(missing)
		if g, ok := tc.args["group"].(string); ok {
			want = groupNotFoundText(g, "Boat Project")
		}
		if !res.IsError || resultText(missing) != "not found" || resultText(res) != want {
			t.Errorf("%s: IsError=%v %q (missing thread: %q)", tc.name, res.IsError, resultText(res), resultText(missing))
		}
	}

	// Nothing was dismissed.
	if after := e.status(t, e.TaxThread, e.Tax.ID); after.Status != before.Status || after.DismissedBy != "" {
		t.Errorf("tax thread changed: %+v", after)
	}
	for _, g := range []int64{e.Boat.ID, e.Tax.ID} {
		if ts := e.status(t, e.SharedThread, g); ts.Status == store.StatusDismissed || ts.DismissedBy != "" {
			t.Errorf("shared thread dismissed in group %d: %+v", g, ts)
		}
	}
	if ts := e.status(t, e.BoatThread, e.Boat.ID); ts.Status == store.StatusDismissed {
		t.Errorf("boat thread dismissed by key with no groups: %+v", ts)
	}

	// Refusals are audited as not_found.
	notFound := 0
	for _, a := range e.auditLog(t) {
		if a.Action == "mark_no_reply_needed" && a.Outcome == "not_found" {
			notFound++
		}
	}
	if notFound != len(cases)+1 {
		t.Errorf("not_found audit rows = %d, want %d", notFound, len(cases)+1)
	}
}

func TestMarkNoReplyNeededGroups(t *testing.T) {
	e := newTestEnv(t)
	both := e.session(t, tokBoth)
	actor := fmt.Sprintf("key:%d", e.KeyIDs[tokBoth])

	// Limited to one group.
	var out MarkNoReplyNeededOut
	if res := callTool(t, both, "mark_no_reply_needed",
		map[string]any{"thread_id": e.SharedThread, "group": "boat project"}, &out); res.IsError {
		t.Fatalf("with group: %s", resultText(res))
	}
	if len(out.Groups) != 1 || out.Groups[0].GroupID != e.Boat.ID {
		t.Errorf("with group: out = %+v", out)
	}
	if ts := e.status(t, e.SharedThread, e.Tax.ID); ts.Status == store.StatusDismissed {
		t.Errorf("Taxes dismissed when only Boat was asked: %+v", ts)
	}

	// No group: every visible group the thread is in.
	out = MarkNoReplyNeededOut{}
	if res := callTool(t, both, "mark_no_reply_needed", map[string]any{"thread_id": e.SharedThread}, &out); res.IsError {
		t.Fatalf("all groups: %s", resultText(res))
	}
	var got []int64
	for _, g := range out.Groups {
		got = append(got, g.GroupID)
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	if fmt.Sprint(got) != fmt.Sprint([]int64{e.Boat.ID, e.Tax.ID}) {
		t.Errorf("groups = %v, want Boat and Taxes", got)
	}
	for _, g := range []int64{e.Boat.ID, e.Tax.ID} {
		if ts := e.status(t, e.SharedThread, g); ts.Status != store.StatusDismissed || ts.DismissedBy != actor {
			t.Errorf("group %d: %+v", g, ts)
		}
	}

	// A visible group the thread isn't in looks like a missing thread.
	if res := callTool(t, both, "mark_no_reply_needed",
		map[string]any{"thread_id": e.BoatThread, "group": "Taxes"}, nil); !res.IsError || resultText(res) != "not found" {
		t.Errorf("thread not in group: IsError=%v %q", res.IsError, resultText(res))
	}
	// An unknown group too.
	if res := callTool(t, both, "mark_no_reply_needed",
		map[string]any{"thread_id": e.BoatThread, "group": "Nope"}, nil); !res.IsError || resultText(res) != groupNotFoundText("Nope", "Boat Project", "Taxes") {
		t.Errorf("unknown group: IsError=%v %q", res.IsError, resultText(res))
	}
	// A note that is too long is a bad request.
	if res := callTool(t, both, "mark_no_reply_needed",
		map[string]any{"thread_id": e.BoatThread, "note": strings.Repeat("x", maxDismissNote+1)}, nil); !res.IsError ||
		!strings.Contains(resultText(res), "note") {
		t.Errorf("long note: IsError=%v %q", res.IsError, resultText(res))
	}
	if ts := e.status(t, e.BoatThread, e.Boat.ID); ts.Status == store.StatusDismissed {
		t.Errorf("boat thread dismissed by a failed call: %+v", ts)
	}
}

// The dismissal recomputes status first (via sync.DismissThread), and the web
// UI's undo (sync.UndoDismissal) restores the computed status.
func TestMarkNoReplyNeededRecomputesAndUndo(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	// Make the stored status stale: no awaiting_since.
	if err := e.St.SetThreadStatus(ctx, store.ThreadStatus{ThreadID: e.BoatThread, GroupID: e.Boat.ID, Status: store.StatusDone}); err != nil {
		t.Fatal(err)
	}
	cs := e.session(t, tokBoat)
	if res := callTool(t, cs, "mark_no_reply_needed", map[string]any{"thread_id": e.BoatThread}, nil); res.IsError {
		t.Fatalf("mark_no_reply_needed: %s", resultText(res))
	}
	ts := e.status(t, e.BoatThread, e.Boat.ID)
	wantAwaiting := testNow.Add(-26 * time.Hour)
	if ts.Status != store.StatusDismissed || ts.AwaitingSince == nil || !ts.AwaitingSince.Equal(wantAwaiting) {
		t.Errorf("after dismiss (recomputed awaiting_since %v): %+v", wantAwaiting, ts)
	}

	if err := mbsync.UndoDismissal(ctx, e.St, e.BoatThread, e.Boat.ID); err != nil {
		t.Fatalf("UndoDismissal: %v", err)
	}
	ts = e.status(t, e.BoatThread, e.Boat.ID)
	if ts.Status != store.StatusNeedsReply || ts.DismissedBy != "" || ts.DismissedAt != nil || ts.DismissNote != "" {
		t.Errorf("after undo: %+v", ts)
	}
}

func TestMarkNoReplyNeededREST(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t)
	path := func(id int64) string { return fmt.Sprintf("/api/threads/%d/no-reply-needed", id) }

	code, body := rest(t, srv, http.MethodPost, path(e.TaxThread), tokTax, map[string]any{"note": "paid"})
	if code != http.StatusOK {
		t.Fatalf("POST: %d %s", code, body)
	}
	var out MarkNoReplyNeededOut
	if err := json.Unmarshal(body, &out); err != nil || out.ThreadID != e.TaxThread || len(out.Groups) != 1 ||
		out.Groups[0].Status != store.StatusDismissed || out.Groups[0].Note != "paid" {
		t.Errorf("POST body = %s (%v)", body, err)
	}
	if ts := e.status(t, e.TaxThread, e.Tax.ID); ts.Status != store.StatusDismissed ||
		ts.DismissedBy != fmt.Sprintf("key:%d", e.KeyIDs[tokTax]) {
		t.Errorf("stored = %+v", ts)
	}
	last := e.auditLog(t)[len(e.auditLog(t))-1]
	if last.Action != "POST /api/threads/{thread_id}/no-reply-needed" || last.Outcome != "ok" {
		t.Errorf("audit row = %+v", last)
	}

	// Out of scope and missing threads are the same 404.
	hiddenCode, hidden := rest(t, srv, http.MethodPost, path(e.BoatThread), tokTax, nil)
	missingCode, missing := rest(t, srv, http.MethodPost, path(99999), tokTax, nil)
	if hiddenCode != http.StatusNotFound || missingCode != http.StatusNotFound || string(hidden) != string(missing) {
		t.Errorf("hidden: %d %s; missing: %d %s", hiddenCode, hidden, missingCode, missing)
	}
	if ts := e.status(t, e.BoatThread, e.Boat.ID); ts.Status == store.StatusDismissed {
		t.Errorf("boat thread dismissed by tax key: %+v", ts)
	}

	// Bad input, wrong method, no key.
	if code, body := rest(t, srv, http.MethodPost, path(0), tokTax, nil); code != http.StatusBadRequest {
		t.Errorf("thread 0: %d %s", code, body)
	}
	if code, _ := rest(t, srv, http.MethodGet, path(e.TaxThread), tokTax, nil); code == http.StatusOK {
		t.Errorf("GET should not be allowed: %d", code)
	}
	if code, _ := rest(t, srv, http.MethodPost, path(e.TaxThread), "", nil); code != http.StatusUnauthorized {
		t.Errorf("no key: %d", code)
	}
}

// Agents get exactly one write, and nothing that undoes, deletes or changes
// anything else. (The exact full tool list is asserted once 0018 and 0019 land.)
func TestOnlyWriteToolIsMarkNoReplyNeeded(t *testing.T) {
	e := newTestEnv(t)
	reg := newRegistry(nil)
	var writes []string
	for _, tool := range reg.tools {
		lower := strings.ToLower(tool.name)
		for _, bad := range []string{"undo", "delete", "send", "create", "update", "remove"} {
			if strings.Contains(lower, bad) {
				t.Errorf("tool %q contains %q", tool.name, bad)
			}
		}
		if tool.rest != "" && !strings.HasPrefix(tool.rest, "GET ") && tool.name != "mark_no_reply_needed" {
			t.Errorf("tool %q has a non-GET route %q", tool.name, tool.rest)
		}
	}

	// Write is exposed as the MCP read-only hint; check what agents see.
	cs := e.session(t, tokBoat)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(reg.tools) {
		t.Errorf("MCP lists %d tools, registry has %d", len(res.Tools), len(reg.tools))
	}
	for _, tool := range res.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			writes = append(writes, tool.Name)
		}
	}
	if fmt.Sprint(writes) != "[mark_no_reply_needed]" {
		t.Errorf("write tools = %v, want exactly [mark_no_reply_needed]", writes)
	}
}
