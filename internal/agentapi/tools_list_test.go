package agentapi

import (
	"context"
	"sort"
	"strings"
	"testing"
)

// TestExactToolList pins the complete agent surface. Adding a tool is a
// deliberate, reviewed change to MailBroker's security boundary: update
// this list (and docs/design.md) on purpose, never as a side effect.
func TestExactToolList(t *testing.T) {
	e := newTestEnv(t)
	res, err := e.session(t, tokBoat).ListTools(context.Background(), nil)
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
		t.Fatalf("agent tools = %v, want exactly %v", got, want)
	}
}
