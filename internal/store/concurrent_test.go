package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// TestConcurrentOpen opens one database from several handles at once, as
// `mailbroker serve` and `mailbroker mcp` do from two processes, on a fresh
// file (so all of them race to migrate it), then writes from all of them at
// once. Busy waits and immediate transactions must keep every call from
// failing with "database is locked".
func TestConcurrentOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mailbroker.db")
	key := newKey(t)
	const n = 4
	stores := make([]*Store, n)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := Open(ctx, path, key)
			if err != nil {
				errs <- fmt.Errorf("open %d: %w", i, err)
				return
			}
			stores[i] = s
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for _, s := range stores {
		if s != nil {
			t.Cleanup(func() { s.Close() })
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := stores[0].db.QueryRowContext(ctx, `SELECT count(*) FROM schema_version`).Scan(&rows); err != nil || rows != len(migs) {
		t.Fatalf("schema_version rows = %d, %v; want %d", rows, err, len(migs))
	}
	var mode string
	if err := stores[1].db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}

	// Concurrent writers from every handle: settings (autocommit) and
	// groups (transactions).
	werrs := make(chan error, n*40)
	for i, s := range stores {
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := s.SetSetting(ctx, fmt.Sprintf("k%d", i), strconv.Itoa(j)); err != nil {
					werrs <- err
				}
				if _, err := s.CreateGroup(ctx, Group{Name: fmt.Sprintf("g%d-%d", i, j),
					StartDate: "2026-09-01", DeadlineBusinessDays: 1}); err != nil {
					werrs <- err
				}
			}
		}(i, s)
	}
	wg.Wait()
	close(werrs)
	for err := range werrs {
		t.Error(err)
	}
	groups, err := stores[n-1].ListGroups(ctx, nil)
	if err != nil || len(groups) != n*20 {
		t.Fatalf("groups = %d, %v; want %d", len(groups), err, n*20)
	}
}
