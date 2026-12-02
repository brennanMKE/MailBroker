package gmailsrc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/secrets"
	"golang.org/x/oauth2"
)

// ErrNoToken means no token is stored for the account: it has never been
// connected, or its token was removed.
var ErrNoToken = errors.New("no Gmail token stored for this account")

// TokenStore keeps one OAuth token per Gmail account, keyed by the account's
// email address. Production uses SecretsTokenStore over the Keychain;
// FileTokenStore is for development and tests.
type TokenStore interface {
	// LoadToken returns ErrNoToken (possibly wrapped) when nothing is stored.
	LoadToken(account string) (*oauth2.Token, error)
	SaveToken(account string, tok *oauth2.Token) error
}

// FileTokenStore stores each account's token as a 0600 JSON file in Dir.
type FileTokenStore struct {
	Dir string
}

func (s FileTokenStore) path(account string) (string, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return "", errors.New("token store: empty account")
	}
	// QueryEscape turns '/' and other separators into %XX, so the name can
	// never leave Dir.
	return filepath.Join(s.Dir, url.QueryEscape(account)+".json"), nil
}

func (s FileTokenStore) LoadToken(account string) (*oauth2.Token, error) {
	p, err := s.path(account)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNoToken, account)
	}
	if err != nil {
		return nil, err
	}
	tok := &oauth2.Token{}
	if err := json.Unmarshal(b, tok); err != nil {
		return nil, fmt.Errorf("token for %s: %w", account, err)
	}
	return tok, nil
}

func (s FileTokenStore) SaveToken(account string, tok *oauth2.Token) error {
	p, err := s.path(account)
	if err != nil {
		return err
	}
	return saveToken(p, tok)
}

// SecretsTokenStore keeps tokens in a secrets.Store (the Keychain in
// production) under "gmail-token/<email>".
type SecretsTokenStore struct {
	Store secrets.Store
}

func (s SecretsTokenStore) LoadToken(account string) (*oauth2.Token, error) {
	tok, err := secrets.LoadToken(s.Store, account)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrNoToken, err)
	}
	return tok, err
}

func (s SecretsTokenStore) SaveToken(account string, tok *oauth2.Token) error {
	return secrets.SaveToken(s.Store, account, tok)
}
