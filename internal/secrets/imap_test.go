package secrets

import (
	"errors"
	"testing"
)

func TestIMAPPasswordRoundTrip(t *testing.T) {
	s := NewMemory()
	if _, err := LoadIMAPPassword(s, "me@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("load before save: %v, want ErrNotFound", err)
	}
	if err := SaveIMAPPassword(s, " Me@Example.com ", "app-pass"); err != nil {
		t.Fatal(err)
	}
	got, err := LoadIMAPPassword(s, "me@example.com")
	if err != nil || got != "app-pass" {
		t.Fatalf("load = %q, %v", got, err)
	}
	if name, _ := IMAPPasswordName("Me@Example.com"); name != "imap-password/me@example.com" {
		t.Fatalf("name = %q", name)
	}
	if err := DeleteIMAPPassword(s, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIMAPPassword(s, "me@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("load after delete: %v, want ErrNotFound", err)
	}
}

func TestIMAPPasswordRejectsEmpty(t *testing.T) {
	s := NewMemory()
	if err := SaveIMAPPassword(s, "me@example.com", ""); err == nil {
		t.Fatal("empty password saved")
	}
	if err := SaveIMAPPassword(s, " ", "x"); err == nil {
		t.Fatal("empty email accepted")
	}
}
