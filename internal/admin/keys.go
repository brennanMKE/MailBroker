package admin

// Agent API keys: create a key scoped to groups (the token is shown once,
// with MCP config snippets), change its groups, revoke it.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
	Name     string
	Token    string
	Groups   []string
	Snippets []configSnippet
}

// configSnippet is copyable MCP client configuration with the key filled in.
type configSnippet struct {
	Client string
	Where  string // where the snippet goes
	Text   string
}

// Rows is the textarea height that fits the snippet.
func (c configSnippet) Rows() int { return strings.Count(c.Text, "\n") + 1 }

type keysData struct {
	Keys       []keyRow
	Groups     []keyGroupOption // for the create form
	New        *newKey
	FormName   string // kept on a failed create
	MCPURL     string
	HaveGroups bool
}

// mcpURL is the agent port's MCP endpoint, which the snippets point at.
func (a *Admin) mcpURL() string { return a.agentURL + "/mcp" }

// mcpSnippets returns MCP client configuration for the streamable HTTP
// endpoint with token as the bearer key. Formats checked 2026-12-01 against
// `claude mcp add --help`, `codex mcp get --json` (Codex reads
// ~/.codex/config.toml) and `opencode debug config` (OpenCode 1.19).
func mcpSnippets(url, token string) []configSnippet {
	return []configSnippet{
		{
			Client: "Claude Code",
			Where:  "Run in a terminal (add --scope user to use it in every project):",
			Text: fmt.Sprintf("claude mcp add --transport http %s %s --header \"Authorization: Bearer %s\"",
				mcpServerName, url, token),
		},
		{
			Client: "Codex",
			Where:  "Add to ~/.codex/config.toml:",
			Text: fmt.Sprintf("[mcp_servers.%s]\nurl = %q\nhttp_headers = { \"Authorization\" = \"Bearer %s\" }",
				mcpServerName, url, token),
		},
		{
			Client: "OpenCode",
			Where:  "Merge into opencode.json (the project's, or ~/.config/opencode/opencode.json):",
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
}`, mcpServerName, url, token),
		},
	}
}

func (a *Admin) keysPage(w http.ResponseWriter, r *http.Request) {
	a.renderKeys(w, r, http.StatusOK, View{Flash: flashMessage(r.URL.Query().Get("done"))}, nil, "")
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
func (a *Admin) renderKeys(w http.ResponseWriter, r *http.Request, status int, v View, nk *newKey, formName string) {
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
	d := keysData{Groups: options(nil), New: nk, FormName: formName, MCPURL: a.mcpURL(), HaveGroups: len(groups) > 0}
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
	// Render rather than redirect: the token exists only in this response.
	nk := &newKey{Name: name, Token: token, Groups: groupNames, Snippets: mcpSnippets(a.mcpURL(), token)}
	a.renderKeys(w, r, http.StatusOK, View{}, nk, "")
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
