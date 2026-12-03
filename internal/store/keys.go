package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// AgentKey is an agent API key. Only the SHA-256 hash of the token is stored.
type AgentKey struct {
	ID        int64
	Name      string
	Hash      []byte
	CreatedAt time.Time
	RevokedAt *time.Time
	LastUsed  *time.Time
	GroupIDs  []int64
}

// Revoked reports whether the key has been revoked.
func (k AgentKey) Revoked() bool { return k.RevokedAt != nil }

// HashToken returns the SHA-256 of an agent token, the form stored in agent_keys.hash.
func HashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

const keyCols = `id, name, hash, created_at, revoked_at, last_used`

func (s *Store) scanKey(ctx context.Context, row interface{ Scan(...any) error }) (AgentKey, error) {
	var k AgentKey
	var created int64
	var revoked, used sql.NullInt64
	if err := row.Scan(&k.ID, &k.Name, &k.Hash, &created, &revoked, &used); err != nil {
		return AgentKey{}, notFound(err)
	}
	k.CreatedAt = fromMillis(created)
	k.RevokedAt = timePtr(revoked)
	k.LastUsed = timePtr(used)
	return k, nil
}

func (s *Store) withKeyGroups(ctx context.Context, k AgentKey, err error) (AgentKey, error) {
	if err != nil {
		return AgentKey{}, err
	}
	k.GroupIDs, err = s.queryIDs(ctx, `SELECT group_id FROM agent_key_groups WHERE key_id = ? ORDER BY group_id`, k.ID)
	return k, err
}

// CreateAgentKey stores a new key with its token hash and group scope.
func (s *Store) CreateAgentKey(ctx context.Context, name string, hash []byte, groupIDs []int64) (AgentKey, error) {
	if strings.TrimSpace(name) == "" {
		return AgentKey{}, fmt.Errorf("store: key name is required")
	}
	if len(hash) != sha256.Size {
		return AgentKey{}, fmt.Errorf("store: key hash must be a SHA-256")
	}
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO agent_keys(name, hash, created_at) VALUES (?, ?, ?)`,
			strings.TrimSpace(name), hash, toMillis(s.now()))
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return setKeyGroups(ctx, tx, id, groupIDs)
	})
	if err != nil {
		return AgentKey{}, fmt.Errorf("store: create key: %w", err)
	}
	return s.GetAgentKey(ctx, id)
}

func setKeyGroups(ctx context.Context, tx *sql.Tx, keyID int64, groupIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_key_groups WHERE key_id = ?`, keyID); err != nil {
		return err
	}
	for _, g := range groupIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO agent_key_groups(key_id, group_id) VALUES (?, ?)`, keyID, g); err != nil {
			return err
		}
	}
	return nil
}

// SetAgentKeyGroups replaces a key's group scope.
func (s *Store) SetAgentKeyGroups(ctx context.Context, keyID int64, groupIDs []int64) error {
	if _, err := s.GetAgentKey(ctx, keyID); err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error { return setKeyGroups(ctx, tx, keyID, groupIDs) })
}

// GetAgentKey returns a key with its groups.
func (s *Store) GetAgentKey(ctx context.Context, id int64) (AgentKey, error) {
	k, err := s.scanKey(ctx, s.db.QueryRowContext(ctx, `SELECT `+keyCols+` FROM agent_keys WHERE id = ?`, id))
	return s.withKeyGroups(ctx, k, err)
}

// GetAgentKeyByHash looks a key up by token hash, revoked or not; callers
// must check Revoked.
func (s *Store) GetAgentKeyByHash(ctx context.Context, hash []byte) (AgentKey, error) {
	k, err := s.scanKey(ctx, s.db.QueryRowContext(ctx, `SELECT `+keyCols+` FROM agent_keys WHERE hash = ?`, hash))
	return s.withKeyGroups(ctx, k, err)
}

// ListAgentKeys returns all keys with their groups, oldest first.
func (s *Store) ListAgentKeys(ctx context.Context) ([]AgentKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keyCols+` FROM agent_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var keys []AgentKey
	for rows.Next() {
		k, err := s.scanKey(ctx, rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []AgentKey{}
	for _, k := range keys {
		k, err := s.withKeyGroups(ctx, k, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// RevokeAgentKey revokes a key. Revoking an already revoked key keeps the first time.
func (s *Store) RevokeAgentKey(ctx context.Context, id int64) error {
	return execOne(ctx, s.db,
		`UPDATE agent_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, toMillis(s.now()), id)
}

// TouchAgentKey records that a key was used at t.
func (s *Store) TouchAgentKey(ctx context.Context, id int64, t time.Time) error {
	return execOne(ctx, s.db, `UPDATE agent_keys SET last_used = ? WHERE id = ?`, toMillis(t), id)
}

// SetGroupKeys makes exactly keyIDs, among the keys not revoked, able to see
// groupID: it adds the group to those keys and removes it from the other
// unrevoked keys. Each key's other groups are unchanged, and revoked keys are
// left alone. It returns the key IDs that gained and lost the group.
func (s *Store) SetGroupKeys(ctx context.Context, groupID int64, keyIDs []int64) (added, removed []int64, err error) {
	if _, err := s.GetGroup(ctx, groupID); err != nil {
		return nil, nil, err
	}
	want := map[int64]bool{}
	for _, id := range keyIDs {
		want[id] = true
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT k.id, EXISTS(SELECT 1 FROM agent_key_groups kg WHERE kg.key_id = k.id AND kg.group_id = ?)
			FROM agent_keys k WHERE k.revoked_at IS NULL ORDER BY k.id`, groupID)
		if err != nil {
			return err
		}
		has := map[int64]bool{}
		var active []int64
		for rows.Next() {
			var id int64
			var in bool
			if err := rows.Scan(&id, &in); err != nil {
				rows.Close()
				return err
			}
			active = append(active, id)
			has[id] = in
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for id := range want {
			if _, ok := has[id]; !ok {
				return fmt.Errorf("%w: agent key %d", ErrNotFound, id)
			}
		}
		for _, id := range active {
			switch {
			case want[id] && !has[id]:
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO agent_key_groups(key_id, group_id) VALUES (?, ?)`, id, groupID); err != nil {
					return err
				}
				added = append(added, id)
			case !want[id] && has[id]:
				if _, err := tx.ExecContext(ctx, `DELETE FROM agent_key_groups WHERE key_id = ? AND group_id = ?`, id, groupID); err != nil {
					return err
				}
				removed = append(removed, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("store: set group keys: %w", err)
	}
	return added, removed, nil
}
