package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestPasskeysRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)

	if n, err := s.CountPasskeys(ctx); err != nil || n != 0 {
		t.Fatalf("CountPasskeys = %d, %v; want 0", n, err)
	}
	p, err := s.AddPasskey(ctx, []byte{1, 2, 3}, " Laptop ", []byte(`{"id":"AQID"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Laptop" || !bytes.Equal(p.CredentialID, []byte{1, 2, 3}) || p.LastUsed != nil {
		t.Fatalf("AddPasskey = %+v", p)
	}
	if _, err := s.AddPasskey(ctx, []byte{1, 2, 3}, "dup", []byte(`{}`)); err == nil {
		t.Fatal("duplicate credential ID was accepted")
	}
	used := time.UnixMilli(1_800_000_000_000).UTC()
	if err := s.UpdatePasskeyCredential(ctx, []byte{1, 2, 3}, []byte(`{"n":2}`), used); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePasskeyCredential(ctx, []byte{9}, []byte(`{}`), used); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update unknown passkey: %v, want ErrNotFound", err)
	}
	list, err := s.ListPasskeys(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPasskeys = %v, %v", list, err)
	}
	if string(list[0].Credential) != `{"n":2}` || list[0].LastUsed == nil || !list[0].LastUsed.Equal(used) {
		t.Fatalf("updated passkey = %+v", list[0])
	}
	if n, _ := s.CountPasskeys(ctx); n != 1 {
		t.Fatalf("CountPasskeys = %d, want 1", n)
	}
}

func TestAdminSessionsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	now := time.UnixMilli(1_800_000_000_000).UTC()
	sess := AdminSession{TokenHash: HashToken("tok"), CSRFToken: "csrf", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := s.CreateAdminSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAdminSession(ctx, HashToken("tok"), now.Add(time.Minute))
	if err != nil || got.CSRFToken != "csrf" || !got.ExpiresAt.Equal(sess.ExpiresAt) {
		t.Fatalf("GetAdminSession = %+v, %v", got, err)
	}
	if _, err := s.GetAdminSession(ctx, HashToken("tok"), now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session: %v, want ErrNotFound", err)
	}
	if _, err := s.GetAdminSession(ctx, HashToken("other"), now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown session: %v, want ErrNotFound", err)
	}
	if err := s.DeleteExpiredAdminSessions(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAdminSession(ctx, HashToken("tok"), now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pruned session still found: %v", err)
	}
	if err := s.CreateAdminSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAdminSession(ctx, HashToken("tok")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAdminSession(ctx, HashToken("tok"), now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session still found: %v", err)
	}
}
