// Package gmailsrc talks to Gmail with the gmail.readonly scope: it can
// search and read mail, but Google refuses sending, modifying or deleting
// with this token.
package gmailsrc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// Scope is the only permission MailBroker asks for: read-only access to
// messages, including search and bodies. No send, no modify, no delete.
// Tokens granted for the older gmail.metadata scope must be re-authorized.
const Scope = gmail.GmailReadonlyScope

func OAuthConfig(credentialsFile string) (*oauth2.Config, error) {
	b, err := os.ReadFile(credentialsFile)
	if err != nil {
		return nil, fmt.Errorf("read OAuth client file: %w", err)
	}
	return google.ConfigFromJSON(b, Scope)
}

// Authorize runs the browser consent flow on a loopback redirect and saves
// the resulting token to tokenFile.
func Authorize(ctx context.Context, cfg *oauth2.Config, tokenFile string) error {
	tok, err := authorize(ctx, cfg)
	if err != nil {
		return err
	}
	return saveToken(tokenFile, tok)
}

// AuthorizeAccount runs the same loopback and PKCE consent flow, asks Gmail
// which account was authorized, and saves the token in store under that
// account's email address, which it returns.
func AuthorizeAccount(ctx context.Context, cfg *oauth2.Config, store TokenStore, opts ...option.ClientOption) (string, error) {
	tok, err := authorize(ctx, cfg)
	if err != nil {
		return "", err
	}
	svcOpts := append([]option.ClientOption{option.WithTokenSource(cfg.TokenSource(ctx, tok))}, opts...)
	svc, err := gmail.NewService(ctx, svcOpts...)
	if err != nil {
		return "", err
	}
	p, err := NewClient(svc).Profile(ctx)
	if err != nil {
		return "", err
	}
	if err := store.SaveToken(p.EmailAddress, tok); err != nil {
		return "", err
	}
	return p.EmailAddress, nil
}

func authorize(ctx context.Context, cfg *oauth2.Config) (*oauth2.Token, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	cfg.RedirectURL = fmt.Sprintf("http://%s/callback", ln.Addr())

	stateBytes := make([]byte, 16)
	rand.Read(stateBytes)
	state := hex.EncodeToString(stateBytes)
	verifier := oauth2.GenerateVerifier()

	url := cfg.AuthCodeURL(state,
		oauth2.AccessTypeOffline,
		oauth2.S256ChallengeOption(verifier),
		oauth2.ApprovalForce) // always issue a refresh token

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.FormValue("state") != state:
			http.Error(w, "state mismatch", http.StatusBadRequest)
			errCh <- errors.New("OAuth state mismatch")
		case r.FormValue("error") != "":
			http.Error(w, r.FormValue("error"), http.StatusBadRequest)
			errCh <- fmt.Errorf("authorization denied: %s", r.FormValue("error"))
		default:
			fmt.Fprintln(w, "MailBroker is authorized. You can close this tab.")
			codeCh <- r.FormValue("code")
		}
	})}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())

	fmt.Printf("Open this URL in your browser and approve access:\n\n%s\n\nWaiting...\n", url)

	var code string
	select {
	case code = <-codeCh:
	case err := <-errCh:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	tok, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("exchange code: %w", err)
	}
	return tok, nil
}

// NewService builds a Gmail client from the saved token, persisting refreshes.
func NewService(ctx context.Context, cfg *oauth2.Config, tokenFile string) (*gmail.Service, error) {
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("no token at %s: run `mailbroker auth` first", tokenFile)
	}
	tok := &oauth2.Token{}
	if err := json.Unmarshal(b, tok); err != nil {
		return nil, err
	}
	save := func(t *oauth2.Token) error { return saveToken(tokenFile, t) }
	return newService(ctx, cfg, tok, save)
}

// NewAccountService builds a Gmail service for account from the token in
// store, writing refreshed tokens back to store. opts are appended to the
// service options (tests use them to point at a fake Gmail server).
func NewAccountService(ctx context.Context, cfg *oauth2.Config, store TokenStore, account string, opts ...option.ClientOption) (*gmail.Service, error) {
	tok, err := store.LoadToken(account)
	if err != nil {
		return nil, err
	}
	save := func(t *oauth2.Token) error { return store.SaveToken(account, t) }
	return newService(ctx, cfg, tok, save, opts...)
}

// NewAccountClient is NewAccountService wrapped in a Client.
func NewAccountClient(ctx context.Context, cfg *oauth2.Config, store TokenStore, account string, opts ...option.ClientOption) (Client, error) {
	svc, err := NewAccountService(ctx, cfg, store, account, opts...)
	if err != nil {
		return nil, err
	}
	return NewClient(svc), nil
}

func newService(ctx context.Context, cfg *oauth2.Config, tok *oauth2.Token, save func(*oauth2.Token) error, opts ...option.ClientOption) (*gmail.Service, error) {
	ts := &savingSource{base: cfg.TokenSource(ctx, tok), save: save, last: tok.AccessToken}
	svcOpts := append([]option.ClientOption{option.WithTokenSource(oauth2.ReuseTokenSource(tok, ts))}, opts...)
	return gmail.NewService(ctx, svcOpts...)
}

// savingSource persists a token whenever the underlying source refreshes it.
type savingSource struct {
	base oauth2.TokenSource
	save func(*oauth2.Token) error
	mu   sync.Mutex
	last string
}

func (s *savingSource) Token() (*oauth2.Token, error) {
	t, err := s.base.Token()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.AccessToken != s.last {
		s.last = t.AccessToken
		_ = s.save(t)
	}
	return t, nil
}

func saveToken(path string, tok *oauth2.Token) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}
