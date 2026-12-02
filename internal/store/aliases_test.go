package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestAccountAliasesRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	a, err := s.CreateAccount(ctx, "me@x.com")
	if err != nil {
		t.Fatal(err)
	}

	if got, err := s.AccountAliases(ctx, a.ID); err != nil || len(got) != 0 {
		t.Fatalf("aliases before refresh = %v, %v", got, err)
	}
	if _, ok, err := s.AccountAliasesRefreshedAt(ctx, a.ID); err != nil || ok {
		t.Fatalf("refreshed before refresh: ok=%v err=%v", ok, err)
	}

	// Blanks and case-insensitive duplicates are dropped.
	if err := s.SetAccountAliases(ctx, a.ID, []string{"work@y.com", " ", "Alias@x.com", "WORK@y.com"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.AccountAliases(ctx, a.ID)
	if err != nil || !reflect.DeepEqual(got, []string{"Alias@x.com", "work@y.com"}) {
		t.Fatalf("aliases = %v, %v", got, err)
	}
	at, ok, err := s.AccountAliasesRefreshedAt(ctx, a.ID)
	if err != nil || !ok || !at.Equal(now) {
		t.Fatalf("refreshed = %v %v %v, want %v", at, ok, err, now)
	}

	// Replacing with an empty list clears them and moves the refresh time.
	now = now.Add(time.Hour)
	if err := s.SetAccountAliases(ctx, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AccountAliases(ctx, a.ID); err != nil || len(got) != 0 {
		t.Fatalf("aliases after clear = %v, %v", got, err)
	}
	if at, _, _ := s.AccountAliasesRefreshedAt(ctx, a.ID); !at.Equal(now) {
		t.Fatalf("refreshed after clear = %v, want %v", at, now)
	}

	// Deleting the account removes its aliases.
	if err := s.SetAccountAliases(ctx, a.ID, []string{"work@y.com"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM account_aliases`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("aliases after account delete = %d, %v", n, err)
	}
}
