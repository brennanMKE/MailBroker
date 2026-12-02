package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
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

// TestManualAliasesSurviveRefresh: aliases you add are kept when the mail
// source's list is replaced, an address the source also lists stays manual,
// and only manual aliases can be removed.
func TestManualAliasesSurviveRefresh(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	a, err := s.CreateAccount(ctx, "me@x.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountAliases(ctx, a.ID, []string{"gmail@x.com", "both@x.com"}); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"mine@y.com", "Both@x.com"} {
		if added, err := s.AddManualAlias(ctx, a.ID, addr); err != nil || !added {
			t.Fatalf("add %s = %v, %v", addr, added, err)
		}
	}
	if added, err := s.AddManualAlias(ctx, a.ID, "MINE@y.com"); err != nil || added {
		t.Fatalf("add again = %v, %v; want not added", added, err)
	}

	// The refresh drops every provider alias but keeps the manual ones.
	if err := s.SetAccountAliases(ctx, a.ID, []string{"new@x.com", "mine@y.com"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListAccountAliases(ctx, a.ID)
	want := []Alias{{"both@x.com", AliasManual}, {"mine@y.com", AliasManual}, {"new@x.com", AliasProvider}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("aliases after refresh = %v, %v; want %v", got, err, want)
	}
	if err := s.SetAccountAliases(ctx, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.AccountAliases(ctx, a.ID); !reflect.DeepEqual(got, []string{"both@x.com", "mine@y.com"}) {
		t.Fatalf("aliases after empty refresh = %v", got)
	}

	if err := s.RemoveManualAlias(ctx, a.ID, "MINE@Y.COM"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveManualAlias(ctx, a.ID, "mine@y.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove again = %v, want ErrNotFound", err)
	}
	if err := s.SetAccountAliases(ctx, a.ID, []string{"gmail@x.com"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveManualAlias(ctx, a.ID, "gmail@x.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove provider alias = %v, want ErrNotFound", err)
	}
	if got, _ := s.AccountAliases(ctx, a.ID); !reflect.DeepEqual(got, []string{"both@x.com", "gmail@x.com"}) {
		t.Fatalf("aliases at end = %v", got)
	}
}

// TestAliasMigrationKeepsGmailAliases: aliases stored before 1900 become
// provider aliases.
func TestAliasMigrationKeepsGmailAliases(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	key := newKey(t)
	migrationFilter = func(v int) bool { return v < 1900 }
	old, err := Open(ctx, path, key)
	migrationFilter = nil
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO accounts(id, email, created_at) VALUES (1, 'me@gmail.com', 0)`,
		`INSERT INTO account_aliases(account_id, address) VALUES (1, 'alias@x.com')`,
	} {
		if _, err := old.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old.Close()
	s, err := Open(ctx, path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.ListAccountAliases(ctx, 1)
	if err != nil || !reflect.DeepEqual(got, []Alias{{"alias@x.com", AliasProvider}}) {
		t.Fatalf("aliases = %v, %v", got, err)
	}
}

// TestAliasSuggestions: addresses you sent from that aren't yet yours are
// suggested, most-used first; received mail, drafts, the account address,
// stored aliases and other accounts' mail are not.
func TestAliasSuggestions(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	a, err := s.CreateAccount(ctx, "me@x.com")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateAccount(ctx, "other@x.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddManualAlias(ctx, a.ID, "known@x.com"); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	n := 0
	put := func(acct int64, from string, fromMe, draft bool) {
		t.Helper()
		n++
		th, err := s.UpsertThread(ctx, acct, "t"+strconv.Itoa(n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertMessage(ctx, Message{AccountID: acct, SourceID: "m" + strconv.Itoa(n), ThreadID: th,
			From: from, FromMe: fromMe, Draft: draft, InternalDate: base.Add(time.Duration(n) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	put(a.ID, "Me <me@x.com>", true, false)
	put(a.ID, "Me <ME@x.com>", true, false)
	put(a.ID, "Known <known@x.com>", true, false)
	put(a.ID, "Me at work <Work@Corp.example>", true, false)
	put(a.ID, "work@corp.example", true, false)
	put(a.ID, "Old <old@y.com>", true, false)
	put(a.ID, "Draft <draft@y.com>", true, true)
	put(a.ID, "Ann <ann@boat.example>", false, false)
	put(other.ID, "Theirs <theirs@y.com>", true, false)

	got, err := s.AliasSuggestions(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []AliasSuggestion{
		{Address: "work@corp.example", Messages: 2, LastSent: base.Add(5 * time.Hour)},
		{Address: "old@y.com", Messages: 1, LastSent: base.Add(6 * time.Hour)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("suggestions = %+v, want %+v", got, want)
	}
	// Confirming one removes it from the suggestions.
	if _, err := s.AddManualAlias(ctx, a.ID, "work@corp.example"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.AliasSuggestions(ctx, a.ID); len(got) != 1 || got[0].Address != "old@y.com" {
		t.Fatalf("suggestions after confirm = %+v", got)
	}
}
