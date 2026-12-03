package agentapi

// Shared test fixtures for agentapi. Tool tests (0018–0020) should use
// newTestEnv for a seeded store and env.session(t, token) for an MCP client
// acting as that key; env.httpServer/env.rest cover REST and MCP over HTTP.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testNow is the fixed clock: Tuesday 2026-12-01 15:00 UTC.
var testNow = time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

// Fixture tokens. Each is an agent key in the seeded store.
const (
	tokBoat    = "mb_boat_key_0000000000000000000000000000000000000000"  // Boat Project only
	tokTax     = "mb_tax_key_00000000000000000000000000000000000000000"  // Taxes only
	tokBoth    = "mb_both_key_0000000000000000000000000000000000000000"  // both groups
	tokNone    = "mb_none_key_0000000000000000000000000000000000000000"  // no groups
	tokRevoked = "mb_revoked_key_00000000000000000000000000000000000000" // Boat Project, revoked
)

// testEnv is a seeded store:
//
//   - account me@example.com
//   - group "Boat Project" (domain boatyard.com, deadline 1 business day)
//   - group "Taxes" (address bob@cpa.example, deadline 2 business days)
//   - BoatThread: alice@boatyard.com → me, "Hull survey", needs_reply in Boat
//   - TaxThread: bob@cpa.example → me, "Quarterly estimate", needs_reply in Taxes
//   - SharedThread: alice → me, cc bob, "Mooring invoice", in both groups,
//     waiting_on_them in Boat (my reply is the latest message) and done in Taxes
//   - keys for tokBoat, tokTax, tokBoth, tokNone and tokRevoked
type testEnv struct {
	St      *store.Store
	Account store.Account
	Boat    store.Group
	Tax     store.Group

	BoatThread, TaxThread, SharedThread int64

	KeyIDs map[string]int64 // token → key ID
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	dbKey := make([]byte, store.KeySize)
	rand.Read(dbKey)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mailbroker.db"), dbKey)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	e := &testEnv{St: st, KeyIDs: map[string]int64{}}
	e.Account, err = st.CreateAccount(ctx, "me@example.com")
	must(err)
	e.Boat, err = st.CreateGroup(ctx, store.Group{Name: "Boat Project", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	must(err)
	_, err = st.AddMember(ctx, e.Boat.ID, store.MemberDomain, "boatyard.com")
	must(err)
	e.Tax, err = st.CreateGroup(ctx, store.Group{Name: "Taxes", StartDate: "2026-09-01", DeadlineBusinessDays: 2})
	must(err)
	_, err = st.AddMember(ctx, e.Tax.ID, store.MemberAddress, "bob@cpa.example")
	must(err)

	thread := func(gmailID string, msgs ...store.Message) int64 {
		id, err := st.UpsertThread(ctx, e.Account.ID, gmailID)
		must(err)
		for i, m := range msgs {
			m.AccountID, m.ThreadID = e.Account.ID, id
			m.SourceID = gmailID + "-m" + string(rune('1'+i))
			_, err := st.UpsertMessage(ctx, m)
			must(err)
		}
		return id
	}
	h := func(d time.Duration) time.Time { return testNow.Add(-d) }

	e.BoatThread = thread("t-boat", store.Message{
		From: "Alice <alice@boatyard.com>", To: "me@example.com", Subject: "Hull survey",
		Labels: []string{"INBOX", "UNREAD"}, InternalDate: h(26 * time.Hour),
		BodyText: "The surveyor found a soft spot near the keel. Can we haul out Friday?",
	})
	e.TaxThread = thread("t-tax", store.Message{
		From: "Bob <bob@cpa.example>", To: "me@example.com", Subject: "Quarterly estimate",
		Labels: []string{"INBOX"}, InternalDate: h(50 * time.Hour),
		BodyText: "Your quarterly estimate is due. Please confirm the invoice amount.",
	})
	e.SharedThread = thread("t-shared",
		store.Message{
			From: "Alice <alice@boatyard.com>", To: "me@example.com", Cc: "bob@cpa.example",
			Subject: "Mooring invoice", Labels: []string{"INBOX"}, InternalDate: h(72 * time.Hour),
			BodyText: "Attached is the mooring invoice for the season.",
		},
		store.Message{
			From: "me@example.com", To: "alice@boatyard.com", Cc: "bob@cpa.example",
			Subject: "Re: Mooring invoice", FromMe: true, Labels: []string{"SENT"}, InternalDate: h(48 * time.Hour),
			BodyText: "Thanks, paying this week.",
		},
	)

	status := func(thread, group int64, s store.Status, awaiting time.Time, due *time.Time) {
		must(st.AddThreadToGroup(ctx, thread, group))
		ts := store.ThreadStatus{ThreadID: thread, GroupID: group, Status: s, DueAt: due}
		if !awaiting.IsZero() {
			ts.AwaitingSince = &awaiting
		}
		must(st.SetThreadStatus(ctx, ts))
	}
	boatDue := h(2 * time.Hour) // overdue
	taxDue := testNow.Add(22 * time.Hour)
	status(e.BoatThread, e.Boat.ID, store.StatusNeedsReply, h(26*time.Hour), &boatDue)
	status(e.TaxThread, e.Tax.ID, store.StatusNeedsReply, h(50*time.Hour), &taxDue)
	status(e.SharedThread, e.Boat.ID, store.StatusWaitingOnThem, time.Time{}, nil)
	status(e.SharedThread, e.Tax.ID, store.StatusDone, time.Time{}, nil)

	key := func(tok, name string, groups ...int64) {
		k, err := st.CreateAgentKey(ctx, name, store.HashToken(tok), groups)
		must(err)
		e.KeyIDs[tok] = k.ID
	}
	key(tokBoat, "boat-agent", e.Boat.ID)
	key(tokTax, "tax-agent", e.Tax.ID)
	key(tokBoth, "both-agent", e.Boat.ID, e.Tax.ID)
	key(tokNone, "none-agent")
	key(tokRevoked, "revoked-agent", e.Boat.ID)
	must(st.RevokeAgentKey(ctx, e.KeyIDs[tokRevoked]))
	return e
}

// options are the default test options (fixed clock) plus extra.
func testOptions(extra ...Option) []Option {
	return append([]Option{WithClock(func() time.Time { return testNow })}, extra...)
}

// session connects an in-memory MCP client to a server acting as token (the
// stdio code path). Extra options (e.g. withToolGroups) apply to the server.
func (e *testEnv) session(t *testing.T, token string, opts ...Option) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv, err := newKeyServer(ctx, e.St, token, testOptions(opts...)...)
	if err != nil {
		t.Fatalf("newKeyServer: %v", err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); ss.Wait() })
	return cs
}

// callTool calls an MCP tool and decodes its structured output into out (if
// non-nil). It returns the result so callers can check IsError.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if out != nil && !res.IsError {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s output %s: %v", name, b, err)
		}
	}
	return res
}

// resultText is the text content of a tool result (the error message for IsError).
func resultText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

// httpServer serves Handler on a loopback httptest server.
func (e *testEnv) httpServer(t *testing.T, opts ...Option) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(Handler(e.St, testOptions(opts...)...))
	t.Cleanup(srv.Close)
	return srv
}

// rest sends a request with token as the bearer key (none if empty) and
// returns the status and body. body, if non-nil, is sent as JSON.
func rest(t *testing.T, srv *httptest.Server, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, srv.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// auditLog returns the audit log, oldest first.
func (e *testEnv) auditLog(t *testing.T) []store.AuditEntry {
	t.Helper()
	entries, err := e.St.ListAudit(context.Background(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

// bearerTransport is an HTTP transport that adds the bearer key to every request
// and remembers the last MCP session ID it saw.
type bearerTransport struct {
	token     string
	sessionID string
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
			b.sessionID = id
		}
	}
	return resp, err
}

// httpSession connects an MCP client to srv's /mcp over streamable HTTP as token.
func httpSession(t *testing.T, srv *httptest.Server, token string) (*mcp.ClientSession, *bearerTransport) {
	t.Helper()
	bt := &bearerTransport{token: token}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bt}}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, bt
}

// groupNotFoundText is the error an agent gets for a group argument its key
// can't see. It depends only on the ref and the key's own groups, so a group
// outside the scope and a missing one read the same (#0044).
func groupNotFoundText(ref string, visible ...string) string {
	return (&GroupNotFoundError{Ref: ref, Visible: visible}).Error()
}
