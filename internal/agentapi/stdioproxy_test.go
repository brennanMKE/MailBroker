package agentapi

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mcpproxy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// proxySession runs `mailbroker mcp`'s proxy against srv's real Handler as
// token and connects an MCP client to its stdio side.
func proxySession(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	toProxyR, toProxyW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- mcpproxy.Run(context.Background(), mcpproxy.Config{Endpoint: endpoint, Key: token,
			Stdio: &mcp.IOTransport{Reader: toProxyR, Writer: toClientW}})
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.IOTransport{Reader: toClientR, Writer: toProxyW}, nil)
	if err != nil {
		t.Fatalf("connect through the stdio proxy: %v", err)
	}
	t.Cleanup(func() {
		cs.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("proxy exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("proxy did not exit")
		}
	})
	return cs
}

// TestExactToolListThroughStdioProxy is TestExactToolList for stdio: the
// proxy exposes exactly the HTTP API's tools, with the same scoping.
func TestExactToolListThroughStdioProxy(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t)
	cs := proxySession(t, srv.URL+"/mcp", tokBoat)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tool := range res.Tools {
		got = append(got, tool.Name)
	}
	sort.Strings(got)
	want := []string{"get_thread", "list_groups", "list_threads", "mark_no_reply_needed", "overdue", "search"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("agent tools through the proxy = %v, want exactly %v", got, want)
	}

	// Scoping is the server's: the Boat key sees only its group, and a
	// thread outside it is not found.
	r := callTool(t, cs, "list_groups", nil, nil)
	if txt := resultText(r); r.IsError || !strings.Contains(txt, "Boat Project") || strings.Contains(txt, "Taxes") {
		t.Errorf("list_groups through the proxy = %s", txt)
	}
	r = callTool(t, cs, "get_thread", map[string]any{"thread_id": e.TaxThread}, nil)
	if !r.IsError || strings.Contains(resultText(r), "Quarterly") {
		t.Errorf("get_thread outside scope through the proxy = %s", resultText(r))
	}
	// Each call is audited as the key, exactly as over HTTP.
	var calls int
	for _, a := range e.auditLog(t) {
		if a.KeyID != nil && *a.KeyID == e.KeyIDs[tokBoat] && (a.Action == "list_groups" || a.Action == "get_thread") {
			calls++
		}
	}
	if calls != 2 {
		t.Errorf("audit rows for the proxied calls = %d, want 2", calls)
	}
}

func TestStdioProxyRefusesBadKeys(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t)
	for _, tok := range []string{"mb_unknown_0000000000000000000000000000000000000000", tokRevoked} {
		toProxyR, _ := io.Pipe()
		_, toClientW := io.Pipe()
		err := mcpproxy.Run(context.Background(), mcpproxy.Config{Endpoint: srv.URL + "/mcp", Key: tok,
			Stdio: &mcp.IOTransport{Reader: toProxyR, Writer: toClientW}})
		if !errors.Is(err, mcpproxy.ErrUnauthorized) {
			t.Errorf("proxy with %q = %v, want ErrUnauthorized", tok, err)
		}
	}
}

// TestStdioProxyKeyRevokedMidSession: revoking the key ends the stdio
// session at the next call, as it does over HTTP.
func TestStdioProxyKeyRevokedMidSession(t *testing.T) {
	e := newTestEnv(t)
	srv := e.httpServer(t)
	toProxyR, toProxyW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- mcpproxy.Run(context.Background(), mcpproxy.Config{Endpoint: srv.URL + "/mcp", Key: tokBoth,
			Stdio: &mcp.IOTransport{Reader: toProxyR, Writer: toClientW}})
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.IOTransport{Reader: toClientR, Writer: toProxyW}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if err := e.St.RevokeAgentKey(context.Background(), e.KeyIDs[tokBoth]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cs.ListTools(ctx, nil); err == nil || ctx.Err() != nil {
		t.Errorf("ListTools after revocation = %v (ctx %v)", err, ctx.Err())
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), mcpproxy.EnvKey) {
			t.Errorf("proxy exit after revocation = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not exit after the key was revoked")
	}
}
