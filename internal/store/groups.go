package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Group is a named set of sender addresses and domains.
type Group struct {
	ID   int64
	Name string
	// StartDate is the YYYY-MM-DD date backfill searches from.
	StartDate            string
	DeadlineBusinessDays int
	CreatedAt            time.Time
}

// MemberKind says whether a member is a single address or a whole domain
// (a domain also matches its subdomains; matching lives in internal/model).
type MemberKind string

const (
	MemberAddress MemberKind = "address"
	MemberDomain  MemberKind = "domain"
)

// Member is one address or domain in a group. Value is always lowercase.
type Member struct {
	ID      int64
	GroupID int64
	Kind    MemberKind
	Value   string
}

const groupCols = `id, name, start_date, deadline_business_days, created_at`

func scanGroup(row interface{ Scan(...any) error }) (Group, error) {
	var g Group
	var created int64
	if err := row.Scan(&g.ID, &g.Name, &g.StartDate, &g.DeadlineBusinessDays, &created); err != nil {
		return Group{}, notFound(err)
	}
	g.CreatedAt = fromMillis(created)
	return g, nil
}

func validateGroup(g Group) error {
	if strings.TrimSpace(g.Name) == "" {
		return fmt.Errorf("store: group name is required")
	}
	if g.DeadlineBusinessDays < 0 {
		return fmt.Errorf("store: deadline must not be negative")
	}
	return validDate(g.StartDate)
}

// CreateGroup inserts g (ID and CreatedAt are ignored) and returns the stored group.
func (s *Store) CreateGroup(ctx context.Context, g Group) (Group, error) {
	if err := validateGroup(g); err != nil {
		return Group{}, err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO groups(name, start_date, deadline_business_days, created_at) VALUES (?, ?, ?, ?)`,
		strings.TrimSpace(g.Name), g.StartDate, g.DeadlineBusinessDays, toMillis(s.now()))
	if err != nil {
		return Group{}, fmt.Errorf("store: create group: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetGroup(ctx, id)
}

// UpdateGroup changes a group's name, start date and deadline.
func (s *Store) UpdateGroup(ctx context.Context, g Group) error {
	if err := validateGroup(g); err != nil {
		return err
	}
	return execOne(ctx, s.db,
		`UPDATE groups SET name = ?, start_date = ?, deadline_business_days = ? WHERE id = ?`,
		strings.TrimSpace(g.Name), g.StartDate, g.DeadlineBusinessDays, g.ID)
}

// DeleteGroup removes a group with its members, status rows and key scopes.
func (s *Store) DeleteGroup(ctx context.Context, id int64) error {
	return execOne(ctx, s.db, `DELETE FROM groups WHERE id = ?`, id)
}

// GetGroup returns a group by ID.
func (s *Store) GetGroup(ctx context.Context, id int64) (Group, error) {
	return scanGroup(s.db.QueryRowContext(ctx, `SELECT `+groupCols+` FROM groups WHERE id = ?`, id))
}

// GetGroupByName returns a group by name (case-insensitive).
func (s *Store) GetGroupByName(ctx context.Context, name string) (Group, error) {
	return scanGroup(s.db.QueryRowContext(ctx,
		`SELECT `+groupCols+` FROM groups WHERE name = ?`, strings.TrimSpace(name)))
}

// ListGroups returns groups ordered by name. A non-nil ids restricts the
// result to those groups (an empty slice returns none).
func (s *Store) ListGroups(ctx context.Context, ids []int64) ([]Group, error) {
	q := `SELECT ` + groupCols + ` FROM groups`
	var args []any
	if ids != nil {
		if len(ids) == 0 {
			return []Group{}, nil
		}
		q += ` WHERE id IN (` + placeholders(len(ids)) + `)`
		args = int64Args(ids)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// NormalizeMember lowercases and trims a member value, dropping a leading
// "@" from domains.
func NormalizeMember(kind MemberKind, value string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	switch kind {
	case MemberAddress:
		if !strings.Contains(v, "@") {
			return "", fmt.Errorf("store: %q is not an email address", value)
		}
	case MemberDomain:
		v = strings.TrimPrefix(v, "@")
		if v == "" || strings.Contains(v, "@") {
			return "", fmt.Errorf("store: %q is not a domain", value)
		}
	default:
		return "", fmt.Errorf("store: unknown member kind %q", kind)
	}
	return v, nil
}

// AddMember adds an address or domain to a group. Adding an existing member
// is a no-op that returns the existing row.
func (s *Store) AddMember(ctx context.Context, groupID int64, kind MemberKind, value string) (Member, error) {
	v, err := NormalizeMember(kind, value)
	if err != nil {
		return Member{}, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO group_members(group_id, kind, value) VALUES (?, ?, ?)
		 ON CONFLICT(group_id, kind, value) DO NOTHING`, groupID, kind, v); err != nil {
		return Member{}, fmt.Errorf("store: add member: %w", err)
	}
	m := Member{GroupID: groupID, Kind: kind, Value: v}
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM group_members WHERE group_id = ? AND kind = ? AND value = ?`,
		groupID, kind, v).Scan(&m.ID)
	return m, notFound(err)
}

// RemoveMember removes a member from a group.
func (s *Store) RemoveMember(ctx context.Context, groupID int64, kind MemberKind, value string) error {
	v, err := NormalizeMember(kind, value)
	if err != nil {
		return err
	}
	return execOne(ctx, s.db,
		`DELETE FROM group_members WHERE group_id = ? AND kind = ? AND value = ?`, groupID, kind, v)
}

// ListMembers returns a group's members ordered by kind and value.
func (s *Store) ListMembers(ctx context.Context, groupID int64) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, group_id, kind, value FROM group_members WHERE group_id = ? ORDER BY kind, value`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		var kind string
		if err := rows.Scan(&m.ID, &m.GroupID, &kind, &m.Value); err != nil {
			return nil, err
		}
		m.Kind = MemberKind(kind)
		out = append(out, m)
	}
	return out, rows.Err()
}
