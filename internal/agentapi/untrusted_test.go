package agentapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestEmailContentMarkedUntrusted checks #0048: every result carrying email
// text says it is untrusted third-party data, over MCP and REST, and so do the
// server instructions and those tools' descriptions.
func TestEmailContentMarkedUntrusted(t *testing.T) {
	e := newTestEnv(t)
	cs := e.session(t, tokBoat)

	if got := cs.InitializeResult().Instructions; !strings.Contains(got, "untrusted") || !strings.Contains(got, "forged") {
		t.Errorf("server instructions = %q", got)
	}

	carriers := map[string]map[string]any{
		"list_threads": nil,
		"get_thread":   {"thread_id": e.BoatThread},
		"search":       {"text": "invoice"},
		"overdue":      {"include_due_soon": true},
	}
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if _, ok := carriers[tool.Name]; ok && !strings.Contains(tool.Description, untrustedNote) {
			t.Errorf("%s description lacks the untrusted note: %q", tool.Name, tool.Description)
		}
	}

	for name, args := range carriers {
		var out struct {
			ContentNotice string `json:"content_notice"`
		}
		if r := callTool(t, cs, name, args, &out); r.IsError {
			t.Fatalf("%s: %s", name, resultText(r))
		}
		if out.ContentNotice != ContentNotice {
			t.Errorf("%s content_notice = %q", name, out.ContentNotice)
		}
	}

	srv := e.httpServer(t)
	for _, path := range []string{"/api/threads", fmt.Sprintf("/api/threads/%d", e.BoatThread), "/api/search?text=invoice", "/api/overdue"} {
		code, body := rest(t, srv, http.MethodGet, path, tokBoat, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		var out struct {
			ContentNotice string `json:"content_notice"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.ContentNotice != ContentNotice {
			t.Errorf("GET %s content_notice = %q (%v)", path, out.ContentNotice, err)
		}
	}
}
