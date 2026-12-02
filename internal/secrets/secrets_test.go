package secrets

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// exerciseStore checks the Store contract; it runs against every
// implementation.
func exerciseStore(t *testing.T, s Store) {
	t.Helper()
	if _, err := s.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing: err = %v, want ErrNotFound", err)
	}
	if err := s.Set("a", []byte("one")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := s.Get("a")
	if err != nil || string(got) != "one" {
		t.Fatalf("Get = %q, %v; want one", got, err)
	}
	if err := s.Set("a", []byte("two")); err != nil {
		t.Fatalf("Set replace: %v", err)
	}
	if got, _ := s.Get("a"); string(got) != "two" {
		t.Fatalf("after replace Get = %q, want two", got)
	}
	if err := s.Delete("a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: err = %v, want ErrNotFound", err)
	}
	if err := s.Delete("a"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
}

func TestMemoryStore(t *testing.T) {
	exerciseStore(t, NewMemory())
}

func TestMemoryStoreCopiesValues(t *testing.T) {
	s := NewMemory()
	v := []byte("secret")
	s.Set("k", v)
	v[0] = 'X'
	got, _ := s.Get("k")
	got[1] = 'Y'
	if again, _ := s.Get("k"); string(again) != "secret" {
		t.Fatalf("stored value aliased caller slices: %q", again)
	}
}

func TestDatabaseKeyGeneratedOnceAndReused(t *testing.T) {
	s := NewMemory()
	k1, err := DatabaseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != DatabaseKeySize {
		t.Fatalf("key length = %d, want %d", len(k1), DatabaseKeySize)
	}
	if bytes.Equal(k1, make([]byte, DatabaseKeySize)) {
		t.Fatal("key is all zeros")
	}
	k2, err := DatabaseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k1, k2) {
		t.Fatal("second call returned a different key")
	}
	stored, _ := s.Get(DatabaseKeyName)
	if !bytes.Equal(stored, k1) {
		t.Fatal("key was not stored under DatabaseKeyName")
	}
	if k3, _ := DatabaseKey(NewMemory()); bytes.Equal(k1, k3) {
		t.Fatal("two fresh stores produced the same key")
	}
}

func TestDatabaseKeyRejectsWrongLength(t *testing.T) {
	s := NewMemory()
	s.Set(DatabaseKeyName, []byte("short"))
	if _, err := DatabaseKey(s); err == nil {
		t.Fatal("expected error for a 5-byte stored key")
	}
}

type failingStore struct{ Memory }

func (*failingStore) Get(string) ([]byte, error) { return nil, errors.New("locked") }

func TestDatabaseKeyDoesNotOverwriteOnReadError(t *testing.T) {
	s := &failingStore{}
	if _, err := DatabaseKey(s); err == nil {
		t.Fatal("expected read error to be returned")
	}
	if _, err := s.Memory.Get(DatabaseKeyName); !errors.Is(err, ErrNotFound) {
		t.Fatal("a new key was stored despite the read error")
	}
}

func TestTokenRoundTrip(t *testing.T) {
	s := NewMemory()
	expiry := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tok := &oauth2.Token{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", Expiry: expiry}
	if err := SaveToken(s, " Me@Example.com ", tok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("gmail-token/me@example.com"); err != nil {
		t.Fatalf("token not stored under gmail-token/<email>: %v", err)
	}
	got, err := LoadToken(s, "me@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at" || got.RefreshToken != "rt" || got.TokenType != "Bearer" || !got.Expiry.Equal(expiry) {
		t.Fatalf("LoadToken = %+v", got)
	}
	if _, err := LoadToken(s, "other@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadToken other account: err = %v, want ErrNotFound", err)
	}
	if err := DeleteToken(s, "ME@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(s, "me@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after DeleteToken: err = %v, want ErrNotFound", err)
	}
}

func TestTokenRejectsEmptyEmailAndNilToken(t *testing.T) {
	s := NewMemory()
	if err := SaveToken(s, "  ", &oauth2.Token{}); err == nil {
		t.Fatal("expected error for empty email")
	}
	if err := SaveToken(s, "me@example.com", nil); err == nil {
		t.Fatal("expected error for nil token")
	}
	if _, err := LoadToken(s, ""); err == nil {
		t.Fatal("expected error for empty email")
	}
}
