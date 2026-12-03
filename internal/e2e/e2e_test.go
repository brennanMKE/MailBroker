// Package e2e drives MailBroker end to end: an in-process IMAP server, the
// real sync engine and Runner, the encrypted store and the agent API served
// over HTTP, assembled by app.New as the server does. imap_test.go follows
// a thread from the server to the agent tools; switch_test.go switches an
// account an older version read through the Gmail API to IMAP.
package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brennanMKE/mailbroker/internal/app"
)

const (
	me      = "me@mine.com"
	tokBoat = "mb_e2e_boat_00000000000000000000000000000000000000000"
	tokTax  = "mb_e2e_tax_000000000000000000000000000000000000000000"
)

// day returns a UTC time in November or December 2026.
func day(month time.Month, d, hour int) time.Time {
	return time.Date(2026, month, d, hour, 0, 0, 0, time.UTC)
}

// Wire types decoded from tool output. They mirror agentapi's JSON.
type overdueOut struct {
	Threads []struct {
		ThreadID            int64     `json:"thread_id"`
		Group               string    `json:"group"`
		Subject             string    `json:"subject"`
		DueAt               time.Time `json:"due_at"`
		Overdue             bool      `json:"overdue"`
		OverdueBusinessDays int       `json:"overdue_business_days"`
		Excerpt             string    `json:"excerpt"`
		Waiting             struct {
			Address string `json:"address"`
		} `json:"waiting"`
	} `json:"threads"`
	AccountsNeedingReconnect []struct {
		Email string `json:"email"`
	} `json:"accounts_needing_reconnect"`
}

type threadOut struct {
	ThreadID int64 `json:"thread_id"`
	Subject  string
	Groups   []struct {
		Group  string `json:"group"`
		Status string `json:"status"`
	} `json:"groups"`
	Messages []struct {
		From   string `json:"from"`
		FromMe bool   `json:"from_me"`
		Text   string `json:"text"`
	} `json:"messages"`
}

type groupsOut struct {
	Groups []struct {
		Name    string `json:"name"`
		Threads int    `json:"threads"`
	} `json:"groups"`
}

type searchOut struct {
	Hits []struct {
		ThreadID int64 `json:"thread_id"`
	} `json:"hits"`
}

// harness is the assembled server plus the test's controls over it.
type harness struct {
	t      *testing.T
	app    *app.App
	api    *httptest.Server
	now    atomic.Pointer[time.Time]
	tick   chan time.Time
	passes chan error
}

func (h *harness) setNow(t time.Time) { h.now.Store(&t) }

// waitPass waits for the Runner's next pass and fails on its error.
func (h *harness) waitPass() {
	h.t.Helper()
	select {
	case err := <-h.passes:
		if err != nil {
			h.t.Fatalf("sync pass: %v", err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for a sync pass")
	}
}

// syncNow fires the Runner's ticker and waits for the pass it triggers.
func (h *harness) syncNow() {
	h.t.Helper()
	select {
	case h.tick <- time.Time{}:
	case <-time.After(5 * time.Second):
		h.t.Fatal("sync loop is not waiting for a tick")
	}
	h.waitPass()
}

// bearer adds an agent key to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// session is an MCP client over streamable HTTP acting as token.
func (h *harness) session(token string) *mcp.ClientSession {
	h.t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: h.api.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		h.t.Fatalf("connect /mcp: %v", err)
	}
	h.t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structured output into out. It returns
// the error text when the tool failed.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if res.IsError {
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}
	if out != nil {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s output %s: %v", name, b, err)
		}
	}
	return ""
}

func mustCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	if msg := call(t, cs, name, args, out); msg != "" {
		t.Fatalf("%s %v failed: %s", name, args, msg)
	}
}

func overdue(t *testing.T, cs *mcp.ClientSession, args map[string]any) overdueOut {
	t.Helper()
	var out overdueOut
	mustCall(t, cs, "overdue", args, &out)
	return out
}

func threadStatus(t *testing.T, cs *mcp.ClientSession, id int64) (threadOut, string) {
	t.Helper()
	var out threadOut
	mustCall(t, cs, "get_thread", map[string]any{"thread_id": id}, &out)
	if len(out.Groups) != 1 {
		t.Fatalf("get_thread %d groups = %+v, want one", id, out.Groups)
	}
	return out, out.Groups[0].Status
}
