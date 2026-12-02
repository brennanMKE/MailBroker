package store

import (
	"context"
	"errors"
	"testing"
)

// TestAdminAuthTablesDropped checks migration 1400: the admin has no login
// (issue 0026), so the passkey and session tables from 0100 and the WebAuthn
// user handle setting are gone after Open.
func TestAdminAuthTablesDropped(t *testing.T) {
	ctx := context.Background()
	s, _, _ := openTest(t)
	for _, name := range []string{"passkeys", "admin_sessions", "admin_sessions_expires"} {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s still exists (n=%d, err=%v)", name, n, err)
		}
	}
	if _, err := s.GetSetting(ctx, "admin_webauthn_user_id"); !errors.Is(err, ErrNotFound) {
		t.Errorf("WebAuthn user handle setting: %v, want ErrNotFound", err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v < 1400 {
		t.Fatalf("SchemaVersion = %d, %v; want at least 1400", v, err)
	}
}
