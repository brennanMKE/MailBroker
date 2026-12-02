package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/broker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fake []broker.Header

func (f fake) Recent(context.Context, string, time.Time, int) ([]broker.Header, error) { return f, nil }

func testBroker() *broker.Broker {
	return &broker.Broker{
		Src: fake{
			{ID: "1", ThreadID: "t1", From: "Boss <boss@work.com>", Subject: "hi", Date: time.Now()},
			{ID: "2", From: "friend@gmail.com", Subject: "private", Date: time.Now()},
		},
		Policy: broker.Policy{Addresses: []string{"boss@work.com"}, Domains: []string{}},
	}
}

func TestMCPTools(t *testing.T) {
	ctx := context.Background()
	b := testBroker()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := NewMCP(b, "test").Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "check_mail", Arguments: map[string]any{"since_hours": 1}})
	if err != nil || res.IsError {
		t.Fatalf("check_mail: %v %+v", err, res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "boss@work.com") || strings.Contains(text, "private") {
		t.Fatalf("unexpected result: %s", text)
	}

	res, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "check_mail", Arguments: map[string]any{"sender": "gmail.com"}})
	if !res.IsError {
		t.Fatal("unwatched sender should be refused")
	}

	if res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_watched_senders"}); err != nil || res.IsError {
		t.Fatalf("list_watched_senders: %v %+v", err, res)
	}
}

func TestHTTPGuards(t *testing.T) {
	b := testBroker()
	h := Handler(b, NewMCP(b, "test"), "secret")

	do := func(host, auth string) int {
		r := httptest.NewRequest("GET", "/api/messages", nil)
		r.Host = host
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("127.0.0.1:8025", ""); c != http.StatusUnauthorized {
		t.Errorf("no key: %d", c)
	}
	if c := do("evil.example:8025", "Bearer secret"); c != http.StatusForbidden {
		t.Errorf("rebinding host: %d", c)
	}
	if c := do("localhost:8025", "Bearer secret"); c != http.StatusOK {
		t.Errorf("good request: %d", c)
	}
}
