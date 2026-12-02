package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Probe tools exercise the plumbing without depending on 0018–0020's tools.

type probeThreadIn struct {
	ThreadID int64 `json:"thread_id"`
}

type probeThreadOut struct {
	Subject  string  `json:"subject"`
	GroupIDs []int64 `json:"group_ids"`
}

type probeGroupsOut struct {
	Groups []string `json:"groups"`
}

type probeSearchIn struct {
	Text   string   `json:"text"`
	Group  string   `json:"group,omitempty"`
	Limit  int      `json:"limit,omitempty"`
	Unread bool     `json:"unread,omitempty"`
	Tags   []string `json:"tags,omitempty"`
}

type probeSearchOut struct {
	Subjects []string      `json:"subjects"`
	Echo     probeSearchIn `json:"echo"`
}

func probeTools(r *Registry) {
	Register(r, Tool[struct{}, probeGroupsOut]{
		Name: "probe_groups", REST: "GET /api/probe/groups",
		Handler: func(ctx context.Context, c *Call, _ struct{}) (probeGroupsOut, error) {
			gs, err := c.Groups(ctx)
			out := probeGroupsOut{Groups: []string{}}
			for _, g := range gs {
				out.Groups = append(out.Groups, g.Name)
			}
			return out, err
		},
	})
	Register(r, Tool[probeThreadIn, probeThreadOut]{
		Name: "probe_thread", REST: "GET /api/probe/threads/{thread_id}",
		Handler: func(ctx context.Context, c *Call, in probeThreadIn) (probeThreadOut, error) {
			th, groups, err := c.Thread(ctx, in.ThreadID)
			return probeThreadOut{Subject: th.Subject, GroupIDs: groups}, err
		},
	})
	Register(r, Tool[probeSearchIn, probeSearchOut]{
		Name: "probe_search", REST: "GET /api/probe/search",
		Handler: func(ctx context.Context, c *Call, in probeSearchIn) (probeSearchOut, error) {
			if in.Text == "" {
				return probeSearchOut{}, BadRequest("text is required")
			}
			scope := c.Scope()
			if in.Group != "" {
				g, err := c.Group(ctx, in.Group)
				if err != nil {
					return probeSearchOut{}, err
				}
				scope.GroupIDs = []int64{g.ID}
			}
			hits, err := c.Store.Search(ctx, in.Text, scope, 0)
			out := probeSearchOut{Subjects: []string{}, Echo: in}
			for _, h := range hits {
				out.Subjects = append(out.Subjects, h.Subject)
			}
			return out, err
		},
	})
}

var withProbes = withToolGroups(probeTools)

func TestUnknownKeyRejected(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t, withProbes)
	for _, tok := range []string{"", "not-a-key", "mb_", "mb_unknown_0000000000000000000000000000000000000000"} {
		for _, path := range []string{"/api/probe/groups", "/mcp"} {
			method := http.MethodGet
			if path == "/mcp" {
				method = http.MethodPost
			}
			if code, body := rest(t, srv, method, path, tok, nil); code != http.StatusUnauthorized {
				t.Errorf("%s %s with %q: %d %s, want 401", method, path, tok, code, body)
			}
		}
	}
	// The wrong scheme is not accepted either.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/probe/groups", nil)
	req.Header.Set("Authorization", "Basic "+tokBoat)
	if resp, err := srv.Client().Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Basic scheme: %v %v, want 401", resp.StatusCode, err)
	}
	if _, err := NewKeyServer(context.Background(), e.St, "mb_nope"); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("NewKeyServer(unknown) = %v, want ErrUnknownKey", err)
	}
	log := e.auditLog(t)
	if len(log) == 0 || log[0].Outcome != "denied: unknown agent key" || log[0].KeyID != nil {
		t.Errorf("denial audit = %+v", log)
	}
}

func TestRevokedKeyRejected(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t, withProbes)
	if code, body := rest(t, srv, http.MethodGet, "/api/probe/groups", tokRevoked, nil); code != http.StatusUnauthorized {
		t.Errorf("REST with revoked key: %d %s, want 401", code, body)
	}
	if code, _ := rest(t, srv, http.MethodPost, "/mcp", tokRevoked, map[string]any{}); code != http.StatusUnauthorized {
		t.Errorf("/mcp with revoked key: %d, want 401", code)
	}
	if _, err := NewKeyServer(context.Background(), e.St, tokRevoked); !errors.Is(err, ErrRevokedKey) {
		t.Errorf("NewKeyServer(revoked) = %v, want ErrRevokedKey", err)
	}
	log := e.auditLog(t)
	if len(log) == 0 || log[0].KeyID == nil || *log[0].KeyID != e.KeyIDs[tokRevoked] ||
		log[0].Outcome != "denied: agent key revoked" || log[0].Action != "GET /api/probe/groups" {
		t.Errorf("revoked audit = %+v", log)
	}
	k, _ := e.St.GetAgentKey(context.Background(), e.KeyIDs[tokRevoked])
	if k.LastUsed != nil {
		t.Errorf("revoked key last_used was updated: %v", k.LastUsed)
	}

	// A key revoked during a stdio session stops working on the next call.
	cs := e.session(t, tokBoat, withProbes)
	if res := callTool(t, cs, "probe_groups", nil, nil); res.IsError {
		t.Fatalf("before revoke: %s", resultText(res))
	}
	if err := e.St.RevokeAgentKey(context.Background(), e.KeyIDs[tokBoat]); err != nil {
		t.Fatal(err)
	}
	if res := callTool(t, cs, "probe_groups", nil, nil); !res.IsError || !strings.Contains(resultText(res), "revoked") {
		t.Errorf("after revoke: IsError=%v %q", res.IsError, resultText(res))
	}
}

func TestScopingHidesOtherGroups(t *testing.T) {
	e := newTestEnv(t)
	cs := e.session(t, tokBoat, withProbes)

	var groups probeGroupsOut
	callTool(t, cs, "probe_groups", nil, &groups)
	if !slices.Equal(groups.Groups, []string{"Boat Project"}) {
		t.Errorf("boat key groups = %v", groups.Groups)
	}

	// A thread only in Taxes looks exactly like a thread that doesn't exist.
	hidden := callTool(t, cs, "probe_thread", map[string]any{"thread_id": e.TaxThread}, nil)
	missing := callTool(t, cs, "probe_thread", map[string]any{"thread_id": 999999}, nil)
	if !hidden.IsError || resultText(hidden) != "not found" || resultText(missing) != resultText(hidden) {
		t.Errorf("hidden thread: %v %q; missing: %q", hidden.IsError, resultText(hidden), resultText(missing))
	}
	// A shared thread is visible, but only through the key's own group.
	var shared probeThreadOut
	callTool(t, cs, "probe_thread", map[string]any{"thread_id": e.SharedThread}, &shared)
	if shared.Subject != "Mooring invoice" || !slices.Equal(shared.GroupIDs, []int64{e.Boat.ID}) {
		t.Errorf("shared thread = %+v", shared)
	}

	// Groups outside the scope can't be named, by name or by ID.
	for _, ref := range []string{"Taxes", "taxes", strconv.FormatInt(e.Tax.ID, 10), "Nope"} {
		res := callTool(t, cs, "probe_search", map[string]any{"text": "invoice", "group": ref}, nil)
		if !res.IsError || resultText(res) != "not found" {
			t.Errorf("group %q: IsError=%v %q", ref, res.IsError, resultText(res))
		}
	}
	var found probeSearchOut
	callTool(t, cs, "probe_search", map[string]any{"text": "invoice", "group": "boat project"}, &found)
	if !slices.Equal(found.Subjects, []string{"Re: Mooring invoice", "Mooring invoice"}) {
		t.Errorf("boat search = %v", found.Subjects)
	}
	// "estimate" is only in the Taxes thread.
	callTool(t, cs, "probe_search", map[string]any{"text": "estimate"}, &found)
	if len(found.Subjects) != 0 {
		t.Errorf("boat key found Taxes mail: %v", found.Subjects)
	}

	// A key with no groups sees nothing at all.
	none := e.session(t, tokNone, withProbes)
	callTool(t, none, "probe_groups", nil, &groups)
	callTool(t, none, "probe_search", map[string]any{"text": "invoice"}, &found)
	if len(groups.Groups) != 0 || len(found.Subjects) != 0 {
		t.Errorf("no-group key saw %v / %v", groups.Groups, found.Subjects)
	}
	if res := callTool(t, none, "probe_thread", map[string]any{"thread_id": e.SharedThread}, nil); !res.IsError {
		t.Error("no-group key saw the shared thread")
	}

	// Same over REST.
	srv := e.httpServer(t, withProbes)
	path := "/api/probe/threads/" + strconv.FormatInt(e.TaxThread, 10)
	if code, body := rest(t, srv, http.MethodGet, path, tokBoat, nil); code != http.StatusNotFound ||
		strings.Contains(string(body), "Quarterly") {
		t.Errorf("REST hidden thread: %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, path, tokTax, nil); code != http.StatusOK ||
		!strings.Contains(string(body), "Quarterly estimate") {
		t.Errorf("REST own thread: %d %s", code, body)
	}
	code, body := rest(t, srv, http.MethodGet, "/api/probe/groups", tokBoth, nil)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`["Boat Project","Taxes"]`)) {
		t.Errorf("REST both-key groups: %d %s", code, body)
	}
}

func TestAuditRowWritten(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	cs := e.session(t, tokBoat, withProbes)
	callTool(t, cs, "probe_search", map[string]any{"text": "keel"}, nil)
	callTool(t, cs, "probe_thread", map[string]any{"thread_id": e.TaxThread}, nil)
	callTool(t, cs, "probe_search", map[string]any{"text": ""}, nil)

	srv := e.httpServer(t, withProbes)
	rest(t, srv, http.MethodGet, "/api/probe/search?text=hull&limit=3", tokTax, nil)

	log := e.auditLog(t)
	if len(log) != 4 {
		t.Fatalf("audit has %d rows, want 4: %+v", len(log), log)
	}
	boat := e.KeyIDs[tokBoat]
	want := []struct {
		key           int64
		name, action  string
		args, outcome string
	}{
		{boat, "boat-agent", "probe_search", `{"text":"keel"}`, "ok"},
		{boat, "boat-agent", "probe_thread", `{"thread_id":` + strconv.FormatInt(e.TaxThread, 10) + `}`, "not_found"},
		{boat, "boat-agent", "probe_search", `{"text":""}`, "bad_request: text is required"},
		{e.KeyIDs[tokTax], "tax-agent", "GET /api/probe/search", `{"text":"hull","limit":3}`, "ok"},
	}
	for i, w := range want {
		got := log[i]
		if got.KeyID == nil || *got.KeyID != w.key || got.ActorName != w.name || got.ActorKind != "agent" ||
			got.Action != w.action || got.Args != w.args || got.Outcome != w.outcome || !got.At.Equal(testNow) {
			t.Errorf("audit[%d] = %+v (key %v), want %+v", i, got, deref(got.KeyID), w)
		}
	}

	// Each authenticated call records last_used.
	k, _ := e.St.GetAgentKey(ctx, e.KeyIDs[tokTax])
	if k.LastUsed == nil || !k.LastUsed.Equal(testNow) {
		t.Errorf("tax key last_used = %v", k.LastUsed)
	}
	if k, _ := e.St.GetAgentKey(ctx, e.KeyIDs[tokNone]); k.LastUsed != nil {
		t.Errorf("unused key last_used = %v", k.LastUsed)
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestMCPOverHTTP(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t, withProbes)
	cs, bt := httpSession(t, srv, tokBoat)
	var groups probeGroupsOut
	callTool(t, cs, "probe_groups", nil, &groups)
	if !slices.Equal(groups.Groups, []string{"Boat Project"}) {
		t.Errorf("groups over HTTP = %v", groups.Groups)
	}
	if res := callTool(t, cs, "probe_thread", map[string]any{"thread_id": e.TaxThread}, nil); !res.IsError {
		t.Error("hidden thread visible over HTTP")
	}
	log := e.auditLog(t)
	if len(log) != 2 || log[0].Action != "probe_groups" || *log[0].KeyID != e.KeyIDs[tokBoat] {
		t.Errorf("audit over HTTP = %+v", log)
	}

	// Another key can't use this key's session.
	if bt.sessionID == "" {
		t.Fatal("no Mcp-Session-Id seen")
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 99, "method": "tools/call",
		"params": map[string]any{"name": "probe_groups", "arguments": map[string]any{}}})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tokTax)
	req.Header.Set("Mcp-Session-Id", bt.sessionID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("session reuse by another key: %d, want 403", resp.StatusCode)
	}
}

func TestHostGuard(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t, withProbes)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/probe/groups", nil)
	req.Host = "evil.example:80"
	req.Header.Set("Authorization", "Bearer "+tokBoat)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host: %d, want 403", resp.StatusCode)
	}
	req.Host = "localhost"
	if resp, _ := srv.Client().Do(req); resp.StatusCode != http.StatusOK {
		t.Errorf("localhost Host: %d, want 200", resp.StatusCode)
	}
	if code, _ := rest(t, srv, http.MethodGet, "/api/nope", tokBoat, nil); code != http.StatusNotFound {
		t.Errorf("unknown route: %d, want 404", code)
	}
}

func TestRESTDecoding(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t, withProbes)
	code, body := rest(t, srv, http.MethodGet, "/api/probe/search?text=invoice&limit=5&unread=true&tags=a,b&tags=c", tokBoth, nil)
	var out probeSearchOut
	json.Unmarshal(body, &out)
	if code != http.StatusOK || out.Echo.Limit != 5 || !out.Echo.Unread || !slices.Equal(out.Echo.Tags, []string{"a", "b", "c"}) {
		t.Errorf("decoded %d %s", code, body)
	}
	if code, body := rest(t, srv, http.MethodGet, "/api/probe/search?text=x&limit=lots", tokBoth, nil); code != http.StatusBadRequest ||
		!strings.Contains(string(body), "limit") {
		t.Errorf("bad int: %d %s", code, body)
	}
	if code, _ := rest(t, srv, http.MethodGet, "/api/probe/threads/abc", tokBoth, nil); code != http.StatusBadRequest {
		t.Errorf("bad path value: %d", code)
	}
}

func TestEmptyHandlerAndKeyFromEnv(t *testing.T) {
	e := newTestEnv(t)
	// With no tool groups, /mcp still initializes a session.
	srv := e.httpServer(t)
	cs, _ := httpSession(t, srv, tokBoat)
	if cs.InitializeResult().ServerInfo.Name != "mailbroker" {
		t.Errorf("server info = %+v", cs.InitializeResult().ServerInfo)
	}

	t.Setenv(EnvKey, "")
	if _, err := KeyFromEnv(); err == nil || !strings.Contains(err.Error(), EnvKey) {
		t.Errorf("KeyFromEnv unset = %v", err)
	}
	t.Setenv(EnvKey, " "+tokBoat+"\n")
	if k, err := KeyFromEnv(); err != nil || k != tokBoat {
		t.Errorf("KeyFromEnv = %q, %v", k, err)
	}
}

func TestPrincipalScope(t *testing.T) {
	if sc := (Principal{}).Scope(); sc.All || len(sc.GroupIDs) != 0 {
		t.Errorf("empty principal scope = %+v, want match-nothing", sc)
	}
	p := Principal{KeyID: 7, GroupIDs: []int64{3, 5}}
	sc := ScopeFor(p)
	sc.GroupIDs[0] = 99
	if p.GroupIDs[0] != 3 || sc.All || !p.CanSee(5) || p.CanSee(4) || p.Actor() != "key:7" {
		t.Errorf("principal = %+v scope = %+v", p, sc)
	}
	ctx := WithPrincipal(context.Background(), p)
	if got, ok := PrincipalFrom(ctx); !ok || got.KeyID != 7 {
		t.Errorf("PrincipalFrom = %+v %v", got, ok)
	}
}
