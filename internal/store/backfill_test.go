package store

import (
	"context"
	"errors"
	"testing"
)

func TestBackfillProgressResumeAndReset(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, _ := s.CreateAccount(ctx, "me@example.com")
	g, err := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-09-01"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBackfillProgress(ctx, acct.ID, g.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("progress before any run: %v", err)
	}
	if _, err := s.StartBackfill(ctx, acct.ID, g.ID, "bad", "k1"); err == nil {
		t.Fatal("invalid start date accepted")
	}
	p, err := s.StartBackfill(ctx, acct.ID, g.ID, "2026-09-01", "k1")
	if err != nil || p.Completed() || p.ThreadsDone != 0 {
		t.Fatalf("start: %+v, %v", p, err)
	}
	for _, tid := range []string{"t1", "t2", "t1"} {
		if err := s.MarkBackfillThreadDone(ctx, acct.ID, g.ID, tid); err != nil {
			t.Fatal(err)
		}
	}

	// Same parameters while unfinished: resume and keep finished threads.
	p, err = s.StartBackfill(ctx, acct.ID, g.ID, "2026-09-01", "k1")
	if err != nil || p.ThreadsDone != 2 {
		t.Fatalf("resume: %+v, %v", p, err)
	}
	done, err := s.BackfillThreadsDone(ctx, acct.ID, g.ID)
	if err != nil || len(done) != 2 || !done["t1"] || !done["t2"] {
		t.Fatalf("done = %v, %v", done, err)
	}

	// Other members: reset.
	p, err = s.StartBackfill(ctx, acct.ID, g.ID, "2026-09-01", "k2")
	if err != nil || p.ThreadsDone != 0 || p.MembersKey != "k2" {
		t.Fatalf("reset: %+v, %v", p, err)
	}
	if done, _ := s.BackfillThreadsDone(ctx, acct.ID, g.ID); len(done) != 0 {
		t.Fatalf("thread list not reset: %v", done)
	}

	// Completion drops the thread list; a new run after completion resets.
	s.MarkBackfillThreadDone(ctx, acct.ID, g.ID, "t3")
	if err := s.CompleteBackfill(ctx, acct.ID, g.ID); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetBackfillProgress(ctx, acct.ID, g.ID)
	if !p.Completed() || p.ThreadsDone != 1 {
		t.Fatalf("completed: %+v", p)
	}
	if done, _ := s.BackfillThreadsDone(ctx, acct.ID, g.ID); len(done) != 0 {
		t.Fatalf("thread list kept after completion: %v", done)
	}
	p, _ = s.StartBackfill(ctx, acct.ID, g.ID, "2026-09-01", "k2")
	if p.Completed() || p.ThreadsDone != 0 {
		t.Fatalf("restart after completion: %+v", p)
	}

	// ResetBackfill forgets the group; deleting the group cascades.
	if err := s.ResetBackfill(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBackfillProgress(ctx, acct.ID, g.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after reset: %v", err)
	}
	s.StartBackfill(ctx, acct.ID, g.ID, "2026-09-01", "k2")
	if err := s.DeleteGroup(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBackfillProgress(ctx, acct.ID, g.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("progress survived group delete: %v", err)
	}
}
