package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// adminUser is the single WebAuthn user. Every passkey belongs to it.
type adminUser struct {
	id    []byte
	creds []webauthn.Credential
}

func (u *adminUser) WebAuthnID() []byte                         { return u.id }
func (u *adminUser) WebAuthnName() string                       { return "admin" }
func (u *adminUser) WebAuthnDisplayName() string                { return "MailBroker admin" }
func (u *adminUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// user loads the admin user with every stored credential.
func (a *Admin) user(ctx context.Context) (*adminUser, error) {
	keys, err := a.store.ListPasskeys(ctx)
	if err != nil {
		return nil, err
	}
	u := &adminUser{id: a.userID}
	for _, k := range keys {
		var c webauthn.Credential
		if err := json.Unmarshal(k.Credential, &c); err != nil {
			return nil, fmt.Errorf("admin: passkey %d: %w", k.ID, err)
		}
		u.creds = append(u.creds, c)
	}
	return u, nil
}

// Ceremony state: the WebAuthn challenge between a begin and a finish call,
// and the CSRF token for pages reachable without a session.

const (
	ceremonyTTL = 10 * time.Minute
	maxCeremony = 1024
)

type ceremonyKind string

const (
	kindSetup      ceremonyKind = "setup"
	kindLogin      ceremonyKind = "login"
	kindAddPasskey ceremonyKind = "add-passkey"
)

type ceremony struct {
	csrf    string
	expires time.Time
	// Set by a begin call and taken (once) by the finish call.
	kind      ceremonyKind
	data      *webauthn.SessionData
	name      string // passkey name being registered
	setupCode string // code accepted at setup begin, re-checked at finish
}

type ceremonyStore struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]*ceremony
}

func newCeremonyStore(now func() time.Time) *ceremonyStore {
	return &ceremonyStore{now: now, m: map[string]*ceremony{}}
}

// open returns the ceremony for id, creating a fresh one (with a new CSRF
// token) when id is unknown or expired. It returns the id in use.
func (s *ceremonyStore) open(id string) (string, *ceremony, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if c, ok := s.m[id]; ok && id != "" && now.Before(c.expires) {
		c.expires = now.Add(ceremonyTTL)
		return id, c, nil
	}
	if len(s.m) >= maxCeremony {
		for k, c := range s.m {
			if !now.Before(c.expires) {
				delete(s.m, k)
			}
		}
		if len(s.m) >= maxCeremony {
			return "", nil, fmt.Errorf("admin: too many sign-in attempts in progress")
		}
	}
	id = randomToken(32)
	c := &ceremony{csrf: randomToken(32), expires: now.Add(ceremonyTTL)}
	s.m[id] = c
	return id, c, nil
}

// get returns a live ceremony.
func (s *ceremonyStore) get(id string) (*ceremony, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[id]
	if !ok || !s.now().Before(c.expires) {
		return nil, false
	}
	return c, true
}

// begin records the challenge of a begin call.
func (s *ceremonyStore) begin(id string, kind ceremonyKind, data *webauthn.SessionData, name, code string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[id]
	if !ok || !s.now().Before(c.expires) {
		return false
	}
	c.kind, c.data, c.name, c.setupCode = kind, data, name, code
	return true
}

// put records a challenge under a caller-chosen id (a signed-in session's),
// replacing any earlier one.
func (s *ceremonyStore) put(id string, kind ceremonyKind, data *webauthn.SessionData, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[id] = &ceremony{expires: s.now().Add(ceremonyTTL), kind: kind, data: data, name: name}
}

// take removes and returns the pending challenge of kind, so a challenge can
// be answered only once.
func (s *ceremonyStore) take(id string, kind ceremonyKind) (ceremony, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[id]
	if !ok || !s.now().Before(c.expires) || c.kind != kind || c.data == nil {
		return ceremony{}, false
	}
	out := *c
	c.kind, c.data, c.name, c.setupCode = "", nil, "", ""
	return out, true
}

// drop forgets a ceremony (after sign-in).
func (s *ceremonyStore) drop(id string) {
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
}
