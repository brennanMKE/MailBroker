package admin

// Agent API keys: create a key scoped to groups (the token is shown once,
// with MCP config snippets), change its groups, revoke it.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// agentTokenPrefix starts every agent key. It must match agentapi.TokenPrefix
// (a test checks), which the agent API requires before looking a key up.
const agentTokenPrefix = "mb_"

// agentTokenBytes is the number of random bytes in an agent key.
const agentTokenBytes = 32

// mcpServerName is the server name the config snippets register.
const mcpServerName = "mailbroker"

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/keys", a.keysPage)
		rt.Action("POST "+Prefix+"/keys", a.createKey)
		rt.Action("POST "+Prefix+"/keys/{id}/groups", a.setKeyGroups)
		rt.Action("POST "+Prefix+"/keys/{id}/revoke", a.revokeKey)
	})
	registerNav(NavItem{Label: "Agent keys", Path: Prefix + "/keys", Order: 40})
}

// newAgentToken returns a fresh agent key: "mb_" and 32 random bytes as
// base64url. Only store.HashToken(token) is ever stored.
func newAgentToken() string { return agentTokenPrefix + randomToken(agentTokenBytes) }

// keyGroupOption is a group checkbox on a key's form.
type keyGroupOption struct {
	ID      int64
	Name    string
	Checked bool
}

type keyRow struct {
	ID        int64
	Name      string
	CreatedAt time.Time
	LastUsed  *time.Time
	RevokedAt *time.Time
	Groups    []string // names of the groups in scope
	Options   []keyGroupOption
}

// newKey is the one-time display of a just-created key.
type newKey struct {
	Name    string
	Token   string
	Groups  []string
	Clients []clientSetup
}

// configSnippet is copyable MCP client configuration with the key filled in.
type configSnippet struct {
	Transport string // "HTTP" or "stdio"
	Where     string // where the snippet goes
	Text      string
}

// Rows is the textarea height that fits the snippet.
func (c configSnippet) Rows() int { return strings.Count(c.Text, "\n") + 1 }

// clientSetup is one MCP client's snippets, HTTP first.
type clientSetup struct {
	Client   string
	Snippets []configSnippet
}

type keysData struct {
	Keys       []keyRow
	Groups     []keyGroupOption // for the create form
	New        *newKey
	FormName   string // kept on a failed create
	MCPURL     string
	AgentPort  int
	AdminPort  int
	HaveGroups bool
	// Gone is set when the page was opened with a created-key link whose key
	// was already shown (a reload, or Back), so it can't be shown again.
	Gone   bool
	Prompt string // the example scheduled prompt
}

// mcpURL is the agent port's MCP endpoint, which the snippets point at.
func (a *Admin) mcpURL() string { return a.agentURL + "/mcp" }

// docsAgentPort is the agent port docs/agents.md's examples use. Snippets
// for another port add "-port N" to the stdio command.
const docsAgentPort = 8025

// shellBinary is the installed mailbroker binary (make install), as shell
// snippets write it.
const shellBinary = `"$HOME/Library/Application Support/MailBroker/bin/mailbroker"`

// installedBinary is the installed binary's path under home, for configs
// that don't expand $HOME (OpenCode's command array).
func installedBinary(home string) string {
	return home + "/Library/Application Support/MailBroker/bin/mailbroker"
}

// mcpSnippets returns the setup for Claude Code, Codex and OpenCode over
// HTTP (url, with token as the bearer key) and stdio (mailbroker mcp with
// MAILBROKER_KEY). home is the user's home folder. With port docsAgentPort,
// url http://localhost:8025/mcp, token "mb_…" and home "/Users/you", every
// snippet appears word for word in docs/agents.md (a test checks), where
// each was checked against the tool's CLI.
func mcpSnippets(url string, port int, token, home string) []clientSetup {
	stdioArgs, jsonArgs := "mcp", `"mcp"`
	if port != docsAgentPort {
		stdioArgs += fmt.Sprintf(" -port %d", port)
		jsonArgs += fmt.Sprintf(`, "-port", "%d"`, port)
	}
	stdio := func(tool string) string {
		return fmt.Sprintf("%s mcp add %s --env MAILBROKER_KEY=%s -- \\\n  %s %s",
			tool, mcpServerName, token, shellBinary, stdioArgs)
	}
	const stdioNote = " This runs the installed mailbroker (from make install), which forwards to the agent port, so mailbroker serve must be running."
	return []clientSetup{
		{Client: "Claude Code", Snippets: []configSnippet{
			{Transport: "HTTP", Where: "Run in a terminal. Add --scope user to use it in every project, not just this one.",
				Text: fmt.Sprintf("claude mcp add --transport http %s %s \\\n  --header \"Authorization: Bearer %s\"",
					mcpServerName, url, token)},
			{Transport: "stdio", Where: "Or run this in a terminal." + stdioNote, Text: stdio("claude")},
		}},
		{Client: "Codex", Snippets: []configSnippet{
			{Transport: "HTTP", Where: "Add to ~/.codex/config.toml:",
				Text: fmt.Sprintf("[mcp_servers.%s]\nurl = %q\nhttp_headers = { \"Authorization\" = \"Bearer %s\" }",
					mcpServerName, url, token)},
			{Transport: "stdio", Where: "Or run this in a terminal, which writes ~/.codex/config.toml." + stdioNote, Text: stdio("codex")},
		}},
		{Client: "OpenCode", Snippets: []configSnippet{
			{Transport: "HTTP", Where: "Merge into opencode.json (the project's, or ~/.config/opencode/opencode.json):",
				Text: fmt.Sprintf(`{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    %q: {
      "type": "remote",
      "url": %q,
      "enabled": true,
      "headers": {
        "Authorization": "Bearer %s"
      }
    }
  }
}`, mcpServerName, url, token)},
			{Transport: "stdio", Where: "Or merge this instead." + stdioNote,
				Text: fmt.Sprintf(`{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    %q: {
      "type": "local",
      "command": [%q, %s],
      "environment": {
        "MAILBROKER_KEY": "%s"
      },
      "enabled": true
    }
  }
}`, mcpServerName, installedBinary(home), jsonArgs, token)},
		}},
	}
}

// scheduledPrompt is the example "what am I behind on?" prompt from
// docs/agents.md, pointing at this admin's Accounts page.
func scheduledPrompt(adminOrigin string) string {
	return "Use the mailbroker tools. Call `overdue` with `include_due_soon` set to true. " +
		"If `accounts_needing_reconnect` isn't empty, start by telling me which Gmail accounts need reconnecting at " +
		adminOrigin + Prefix + "/accounts, and that results may be incomplete. " +
		"Then list the overdue threads, most overdue first: the group, the subject, who is waiting, " +
		"how many business days overdue, and a one-line summary from the excerpt " +
		"(call `get_thread` if the excerpt isn't enough). Then list the threads due within a business day. " +
		"End with the `waiting_on_them` count per group. If nothing is overdue or due soon, say so in one line. " +
		"Don't call `mark_no_reply_needed`."
}

// userHome is the home folder for the OpenCode stdio snippet.
func userHome() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/Users/you"
}

// createdKeys holds each just-created key until its page is loaded once.
// POST /admin/keys stores the key here and redirects to
// /admin/keys?created=<id>; that GET takes it out, so a reload can neither
// create a second key nor show the token again. Only process memory holds
// the token, and only until it is shown or expires.
type createdKeys struct {
	mu sync.Mutex
	m  map[string]createdKey
}

type createdKey struct {
	key     *newKey
	expires time.Time
}

// createdKeyTTL is how long a created key waits for its page to load.
const createdKeyTTL = 5 * time.Minute

// maxCreatedKeys bounds the keys waiting to be shown; the oldest is dropped.
const maxCreatedKeys = 16

func (c *createdKeys) put(nk *newKey, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]createdKey{}
	}
	var oldest string
	for id, k := range c.m {
		if now.After(k.expires) {
			delete(c.m, id)
		} else if oldest == "" || k.expires.Before(c.m[oldest].expires) {
			oldest = id
		}
	}
	if len(c.m) >= maxCreatedKeys {
		delete(c.m, oldest)
	}
	id := randomToken(16)
	c.m[id] = createdKey{key: nk, expires: now.Add(createdKeyTTL)}
	return id
}

// take removes and returns the key waiting under id, or nil.
func (c *createdKeys) take(id string, now time.Time) *newKey {
	c.mu.Lock()
	defer c.mu.Unlock()
	k, ok := c.m[id]
	if !ok {
		return nil
	}
	delete(c.m, id)
	if now.After(k.expires) {
		return nil
	}
	return k.key
}

func (a *Admin) keysPage(w http.ResponseWriter, r *http.Request) {
	v := View{Flash: flashMessage(r.URL.Query().Get("done"))}
	id := r.URL.Query().Get("created")
	if id == "" {
		a.renderKeys(w, r, http.StatusOK, v, nil, "")
		return
	}
	// The response holds the key: don't let the browser cache it.
	w.Header().Set("Cache-Control", "no-store")
	nk := a.newKeys.take(id, a.now())
	a.renderKeys(w, r, http.StatusOK, v, nk, "", nk == nil)
}

func flashMessage(done string) string {
	switch done {
	case "groups":
		return "Key groups saved."
	case "revoked":
		return "Key revoked. Agents using it are refused from now on."
	}
	return ""
}

// renderKeys renders the keys page; nk is the key just created, if any.
// gone says the page was opened for a key that was already shown.
func (a *Admin) renderKeys(w http.ResponseWriter, r *http.Request, status int, v View, nk *newKey, formName string, gone ...bool) {
	ctx := r.Context()
	groups, err := a.store.ListGroups(ctx, nil)
	if err != nil {
		a.keysDBError(w, "list groups", err)
		return
	}
	keys, err := a.store.ListAgentKeys(ctx)
	if err != nil {
		a.keysDBError(w, "list keys", err)
		return
	}
	names := make(map[int64]string, len(groups))
	for _, g := range groups {
		names[g.ID] = g.Name
	}
	options := func(checked []int64) []keyGroupOption {
		out := make([]keyGroupOption, 0, len(groups))
		for _, g := range groups {
			out = append(out, keyGroupOption{ID: g.ID, Name: g.Name, Checked: slices.Contains(checked, g.ID)})
		}
		return out
	}
	d := keysData{Groups: options(nil), New: nk, FormName: formName, MCPURL: a.mcpURL(),
		AgentPort: a.agentPort, AdminPort: a.port, HaveGroups: len(groups) > 0,
		Gone: len(gone) > 0 && gone[0], Prompt: scheduledPrompt(a.origin)}
	for i := len(keys) - 1; i >= 0; i-- { // newest first
		k := keys[i]
		row := keyRow{ID: k.ID, Name: k.Name, CreatedAt: k.CreatedAt, LastUsed: k.LastUsed, RevokedAt: k.RevokedAt,
			Options: options(k.GroupIDs)}
		for _, id := range k.GroupIDs {
			if n, ok := names[id]; ok {
				row.Groups = append(row.Groups, n)
			}
		}
		d.Keys = append(d.Keys, row)
	}
	v.Title = "Agent keys"
	v.Active = Prefix + "/keys"
	v.Data = d
	a.render(w, r, status, "keys.html", v)
}

func (a *Admin) keysDBError(w http.ResponseWriter, what string, err error) {
	log.Printf("admin: keys: %s: %v", what, err)
	http.Error(w, "database error", http.StatusInternalServerError)
}

// formGroupIDs returns the "group" form values that name existing groups,
// with their names. Unknown or malformed IDs are dropped.
func (a *Admin) formGroupIDs(r *http.Request) ([]int64, []string, error) {
	groups, err := a.store.ListGroups(r.Context(), nil)
	if err != nil {
		return nil, nil, err
	}
	var ids []int64
	var names []string
	for _, g := range groups {
		for _, v := range r.PostForm["group"] {
			if id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && id == g.ID {
				ids = append(ids, g.ID)
				names = append(names, g.Name)
				break
			}
		}
	}
	return ids, names, nil
}

func keyName(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

func (a *Admin) parseKeyForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

func (a *Admin) createKey(w http.ResponseWriter, r *http.Request) {
	if !a.parseKeyForm(w, r) {
		return
	}
	name := keyName(r.PostFormValue("name"))
	if name == "" {
		a.renderKeys(w, r, http.StatusBadRequest, View{Error: "Give the key a name, e.g. the agent that will use it."}, nil, "")
		return
	}
	ids, groupNames, err := a.formGroupIDs(r)
	if err != nil {
		a.keysDBError(w, "list groups", err)
		return
	}
	token := newAgentToken()
	if _, err := a.store.CreateAgentKey(r.Context(), name, store.HashToken(token), ids); err != nil {
		a.keysDBError(w, "create key", err)
		return
	}
	a.audit(r, "admin.key.create", fmt.Sprintf("%s; groups: %s", name, strings.Join(groupNames, ", ")))
	// Post/redirect/get: the key waits in memory for one page load, so
	// reloading that page can't create a second key or show this one again.
	nk := &newKey{Name: name, Token: token, Groups: groupNames,
		Clients: mcpSnippets(a.mcpURL(), a.agentPort, token, userHome())}
	id := a.newKeys.put(nk, a.now())
	http.Redirect(w, r, Prefix+"/keys?created="+id+"#new-key", http.StatusSeeOther)
}

// pathKey loads the key named by the {id} path value, answering 404 itself.
func (a *Admin) pathKey(w http.ResponseWriter, r *http.Request) (store.AgentKey, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return store.AgentKey{}, false
	}
	k, err := a.store.GetAgentKey(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return store.AgentKey{}, false
	}
	if err != nil {
		a.keysDBError(w, "get key", err)
		return store.AgentKey{}, false
	}
	return k, true
}

func (a *Admin) setKeyGroups(w http.ResponseWriter, r *http.Request) {
	if !a.parseKeyForm(w, r) {
		return
	}
	k, ok := a.pathKey(w, r)
	if !ok {
		return
	}
	if k.Revoked() {
		a.renderKeys(w, r, http.StatusConflict, View{Error: "That key is revoked; create a new one instead."}, nil, "")
		return
	}
	ids, groupNames, err := a.formGroupIDs(r)
	if err != nil {
		a.keysDBError(w, "list groups", err)
		return
	}
	if err := a.store.SetAgentKeyGroups(r.Context(), k.ID, ids); err != nil {
		a.keysDBError(w, "set key groups", err)
		return
	}
	a.audit(r, "admin.key.groups", fmt.Sprintf("%s (key %d); groups: %s", k.Name, k.ID, strings.Join(groupNames, ", ")))
	http.Redirect(w, r, Prefix+"/keys?done=groups", http.StatusSeeOther)
}

func (a *Admin) revokeKey(w http.ResponseWriter, r *http.Request) {
	if !a.parseKeyForm(w, r) {
		return
	}
	k, ok := a.pathKey(w, r)
	if !ok {
		return
	}
	if err := a.store.RevokeAgentKey(r.Context(), k.ID); err != nil {
		a.keysDBError(w, "revoke key", err)
		return
	}
	if !k.Revoked() {
		a.audit(r, "admin.key.revoke", fmt.Sprintf("%s (key %d)", k.Name, k.ID))
	}
	http.Redirect(w, r, Prefix+"/keys?done=revoked", http.StatusSeeOther)
}
