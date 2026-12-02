package admin

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/model"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
	"golang.org/x/oauth2"
)

// stepRe captures each checklist step's id and done state on the home page.
var stepRe = regexp.MustCompile(`data-step="(\w+)" data-done="(true|false)"`)

func homeSteps(t *testing.T, b *browser) (map[string]bool, string) {
	t.Helper()
	r := b.get("/admin/")
	wantStatus(t, "home", r, http.StatusOK)
	steps := map[string]bool{}
	for _, m := range stepRe.FindAllStringSubmatch(string(r.body), -1) {
		steps[m[1]] = m[2] == "true"
	}
	return steps, string(r.body)
}

func wantSteps(t *testing.T, what string, got map[string]bool, done ...string) {
	t.Helper()
	all := []string{"account", "group", "key", "agent", "settings"}
	if len(got) != len(all) {
		t.Fatalf("%s: steps %v, want %v", what, got, all)
	}
	for _, id := range all {
		want := false
		for _, d := range done {
			want = want || d == id
		}
		if got[id] != want {
			t.Errorf("%s: step %s done = %v, want %v", what, id, got[id], want)
		}
	}
}

// setOAuth gives the admin an OAuth client loaded through LoadOAuth, which
// fails until ok is set, like a credentials file that appears later.
func setOAuth(t *testing.T, e *testEnv, ok *bool) {
	t.Helper()
	err := e.admin.SetGmail(GmailConfig{
		LoadOAuth: func() (*oauth2.Config, error) {
			if !*ok {
				return nil, fmt.Errorf("open credentials.json: %w", os.ErrNotExist)
			}
			return &oauth2.Config{ClientID: "id", ClientSecret: "secret"}, nil
		},
		Secrets: secrets.NewMemory(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHomeChecklist(t *testing.T) {
	e := newEnv(t)
	oauthOK := false
	setOAuth(t, e, &oauthOK)
	b := e.open()
	ctx := context.Background()

	// Empty store: everything to do, the first step is next.
	steps, body := homeSteps(t, b)
	wantSteps(t, "empty", steps)
	if !strings.Contains(body, `<a href="/admin/accounts" class="next">`) {
		t.Error("empty: the account step isn't marked as next")
	}
	if strings.Contains(body, "OAuth") || strings.Contains(body, "credentials.json") {
		t.Error("empty: the checklist still asks for Google OAuth setup")
	}

	// Partly set up: credentials, an account, a group without members (not
	// enough), a key with no groups (not enough), a holiday.
	oauthOK = true
	if _, err := e.store.CreateAccount(ctx, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	g := e.group("Boat")
	if _, err := e.store.CreateAgentKey(ctx, "unscoped", store.HashToken("mb_x"), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.store.AddHoliday(ctx, store.Holiday{Date: "2026-12-25"}); err != nil {
		t.Fatal(err)
	}
	steps, body = homeSteps(t, b)
	wantSteps(t, "partial", steps, "account", "settings")
	if !strings.Contains(body, `<a href="/admin/groups/new" class="next">`) {
		t.Error("partial: the group step isn't marked as next")
	}

	// A member and a scoped key: only the agent call is left.
	if _, err := e.store.AddMember(ctx, g.ID, store.MemberDomain, "boat.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateAgentKey(ctx, "Claude", store.HashToken("mb_y"), []int64{g.ID}); err != nil {
		t.Fatal(err)
	}
	steps, _ = homeSteps(t, b)
	wantSteps(t, "almost", steps, "account", "group", "key", "settings")

	// An admin audit entry doesn't count as an agent call.
	if _, err := e.store.AppendAudit(ctx, store.AuditEntry{ActorKind: store.ActorAdmin, Action: "admin.x"}); err != nil {
		t.Fatal(err)
	}
	if steps, _ = homeSteps(t, b); steps["agent"] {
		t.Error("an admin action marked the agent step done")
	}
	if _, err := e.store.AppendAudit(ctx, store.AuditEntry{ActorKind: store.ActorAgent, Action: "overdue"}); err != nil {
		t.Fatal(err)
	}

	// Fully set up: the summary replaces the checklist.
	steps, body = homeSteps(t, b)
	if len(steps) != 0 || !strings.Contains(body, `data-summary="groups"`) || !strings.Contains(body, "me@example.com") {
		t.Fatalf("set up: want the summary, got steps %v:\n%s", steps, body)
	}
	// ?setup=1 still shows the checklist, all required steps done.
	r := b.get("/admin/?setup=1")
	if n := strings.Count(string(r.body), `data-done="true"`); n != 5 {
		t.Errorf("?setup=1 shows %d done steps, want 5", n)
	}
}

// TestHomeChecklistWithoutGmail: with no Google OAuth client at all, an
// IMAP account completes the account step.
func TestHomeChecklistWithoutGmail(t *testing.T) {
	e := newEnv(t) // no SetGmail
	b := e.open()
	steps, _ := homeSteps(t, b)
	wantSteps(t, "no Gmail", steps)
	if _, err := e.store.CreateIMAPAccount(context.Background(), "me@icloud.com", store.IMAPSettings{
		Host: "imap.mail.me.com", Port: 993, Username: "me@icloud.com", TLS: store.IMAPTLSImplicit}); err != nil {
		t.Fatal(err)
	}
	steps, _ = homeSteps(t, b)
	wantSteps(t, "IMAP account", steps, "account")
}

func TestHomeSummaryCounts(t *testing.T) {
	e := newEnv(t)
	ok := true
	setOAuth(t, e, &ok)
	ctx := context.Background()
	// A thread that arrived two weeks ago with a 1-day deadline: overdue.
	_, gid := needsReplyThread(t, e.store, e.now().Add(-14*24*time.Hour))
	if _, err := e.store.CreateAgentKey(ctx, "Claude", store.HashToken("mb_y"), []int64{gid}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.AppendAudit(ctx, store.AuditEntry{ActorKind: store.ActorAgent, Action: "overdue"}); err != nil {
		t.Fatal(err)
	}
	acct, _ := e.store.GetAccountByEmail(ctx, "me@example.com")
	if err := e.store.SetSyncCursor(ctx, acct.ID, "42"); err != nil {
		t.Fatal(err)
	}
	r := e.open().get("/admin/")
	body := string(r.body)
	row := fmt.Sprintf(`<tr data-group="%d"><td><a href="/admin/threads?group=%d">Boat</a></td><td>1</td><td><span class="err">1</span></td></tr>`, gid, gid)
	for _, want := range []string{row, "data-last-sync", "Connected", `href="/admin/settings">set your time zone`} {
		if !strings.Contains(body, want) {
			t.Errorf("summary lacks %q:\n%s", want, body)
		}
	}
}

func TestEmptyStateGuidance(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	check := func(path string, wants ...string) {
		t.Helper()
		r := b.get(path)
		wantStatus(t, path, r, http.StatusOK)
		for _, w := range wants {
			if !strings.Contains(string(r.body), w) {
				t.Errorf("%s lacks %q", path, w)
			}
		}
	}
	// Nothing set up.
	check("/admin/groups", "data-no-account", "Connect a mail account first", "No groups yet.", `href="/admin/groups/new"`)
	check("/admin/groups/new", "data-no-account", `data-help="members"`, "mail.boat.com", "notboat.com",
		`data-help="start"`, `data-help="deadline"`, `href="/admin/settings"`)
	check("/admin/threads", `data-empty="no-groups"`, "Create a group", "connect a mail account")
	check("/admin/keys", "Create a group</a> first", "No keys yet.")
	check("/admin/audit", "Nothing logged yet.", `href="/admin/keys"`)
	check("/admin/accounts", "No accounts are connected yet.")
	check("/admin/settings", "No holidays yet.")

	// A group but no account: threads point at Accounts.
	e.group("Boat")
	check("/admin/threads", `data-empty="no-account"`, `href="/admin/accounts"`)
	// With an account: the plain empty state, and no "connect Gmail first".
	if _, err := e.store.CreateAccount(ctx, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	check("/admin/threads", `data-empty="none"`)
	if strings.Contains(string(b.get("/admin/groups").body), "data-no-account") {
		t.Error("groups page still says to connect Gmail with an account connected")
	}
}

// The help text about domains must match the real matcher.
func TestGroupHelpMatchesMatcher(t *testing.T) {
	g := model.Group{Domains: []string{"boat.com"}}
	for addr, want := range map[string]bool{
		"ann@boat.com": true, "ann@mail.boat.com": true, "ann@notboat.com": false,
	} {
		if g.Match(addr) != want {
			t.Errorf("Match(%q) = %v, but the Groups help says %v", addr, !want, want)
		}
	}
}

// TestKeySnippetsMatchDocs checks every snippet on the created-key page
// against docs/agents.md, which shows them for port 8025 and key "mb_…".
func TestKeySnippetsMatchDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/agents.md")
	if err != nil {
		t.Fatal(err)
	}
	docs := string(raw)
	n := 0
	for _, c := range mcpSnippets("http://localhost:8025/mcp", 8025, "mb_…", "/Users/you") {
		for _, s := range c.Snippets {
			n++
			if !strings.Contains(docs, s.Text) {
				t.Errorf("%s %s snippet isn't in docs/agents.md:\n%s", c.Client, s.Transport, s.Text)
			}
		}
	}
	if n != 6 {
		t.Errorf("%d snippets, want 6 (3 tools × HTTP and stdio)", n)
	}
	if p := scheduledPrompt("http://localhost:8026"); !strings.Contains(docs, "> "+p+"\n") {
		t.Errorf("scheduled prompt isn't in docs/agents.md:\n%s", p)
	}
}
