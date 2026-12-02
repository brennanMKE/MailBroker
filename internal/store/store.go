// Package store is MailBroker's encrypted local database: a SQLCipher file
// holding accounts, groups, synced group mail, thread status, agent keys,
// settings, holidays, the audit log and sync state.
//
// The database key is supplied by the caller (the Keychain lives in
// internal/secrets), so this package has no Keychain dependency.
//
// Schema changes are embedded SQL files in migrations/, named NNNN_name.sql and
// applied in order on Open. Issues that need a new table or column add a new
// migration file here rather than creating tables elsewhere.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	sqlite3 "github.com/mutecomm/go-sqlcipher/v4"
)

// KeySize is the required length of the database key in bytes.
const KeySize = 32

var (
	// ErrKeySize is returned by Open when the key is not KeySize bytes.
	ErrKeySize = errors.New("store: database key must be 32 bytes")
	// ErrWrongKey is returned by Open when the file can't be decrypted with
	// the key (wrong key, or not a MailBroker database).
	ErrWrongKey = errors.New("store: cannot decrypt database: wrong key or not a database file")
	// ErrNotFound is returned when a requested row doesn't exist.
	ErrNotFound = errors.New("store: not found")
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Store is an open encrypted database. It is safe for concurrent use.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the SQLCipher database at path, decrypting
// it with key, and applies any pending migrations.
func Open(ctx context.Context, path string, key []byte) (*Store, error) {
	if len(key) != KeySize {
		return nil, ErrKeySize
	}
	q := url.Values{}
	q.Set("_pragma_key", "x'"+hex.EncodeToString(key)+"'")
	q.Set("_fk", "1")
	q.Set("_busy_timeout", "5000")
	// Take the write lock when a transaction begins. A deferred transaction
	// that reads and then writes can fail with "database is locked" at once
	// (no busy wait) when another connection, or another process such as
	// `mailbroker mcp` next to `serve`, wrote in between.
	q.Set("_txlock", "immediate")
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	// The first real read is where SQLCipher notices a wrong key.
	if _, err := db.ExecContext(ctx, "SELECT count(*) FROM sqlite_master"); err != nil {
		db.Close()
		var serr sqlite3.Error
		if errors.As(err, &serr) && serr.Code == sqlite3.ErrNotADB {
			return nil, ErrWrongKey
		}
		return nil, fmt.Errorf("store: open: %w", err)
	}
	if err := setWAL(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: set WAL: %w", err)
	}
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// walWait bounds how long Open retries switching to WAL while another
// connection holds the database.
const walWait = 5 * time.Second

// setWAL switches the file to write-ahead logging, so readers (such as
// `mailbroker mcp`) don't block the writer (`mailbroker serve`) and the
// other way around. The mode is stored in the file, so once set this is a
// no-op. Changing it needs an exclusive lock, and SQLite doesn't apply the
// busy timeout to that, so a busy database is retried here.
func setWAL(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(walWait)
	for {
		var mode string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
		if err == nil && strings.EqualFold(mode, "wal") {
			return nil
		}
		if err == nil {
			err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
			if err == nil && strings.EqualFold(mode, "wal") {
				return nil
			}
			if err == nil {
				err = fmt.Errorf("journal mode is %q", mode)
			}
		}
		var serr sqlite3.Error
		busy := errors.As(err, &serr) && (serr.Code == sqlite3.ErrBusy || serr.Code == sqlite3.ErrLocked)
		if !busy || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying handle for queries this package doesn't cover yet.
// Prefer adding a function here.
func (s *Store) DB() *sql.DB { return s.db }

type migration struct {
	version int
	name    string
	sql     string
}

// migrationFilter, when set (by tests only), limits migrate to the versions
// it accepts, so a test can build a database as an older release left it.
var migrationFilter func(version int) bool

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	seen := map[int]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		num, _, ok := strings.Cut(name, "_")
		if !ok {
			return nil, fmt.Errorf("store: migration %q must be named NNNN_name.sql", name)
		}
		v, err := strconv.Atoi(num)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("store: migration %q has a bad version", name)
		}
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("store: migrations %q and %q share version %d", prev, name, v)
		}
		seen[v] = name
		body, err := fs.ReadFile(migrationFS, "migrations/"+name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: name, sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: create schema_version: %w", err)
	}
	migs, err := loadMigrations()
	if err != nil {
		return err
	}
	// Apply every migration not yet recorded, not just those above the max:
	// branches developed in parallel may land lower-numbered migrations later.
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_version`)
	if err != nil {
		return fmt.Errorf("store: read schema_version: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	for _, m := range migs {
		if applied[m.version] || (migrationFilter != nil && !migrationFilter(m.version)) {
			continue
		}
		err := s.inTx(ctx, func(tx *sql.Tx) error {
			// Another process (serve and mcp open the same file) may have
			// applied it since the list above was read. The transaction
			// holds the write lock, so this check is final.
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_version WHERE version = ?`,
				m.version).Scan(&n); err != nil || n > 0 {
				return err
			}
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO schema_version(version, name, applied_at) VALUES (?, ?, ?)`,
				m.version, m.name, toMillis(s.now()))
			return err
		})
		if err != nil {
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration version (0 if none).
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT max(version) FROM schema_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("store: schema version: %w", err)
	}
	return int(v.Int64), nil
}

func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Time helpers: timestamps are stored as Unix milliseconds.

func toMillis(t time.Time) int64 { return t.UnixMilli() }

func fromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func nullMillis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func timePtr(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := fromMillis(n.Int64)
	return &t
}

// dateLayout is the format for calendar dates (group start, holidays).
const dateLayout = "2006-01-02"

func validDate(d string) error {
	if _, err := time.Parse(dateLayout, d); err != nil {
		return fmt.Errorf("store: date %q must be YYYY-MM-DD", d)
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// placeholders returns "?, ?, ?" for n values.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func int64Args(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
