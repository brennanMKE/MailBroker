package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDeleteGroupAndPurge(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	acct, err := s.CreateAccount(ctx, "me@mine.com")
	if err != nil {
		t.Fatal(err)
	}
	boat, _ := s.CreateGroup(ctx, Group{Name: "Boat", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	tax, _ := s.CreateGroup(ctx, Group{Name: "Taxes", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	if _, err := s.EditGroup(ctx, GroupEdit{GroupID: boat.ID, Add: []Member{{Kind: MemberDomain, Value: "boat.com"}}}); err != nil {
		t.Fatal(err)
	}
	thread := func(gid, subject string, groups ...int64) int64 {
		id, err := s.UpsertThread(ctx, acct.ID, gid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertMessage(ctx, Message{AccountID: acct.ID, SourceID: "m" + gid, ThreadID: id,
			From: "a@boat.com", To: "me@mine.com", Subject: subject, BodyText: subject + " body",
			InternalDate: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
			t.Fatal(err)
		}
		for _, g := range groups {
			if err := s.AddThreadToGroup(ctx, id, g); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	only := thread("t1", "hullpaint", boat.ID)
	shared := thread("t2", "invoice", boat.ID, tax.ID)
	loose := thread("t3", "orphan") // no group yet, e.g. mid-backfill: must survive

	if n, err := s.GroupOnlyThreadCount(ctx, boat.ID); err != nil || n != 1 {
		t.Fatalf("GroupOnlyThreadCount = %d, %v; want 1", n, err)
	}
	n, err := s.DeleteGroupAndPurge(ctx, boat.ID)
	if err != nil || n != 1 {
		t.Fatalf("DeleteGroupAndPurge = %d, %v; want 1 purged", n, err)
	}
	if _, err := s.GetThread(ctx, only); !errors.Is(err, ErrNotFound) {
		t.Errorf("thread only in the group: err %v, want ErrNotFound", err)
	}
	if msgs, _ := s.ListThreadMessages(ctx, only); len(msgs) != 0 {
		t.Errorf("purged thread still has %d messages", len(msgs))
	}
	if hits, _ := s.Search(ctx, "hullpaint", AllGroups, 10); len(hits) != 0 {
		t.Errorf("search still finds the purged message: %v", hits)
	}
	if ids, _ := s.ThreadGroupIDs(ctx, shared); len(ids) != 1 || ids[0] != tax.ID {
		t.Errorf("shared thread groups = %v, want [%d]", ids, tax.ID)
	}
	if _, err := s.GetThread(ctx, loose); err != nil {
		t.Errorf("unrelated ungrouped thread was deleted: %v", err)
	}
	if ms, _ := s.ListMembers(ctx, boat.ID); len(ms) != 0 {
		t.Errorf("members left: %v", ms)
	}
	if pend, _ := s.PendingGroupChanges(ctx); len(pend) != 0 {
		t.Errorf("queued changes left: %v", pend)
	}
	if _, err := s.DeleteGroupAndPurge(ctx, boat.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: err %v, want ErrNotFound", err)
	}
}
