package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/agentapi"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// postForm sends a form-encoded POST with the remembered CSRF token.
func (e *testEnv) group(name string) store.Group {
	e.t.Helper()
	g, err := e.store.CreateGroup(context.Background(), store.Group{Name: name, StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	if err != nil {
		e.t.Fatal(err)
	}
	return g
}

var newTokenRe = regexp.MustCompile(`value="(mb_[A-Za-z0-9_-]+)" data-new-token`)

// createKey creates a key through the page and returns the shown token.
func (b *browser) createKey(name string, groups ...int64) (string, resp) {
	b.e.t.Helper()
	wantStatus(b.e.t, "keys page", b.get("/admin/keys"), http.StatusOK)
	form := url.Values{"name": {name}}
	for _, g := range groups {
		form.Add("group", strconv.FormatInt(g, 10))
	}
	post := b.postForm("/admin/keys", form)
	wantStatus(b.e.t, "create key", post, http.StatusSeeOther)
	loc := post.header.Get("Location")
	if !strings.HasPrefix(loc, "/admin/keys?created=") {
		b.e.t.Fatalf("create key redirects to %q", loc)
	}
	b.createdURL = loc
	r := b.get(loc)
	wantStatus(b.e.t, "created key page", r, http.StatusOK)
	if r.header.Get("Cache-Control") != "no-store" {
		b.e.t.Error("the created-key page may be cached")
	}
	m := newTokenRe.FindSubmatch(r.body)
	if m == nil {
		b.e.t.Fatalf("create key: no token on the page:\n%s", r.body)
	}
	return string(m[1]), r
}

func (e *testEnv) onlyKey() store.AgentKey {
	e.t.Helper()
	keys, err := e.store.ListAgentKeys(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if len(keys) != 1 {
		e.t.Fatalf("%d keys, want 1", len(keys))
	}
	return keys[0]
}

func TestCreateKeyShowsTokenOnceAndStoresHash(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	boat := e.group("Boat Project")
	e.group("Taxes")

	token, r := b.createKey("Claude laptop", boat.ID, 999)
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "mb_"))
	if err != nil || len(raw) != 32 {
		t.Fatalf("token %q: %d random bytes (err %v), want 32", token, len(raw), err)
	}

	k := e.onlyKey()
	if k.Name != "Claude laptop" || !bytes.Equal(k.Hash, store.HashToken(token)) {
		t.Errorf("stored key %q hash %x, want SHA-256 of the token", k.Name, k.Hash)
	}
	if !slices.Equal(k.GroupIDs, []int64{boat.ID}) {
		t.Errorf("groups = %v, want only %d (unknown 999 dropped)", k.GroupIDs, boat.ID)
	}

	body := html.UnescapeString(string(r.body))
	for _, want := range []string{
		"claude mcp add --transport http mailbroker http://localhost:8786/mcp \\\n  --header \"Authorization: Bearer " + token + `"`,
		"claude mcp add mailbroker --env MAILBROKER_KEY=" + token + " -- \\\n  \"$HOME/Library/Application Support/MailBroker/bin/mailbroker\" mcp -port 8786",
		"codex mcp add mailbroker --env MAILBROKER_KEY=" + token + " -- \\\n  \"$HOME/Library/Application Support/MailBroker/bin/mailbroker\" mcp -port 8786",
		"[mcp_servers.mailbroker]\nurl = \"http://localhost:8786/mcp\"\nhttp_headers = { \"Authorization\" = \"Bearer " + token + "\" }",
		`"type": "remote",`,
		`"url": "http://localhost:8786/mcp",`,
		`"Authorization": "Bearer ` + token + `"`,
		`"type": "local",`,
		`/Library/Application Support/MailBroker/bin/mailbroker", "mcp", "-port", "8786"]`,
		`"MAILBROKER_KEY": "` + token + `"`,
		"Groups: Boat Project",
		// The sandbox rule names both ports, and the scheduled prompt.
		"<code>localhost:8786</code>", "<code>localhost:8787</code>",
		"~/Library/Application Support/MailBroker/",
		"reconnecting at http://localhost:8787/admin/accounts",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("created-key page lacks %q", want)
		}
	}
	if n := strings.Count(body, token); n != 7 { // the key field and six snippets
		t.Errorf("token appears %d times, want 7", n)
	}

	// Reloading the created-key page neither shows the key again nor
	// creates another one.
	reload := b.get(b.createdURL)
	wantStatus(t, "reload created-key page", reload, http.StatusOK)
	if strings.Contains(string(reload.body), token) || strings.Contains(string(reload.body), "data-new-token") {
		t.Error("reload shows the token again")
	}
	if !strings.Contains(string(reload.body), "data-key-gone") {
		t.Error("reload doesn't say the key was already shown")
	}
	e.onlyKey() // still exactly one key

	// Shown once: the page never shows it again.
	again := b.get("/admin/keys")
	wantStatus(t, "keys page", again, http.StatusOK)
	if strings.Contains(string(again.body), token) || strings.Contains(string(again.body), "data-new-token") {
		t.Error("keys page shows the token after creation")
	}
	if !strings.Contains(string(again.body), "Claude laptop") || !strings.Contains(string(again.body), ">never<") {
		t.Error("keys page doesn't list the key as never used")
	}

	// A second key gets a different token.
	token2, _ := b.createKey("Codex")
	if token2 == token {
		t.Error("two keys got the same token")
	}
}

func TestCreateKeyRequiresName(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	wantStatus(t, "keys page", b.get("/admin/keys"), http.StatusOK)
	r := b.postForm("/admin/keys", url.Values{"name": {"   "}})
	wantStatus(t, "create without name", r, http.StatusBadRequest)
	if strings.Contains(string(r.body), "data-new-token") {
		t.Error("a token was shown for a rejected key")
	}
	keys, _ := e.store.ListAgentKeys(context.Background())
	if len(keys) != 0 {
		t.Errorf("%d keys stored, want 0", len(keys))
	}
}

// agentServer serves the real agent API on the same store.
func (e *testEnv) agentServer() *httptest.Server {
	srv := httptest.NewServer(agentapi.Handler(e.store, agentapi.WithClock(e.now)))
	e.t.Cleanup(srv.Close)
	return srv
}

// agentStatus calls the agent REST API with token. With no tools mounted, an
// accepted key gets 404 "no such endpoint" and a refused one 401.
func agentStatus(t *testing.T, srv *httptest.Server, token string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+"/api/probe", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

func TestCreatedKeyAuthenticatesWithAgentAPI(t *testing.T) {
	if agentTokenPrefix != agentapi.TokenPrefix {
		t.Fatalf("token prefix %q, agentapi wants %q", agentTokenPrefix, agentapi.TokenPrefix)
	}
	e := newEnv(t)
	b := e.open()
	boat := e.group("Boat Project")
	token, _ := b.createKey("Claude", boat.ID)
	srv := e.agentServer()

	if got := agentStatus(t, srv, token+"x"); got != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d, want 401", got)
	}
	if got := agentStatus(t, srv, token); got != http.StatusNotFound {
		t.Fatalf("created key: status %d, want 404 from an authenticated request", got)
	}

	// The MCP endpoint the snippets point at accepts it too.
	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(initReq))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("MCP initialize with created key: status %d, want 200", r.StatusCode)
	}

	// 0017 records last_used; the keys page shows it.
	k := e.onlyKey()
	if k.LastUsed == nil || !k.LastUsed.Equal(e.now().Truncate(1e6)) {
		t.Fatalf("last_used = %v, want %v", k.LastUsed, e.now())
	}
	page := string(b.get("/admin/keys").body)
	if strings.Contains(page, ">never<") || !strings.Contains(page, fmtTimeForTest(*k.LastUsed)) {
		t.Error("keys page doesn't show the last-used time")
	}

	// Revoking through the page locks the key out of the agent API.
	wantRedirect(t, "revoke", b.postForm("/admin/keys/"+strconv.FormatInt(k.ID, 10)+"/revoke", nil), "/admin/keys?done=revoked")
	if got := agentStatus(t, srv, token); got != http.StatusUnauthorized {
		t.Fatalf("revoked key: status %d, want 401", got)
	}
	if !e.onlyKey().Revoked() {
		t.Error("key not revoked in the store")
	}
	page = string(b.get("/admin/keys").body)
	if !strings.Contains(page, "revoked ") || strings.Contains(page, "/revoke\"") {
		t.Error("keys page doesn't show the key as revoked")
	}
}

func fmtTimeForTest(t any) string {
	return templateFuncs["fmtTime"].(func(any) string)(t)
}

func TestEditKeyGroups(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	boat, tax := e.group("Boat Project"), e.group("Taxes")
	b.createKey("Claude", boat.ID)
	k := e.onlyKey()
	path := "/admin/keys/" + strconv.FormatInt(k.ID, 10) + "/groups"

	wantStatus(t, "keys page", b.get("/admin/keys"), http.StatusOK)
	r := b.postForm(path, url.Values{"group": {strconv.FormatInt(tax.ID, 10), "nope", "12345"}})
	wantRedirect(t, "set groups", r, "/admin/keys?done=groups")
	if got := e.onlyKey().GroupIDs; !slices.Equal(got, []int64{tax.ID}) {
		t.Fatalf("groups = %v, want [%d]", got, tax.ID)
	}
	page := string(b.get("/admin/keys?done=groups").body)
	if !strings.Contains(page, "Key groups saved.") {
		t.Error("no confirmation after saving groups")
	}
	checked := regexp.MustCompile(`value="(\d+)" checked`).FindAllStringSubmatch(page, -1)
	if len(checked) != 1 || checked[0][1] != strconv.FormatInt(tax.ID, 10) {
		t.Errorf("checked boxes = %v, want only Taxes", checked)
	}

	// Unchecking everything leaves the key with no groups (it sees nothing).
	wantRedirect(t, "clear groups", b.postForm(path, nil), "/admin/keys?done=groups")
	if got := e.onlyKey().GroupIDs; len(got) != 0 {
		t.Fatalf("groups = %v, want none", got)
	}

	// Unknown keys are 404; a revoked key's groups can't change.
	wantStatus(t, "unknown key", b.postForm("/admin/keys/999/groups", nil), http.StatusNotFound)
	wantStatus(t, "unknown key revoke", b.postForm("/admin/keys/999/revoke", nil), http.StatusNotFound)
	wantRedirect(t, "revoke", b.postForm("/admin/keys/"+strconv.FormatInt(k.ID, 10)+"/revoke", nil), "/admin/keys?done=revoked")
	wantStatus(t, "edit revoked", b.postForm(path, url.Values{"group": {strconv.FormatInt(boat.ID, 10)}}), http.StatusConflict)
	if got := e.onlyKey().GroupIDs; len(got) != 0 {
		t.Errorf("revoked key's groups changed to %v", got)
	}

	var actions []string
	entries, _ := e.store.ListAudit(context.Background(), 0, 50)
	for _, a := range entries {
		if strings.HasPrefix(a.Action, "admin.key.") {
			actions = append(actions, a.Action)
		}
	}
	slices.Sort(actions)
	if got := strings.Join(actions, ","); got != "admin.key.create,admin.key.groups,admin.key.groups,admin.key.revoke" {
		t.Errorf("key audit actions = %s", got)
	}
}

func TestKeysRequireOriginAndCSRF(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	wantStatus(t, "create cross-origin", b.do("POST", "/admin/keys", []byte("name=x&csrf="+b.csrf),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://evil.example"}), http.StatusForbidden)
	wantStatus(t, "create without Origin", b.do("POST", "/admin/keys", []byte("name=x&csrf="+b.csrf),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": ""}), http.StatusForbidden)

	wantStatus(t, "keys page", b.get("/admin/keys"), http.StatusOK)
	wantStatus(t, "create with wrong CSRF", b.postForm("/admin/keys", url.Values{"name": {"x"}, "csrf": {"wrong"}}), http.StatusForbidden)
	wantStatus(t, "create with agent key", b.do("POST", "/admin/keys", []byte("name=x&csrf="+b.csrf),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Authorization": "Bearer mb_x"}), http.StatusForbidden)
	keys, _ := e.store.ListAgentKeys(context.Background())
	if len(keys) != 0 {
		t.Errorf("%d keys created by refused requests", len(keys))
	}

	page := string(b.get("/admin/keys").body)
	for _, want := range []string{`class="active" aria-current="page">Agent keys`, `name="csrf" value="` + b.csrf + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("keys page lacks %q", want)
		}
	}
	if strings.Contains(page, "<script>") || strings.Contains(page, "style=") {
		t.Error("keys page has inline script or style")
	}
}
