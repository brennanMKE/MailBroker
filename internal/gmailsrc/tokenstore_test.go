package gmailsrc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/secrets"
	"golang.org/x/oauth2"
)

func testTokenStore(t *testing.T, s TokenStore) {
	t.Helper()
	if _, err := s.LoadToken("me@x.com"); !errors.Is(err, ErrNoToken) {
		t.Fatalf("missing token err = %v, want ErrNoToken", err)
	}
	want := &oauth2.Token{AccessToken: "a", RefreshToken: "r", TokenType: "Bearer",
		Expiry: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := s.SaveToken("Me@X.com", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadToken(" me@x.com ")
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "a" || got.RefreshToken != "r" || !got.Expiry.Equal(want.Expiry) {
		t.Fatalf("round trip = %+v", got)
	}
	if _, err := s.LoadToken("other@x.com"); !errors.Is(err, ErrNoToken) {
		t.Fatalf("other account err = %v, want ErrNoToken", err)
	}
	if err := s.SaveToken("", want); err == nil {
		t.Fatal("empty account should be rejected")
	}
}

func TestFileTokenStore(t *testing.T) {
	dir := t.TempDir()
	testTokenStore(t, FileTokenStore{Dir: dir})
	info, err := os.Stat(filepath.Join(dir, "me%40x.com.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v, want 0600", info.Mode().Perm())
	}
}

func TestFileTokenStoreKeepsPathsInDir(t *testing.T) {
	dir := t.TempDir()
	s := FileTokenStore{Dir: filepath.Join(dir, "tokens")}
	if err := s.SaveToken("../../evil/x@y.com", &oauth2.Token{AccessToken: "a"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "tokens"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one file inside the store dir, got %v (%v)", entries, err)
	}
	if top, _ := os.ReadDir(dir); len(top) != 1 {
		t.Fatalf("a file escaped the store dir: %v", top)
	}
}

func TestSecretsTokenStore(t *testing.T) {
	mem := secrets.NewMemory()
	testTokenStore(t, SecretsTokenStore{Store: mem})
	if _, err := mem.Get("gmail-token/me@x.com"); err != nil {
		t.Fatalf("token not stored under the secrets name: %v", err)
	}
}
