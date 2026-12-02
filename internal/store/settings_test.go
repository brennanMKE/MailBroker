package store

import (
	"context"
	"testing"
	"time"
)

func TestClearTimeZoneAndLastAgentCall(t *testing.T) {
	s, _, _ := openTest(t)
	ctx := context.Background()
	if err := s.SetTimeZone(ctx, "Europe/Paris"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearTimeZone(ctx); err != nil {
		t.Fatal(err)
	}
	if tz, err := s.TimeZone(ctx); err != nil || tz != "" {
		t.Fatalf("TimeZone after clear = %q, %v; want unset", tz, err)
	}
	if err := s.ClearTimeZone(ctx); err != nil {
		t.Fatalf("clearing an unset zone: %v", err)
	}

	if _, ok, err := s.LastAgentCall(ctx); err != nil || ok {
		t.Fatalf("LastAgentCall on an empty log = %v, %v; want none", ok, err)
	}
	if _, err := s.AppendAudit(ctx, AuditEntry{ActorKind: ActorAdmin, Action: "admin.x"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LastAgentCall(ctx); ok {
		t.Fatal("an admin entry counted as an agent call")
	}
	at := time.UnixMilli(1_800_000_000_000)
	if _, err := s.AppendAudit(ctx, AuditEntry{ActorKind: ActorAgent, Action: "overdue", At: at}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.LastAgentCall(ctx); err != nil || !ok || !got.Equal(at) {
		t.Fatalf("LastAgentCall = %v, %v, %v; want %v", got, ok, err, at)
	}
}
