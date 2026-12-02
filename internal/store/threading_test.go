package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestThreadingMessagesAndMergeThreads(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, err := s.CreateAccount(ctx, "me@example.com")
	if err != nil {
		t.Fatal(err)
	}
	boat, err := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-11-01"})
	if err != nil {
		t.Fatal(err)
	}
	dock, err := s.CreateGroup(ctx, Group{Name: "Dock", StartDate: "2026-11-01"})
	if err != nil {
		t.Fatal(err)
	}
	day := func(d int) time.Time { return time.Date(2026, 11, d, 9, 0, 0, 0, time.UTC) }
	thread := func(sid, msgID string, d int, refs string) int64 {
		id, err := s.UpsertThread(ctx, acct.ID, sid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertMessage(ctx, Message{AccountID: acct.ID, SourceID: "mid:" + msgID, ThreadID: id,
			Subject: sid, MessageIDHeader: "<" + msgID + ">", References: refs, InternalDate: day(d)}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	x := thread("tx", "x1@a", 20, "")
	y := thread("ty", "y1@a", 21, "<x0@a>")
	// x is in Boat; y is in Boat (dismissed) and Dock (dismissed).
	for _, a := range []struct{ th, g int64 }{{x, boat.ID}, {y, boat.ID}, {y, dock.ID}} {
		if err := s.AddThreadToGroup(ctx, a.th, a.g); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Dismiss(ctx, y, boat.ID, "admin", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Dismiss(ctx, y, dock.ID, "admin", "later"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartBackfill(ctx, acct.ID, boat.ID, "2026-11-01", "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkBackfillThreadDone(ctx, acct.ID, boat.ID, "ty"); err != nil {
		t.Fatal(err)
	}

	rows, err := s.ThreadingMessages(ctx, acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].SourceID != "mid:x1@a" || rows[0].ThreadSourceID != "tx" ||
		rows[1].References != "<x0@a>" || rows[1].MessageID != "<y1@a>" || !rows[1].InternalDate.Equal(day(21)) {
		t.Fatalf("threading rows = %+v", rows)
	}

	got, err := s.MergeThreads(ctx, acct.ID, "ty", "tx")
	if err != nil || got != x {
		t.Fatalf("merge = %d, %v; want %d", got, err, x)
	}
	if _, err := s.GetThreadBySourceID(ctx, acct.ID, "ty"); !errors.Is(err, ErrNotFound) {
		t.Errorf("merged-away thread: %v", err)
	}
	msgs, err := s.ListThreadMessages(ctx, x)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("messages after merge = %d, %v", len(msgs), err)
	}
	th, _ := s.GetThread(ctx, x)
	if th.Subject != "tx" || !th.LastMessageAt.Equal(day(21)) {
		t.Errorf("thread summary = %+v", th)
	}
	if gids, _ := s.ThreadGroupIDs(ctx, x); len(gids) != 2 {
		t.Errorf("groups after merge = %v, want Boat and Dock", gids)
	}
	if st, _ := s.GetThreadStatus(ctx, x, boat.ID); st.Status == StatusDismissed {
		t.Error("the target's own Boat status was replaced by the merged thread's")
	}
	if st, _ := s.GetThreadStatus(ctx, x, dock.ID); st.Status != StatusDismissed || st.DismissNote != "later" {
		t.Errorf("Dock status carried over = %+v, want the dismissal", st)
	}
	if done, _ := s.BackfillThreadsDone(ctx, acct.ID, boat.ID); !done["tx"] || done["ty"] {
		t.Errorf("backfill threads = %v", done)
	}

	// Into a thread that doesn't exist: a rename. Neither exists: nothing.
	if got, err := s.MergeThreads(ctx, acct.ID, "tx", "tz"); err != nil || got != x {
		t.Errorf("rename = %d, %v", got, err)
	}
	if th, err := s.GetThread(ctx, x); err != nil || th.SourceID != "tz" {
		t.Errorf("renamed thread = %+v, %v", th, err)
	}
	if got, err := s.MergeThreads(ctx, acct.ID, "none", "nada"); err != nil || got != 0 {
		t.Errorf("merge of missing threads = %d, %v", got, err)
	}
}
