package agentapi

// Issue #0036: a mail provider's app password can change, delete and send
// mail, so MailBroker itself must keep agents read-only toward the mailbox.
// These tests pin that down for the agent API: no tool or REST route reaches
// the mailbox, and the one write (mark_no_reply_needed) changes only
// MailBroker's own state.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

// TestToolsHaveNoMailboxWrite checks every registered tool: only
// mark_no_reply_needed is a write, every other REST route is a GET, MCP
// marks the rest read-only, and no REST route accepts another method.
func TestToolsHaveNoMailboxWrite(t *testing.T) {
	reg := newRegistry(nil)
	var writes []string
	for _, tool := range reg.tools {
		method, path, _ := strings.Cut(tool.rest, " ")
		if tool.write {
			writes = append(writes, tool.name)
			if tool.rest != "POST /api/threads/{thread_id}/no-reply-needed" {
				t.Errorf("write tool %s has REST route %q", tool.name, tool.rest)
			}
			continue
		}
		if tool.rest != "" && (method != http.MethodGet || path == "") {
			t.Errorf("read tool %s has non-GET REST route %q", tool.name, tool.rest)
		}
	}
	if !slices.Equal(writes, []string{"mark_no_reply_needed"}) {
		t.Fatalf("write tools = %v, want only mark_no_reply_needed", writes)
	}

	e := newTestEnv(t)
	res, err := e.session(t, tokBoat).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Annotations == nil {
			t.Errorf("%s has no annotations", tool.Name)
			continue
		}
		if want := tool.Name != "mark_no_reply_needed"; tool.Annotations.ReadOnlyHint != want {
			t.Errorf("%s ReadOnlyHint = %v, want %v", tool.Name, tool.Annotations.ReadOnlyHint, want)
		}
	}

	// Every other method on a read route is refused, so no read route can
	// be turned into a write.
	srv := e.httpServer(t)
	for _, tool := range reg.tools {
		if tool.write || tool.rest == "" {
			continue
		}
		_, path, _ := strings.Cut(tool.rest, " ")
		path = strings.ReplaceAll(path, "{thread_id}", strconv.FormatInt(e.BoatThread, 10))
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if code, body := rest(t, srv, m, path, tokBoat, map[string]any{}); code < 400 {
				t.Errorf("%s %s = %d %s, want an error", m, path, code, body)
			}
		}
	}
}

// mailboxPackages are packages that can reach a mailbox, its credentials
// or a way to send mail. The agent API must not import any of them.
var mailboxPackages = []string{
	"github.com/brennanMKE/mailbroker/internal/gmailsrc",
	"github.com/brennanMKE/mailbroker/internal/imapsrc",
	"github.com/brennanMKE/mailbroker/internal/secrets",
	"github.com/emersion/",
	"google.golang.org/api/",
	"golang.org/x/oauth2",
	"net/smtp",
}

// syncAllowed is everything the agent API may call in internal/sync. Each
// works on the store alone. Adding one means checking that it cannot reach
// a mail source, then listing it here.
var syncAllowed = map[string]any{
	"DismissThread":  mbsync.DismissThread,
	"StatusCalendar": mbsync.StatusCalendar,
	"StatusOverdue":  mbsync.StatusOverdue,
}

// TestAgentAPIHasNoMailboxAccess checks that the agent API's code cannot
// reach a mailbox: it imports no mail source, credentials or SMTP, and the
// sync functions it calls take no mail client.
func TestAgentAPIHasNoMailboxAccess(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var used []string
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		syncName := ""
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			for _, bad := range mailboxPackages {
				if path == bad || (strings.HasSuffix(bad, "/") && strings.HasPrefix(path, bad)) {
					t.Errorf("%s imports %s, which can reach the mailbox", name, path)
				}
			}
			if path == "github.com/brennanMKE/mailbroker/internal/sync" {
				syncName = "sync"
				if imp.Name != nil {
					syncName = imp.Name.Name
				}
			}
		}
		if syncName == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == syncName {
					used = append(used, sel.Sel.Name)
				}
			}
			return true
		})
	}
	if len(used) == 0 {
		t.Fatal("found no calls into internal/sync; the parser check is broken")
	}
	for _, fn := range used {
		if _, ok := syncAllowed[fn]; !ok {
			t.Errorf("agent API calls sync.%s, which is not on the reviewed store-only list (#0036)", fn)
		}
	}
	for name, fn := range syncAllowed {
		sig := reflect.TypeOf(fn).String()
		for _, bad := range []string{"gmailsrc", "imapsrc", "gmail.", "secrets", "Source", "Client"} {
			if strings.Contains(sig, bad) {
				t.Errorf("sync.%s takes a mail client: %s", name, sig)
			}
		}
	}

	// Handler is built from the store alone: no mail source or credentials.
	ht := reflect.TypeOf(Handler)
	if ht.NumIn() != 2 || ht.In(0).String() != "*store.Store" || !ht.IsVariadic() {
		t.Errorf("Handler signature = %s; the agent API must get only the store", ht)
	}
}

// TestMarkNoReplyNeededChangesOnlyMailBrokerState runs the only write, over
// REST and MCP, and checks that it changed the thread's status in
// MailBroker's store and nothing about the stored mail or the account.
func TestMarkNoReplyNeededChangesOnlyMailBrokerState(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	srv := e.httpServer(t)

	snapshot := func() (any, any) {
		t.Helper()
		var msgs []any
		for _, id := range []int64{e.BoatThread, e.SharedThread} {
			m, err := e.St.ListThreadMessages(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, m)
		}
		acct, err := e.St.GetAccount(ctx, e.Account.ID)
		if err != nil {
			t.Fatal(err)
		}
		return msgs, acct
	}
	msgsBefore, acctBefore := snapshot()

	path := "/api/threads/" + strconv.FormatInt(e.BoatThread, 10) + "/no-reply-needed"
	if code, body := rest(t, srv, http.MethodPost, path, tokBoat, map[string]any{"note": "handled by phone"}); code != http.StatusOK {
		t.Fatalf("REST mark = %d %s", code, body)
	}
	if res := callTool(t, e.session(t, tokBoat), "mark_no_reply_needed", map[string]any{"thread_id": e.SharedThread}, nil); res.IsError {
		t.Fatalf("MCP mark: %s", resultText(res))
	}

	for _, id := range []int64{e.BoatThread, e.SharedThread} {
		ts, err := e.St.GetThreadStatus(ctx, id, e.Boat.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ts.DismissedAt == nil {
			t.Errorf("thread %d not dismissed in MailBroker's store: %+v", id, ts)
		}
	}
	msgsAfter, acctAfter := snapshot()
	if !reflect.DeepEqual(msgsBefore, msgsAfter) {
		t.Error("mark_no_reply_needed changed stored messages")
	}
	if !reflect.DeepEqual(acctBefore, acctAfter) {
		t.Errorf("mark_no_reply_needed changed the account: %+v -> %+v", acctBefore, acctAfter)
	}
}
