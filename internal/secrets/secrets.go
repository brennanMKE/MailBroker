// Package secrets keeps MailBroker's secrets (the database key and the Gmail
// OAuth tokens) out of files. On macOS they live in the login Keychain as
// generic passwords under the service "com.mailbroker"; tests use the
// in-memory store.
package secrets

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/oauth2"
)

// Service is the Keychain service every MailBroker secret is stored under.
const Service = "com.mailbroker"

// Names of the secrets MailBroker stores.
const (
	// DatabaseKeyName holds the 32-byte SQLCipher key.
	DatabaseKeyName = "database-key"
	// tokenPrefix is followed by the account's email address.
	tokenPrefix = "gmail-token/"
)

// DatabaseKeySize is the length in bytes of the SQLCipher key.
const DatabaseKeySize = 32

// ErrNotFound is returned by Store.Get when no secret has the given name.
var ErrNotFound = errors.New("secrets: not found")

// ErrUnsupported is returned by the Keychain store on platforms without a
// Keychain.
var ErrUnsupported = errors.New("secrets: Keychain is only available on macOS")

// Store holds named secrets.
type Store interface {
	// Get returns the secret, or ErrNotFound.
	Get(name string) ([]byte, error)
	// Set creates or replaces the secret.
	Set(name string, value []byte) error
	// Delete removes the secret. Deleting a missing secret is not an error.
	Delete(name string) error
}

// Memory is an in-memory Store for tests. The zero value is ready to use.
type Memory struct {
	mu sync.Mutex
	m  map[string][]byte
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{} }

func (s *Memory) Get(name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[name]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (s *Memory) Set(name string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string][]byte)
	}
	s.m[name] = append([]byte(nil), value...)
	return nil
}

func (s *Memory) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, name)
	return nil
}

// DatabaseKey returns the 32-byte database key, generating and storing a
// new random one on first use.
func DatabaseKey(s Store) ([]byte, error) {
	key, err := s.Get(DatabaseKeyName)
	switch {
	case err == nil:
		if len(key) != DatabaseKeySize {
			return nil, fmt.Errorf("secrets: stored database key is %d bytes, want %d", len(key), DatabaseKeySize)
		}
		return key, nil
	case !errors.Is(err, ErrNotFound):
		return nil, fmt.Errorf("secrets: read database key: %w", err)
	}
	key = make([]byte, DatabaseKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("secrets: generate database key: %w", err)
	}
	if err := s.Set(DatabaseKeyName, key); err != nil {
		return nil, fmt.Errorf("secrets: store database key: %w", err)
	}
	return key, nil
}

// TokenName is the secret name for an account's OAuth token:
// "gmail-token/<email>", with the email trimmed and lower-cased.
func TokenName(email string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	if e == "" {
		return "", errors.New("secrets: account email is empty")
	}
	return tokenPrefix + e, nil
}

// SaveToken stores an account's OAuth token as JSON.
func SaveToken(s Store, email string, tok *oauth2.Token) error {
	if tok == nil {
		return errors.New("secrets: token is nil")
	}
	name, err := TokenName(email)
	if err != nil {
		return err
	}
	b, err := json.Marshal(tok)
	if err != nil {
		return fmt.Errorf("secrets: encode token: %w", err)
	}
	return s.Set(name, b)
}

// LoadToken returns an account's OAuth token, or an error wrapping
// ErrNotFound if the account has never been connected.
func LoadToken(s Store, email string) (*oauth2.Token, error) {
	name, err := TokenName(email)
	if err != nil {
		return nil, err
	}
	b, err := s.Get(name)
	if err != nil {
		return nil, fmt.Errorf("secrets: load token for %s: %w", email, err)
	}
	var tok oauth2.Token
	if err := json.Unmarshal(b, &tok); err != nil {
		return nil, fmt.Errorf("secrets: decode token for %s: %w", email, err)
	}
	return &tok, nil
}

// DeleteToken removes an account's OAuth token.
func DeleteToken(s Store, email string) error {
	name, err := TokenName(email)
	if err != nil {
		return err
	}
	return s.Delete(name)
}
