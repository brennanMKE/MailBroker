package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMessageLocations covers issue 0042's message_locations: stored with
// a message, replaced or kept by UpsertMessage and UpdateMessageFlags,
// returned by ThreadingMessages with the flags, and removed with the
// message.
func TestMessageLocations(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, err := s.CreateAccount(ctx, "me@example.com")
	if err != nil {
		t.Fatal(err)
	}
	th, err := s.UpsertThread(ctx, acct.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	all := MessageLocation{Mailbox: "[Gmail]/All Mail", UIDValidity: 7, UID: 12}
	sent := MessageLocation{Mailbox: "[Gmail]/Sent Mail", UIDValidity: 9, UID: 3}
	m := Message{AccountID: acct.ID, SourceID: "mid:m1@x", ThreadID: th, FromMe: true,
		Labels: []string{`\Seen`}, InternalDate: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC),
		Locations: []MessageLocation{all, sent}}
	if _, err := s.UpsertMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	get := func() ThreadingMessage {
		t.Helper()
		rows, err := s.ThreadingMessages(ctx, acct.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("ThreadingMessages = %+v, %v", rows, err)
		}
		return rows[0]
	}
	if r := get(); !r.FromMe || r.Draft || !slices.Equal(r.Labels, []string{`\Seen`}) ||
		!slices.Equal(r.Locations, []MessageLocation{all, sent}) {
		t.Errorf("stored = %+v", r)
	}

	// Nil locations keep the stored ones.
	m.Locations = nil
	if _, err := s.UpsertMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateMessageFlags(ctx, acct.ID, "mid:m1@x", MessageFlags{FromMe: true, Labels: []string{`\Flagged`}}); err != nil {
		t.Fatal(err)
	}
	if r := get(); len(r.Locations) != 2 || !slices.Equal(r.Labels, []string{`\Flagged`}) {
		t.Errorf("after nil locations = %+v", r)
	}
	// Non-nil locations replace them.
	if err := s.UpdateMessageFlags(ctx, acct.ID, "mid:m1@x", MessageFlags{FromMe: true, Draft: true,
		Locations: []MessageLocation{all}}); err != nil {
		t.Fatal(err)
	}
	if r := get(); !r.Draft || !slices.Equal(r.Locations, []MessageLocation{all}) {
		t.Errorf("after replacing locations = %+v", r)
	}
	if err := s.UpdateMessageFlags(ctx, acct.ID, "mid:nope", MessageFlags{Locations: []MessageLocation{all}}); err == nil {
		t.Error("UpdateMessageFlags of an unknown message succeeded")
	}

	if err := s.DeleteMessage(ctx, acct.ID, "mid:m1@x"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM message_locations`).Scan(&n); err != nil || n != 0 {
		t.Errorf("locations left after delete = %d, %v", n, err)
	}
}
