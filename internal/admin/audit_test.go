package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/store"
)

func TestAuditPagePaginatesNewestFirst(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	// One admin entry, then 60 agent calls after it.
	if _, err := e.store.AppendAudit(ctx, store.AuditEntry{
		At: e.now(), ActorKind: store.ActorAdmin, ActorName: "admin",
		Action: "admin.key.create", Args: "Claude Code", Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	keyID := int64(7)
	for i := 0; i < 60; i++ {
		args, _ := json.Marshal(map[string]any{"group": "Boat", "n": i})
		if _, err := e.store.AppendAudit(ctx, store.AuditEntry{
			At: e.now(), ActorKind: store.ActorAgent, KeyID: &keyID, ActorName: "Claude Code",
			Action: "list_threads", Args: string(args), Outcome: "ok",
		}); err != nil {
			t.Fatal(err)
		}
	}
	r := b.get("/admin/audit")
	wantStatus(t, "audit", r, http.StatusOK)
	body := string(r.body)
	wantBody(t, "audit page 1", r, "agent Claude Code", "key 7", "list_threads",
		`{&#34;group&#34;:&#34;Boat&#34;,&#34;n&#34;:59}`, `class="active" aria-current="page">Audit log`)
	if strings.Count(body, "<tr>") != auditPageSize+1 { // + header row
		t.Errorf("page 1 has %d rows", strings.Count(body, "<tr>")-1)
	}
	if strings.Index(body, `n&#34;:59`) > strings.Index(body, `n&#34;:58`) {
		t.Error("page 1 is not newest first")
	}
	dontWantBody(t, "audit page 1", r, `n&#34;:9}`, "Newest")

	entries, _ := e.store.ListAudit(ctx, 0, auditPageSize+1)
	older := fmt.Sprintf("/admin/audit?before=%d", entries[auditPageSize-1].ID)
	wantBody(t, "audit page 1", r, `href="`+older+`">Older`)

	r = b.get(older)
	wantStatus(t, "audit page 2", r, http.StatusOK)
	wantBody(t, "audit page 2", r, `n&#34;:9}`, `n&#34;:0}`, "admin.key.create", "you", "Newest")
	dontWantBody(t, "audit page 2", r, `n&#34;:10}`, ">Older<")

	wantStatus(t, "bad before", b.get("/admin/audit?before=x"), http.StatusBadRequest)
}
