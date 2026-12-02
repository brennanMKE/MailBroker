// Package gmailsrc talks to Gmail with the gmail.readonly scope: it can
// search and read mail, but Google refuses sending, modifying or deleting
// with this token.
package gmailsrc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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

// AuthorizeAccount runs the consent flow on its own loopback listener (for
// command-line use), asks Gmail which account was authorized, and saves the
// token in store under that account's email address, which it returns. The
// web admin uses AuthFlow instead, so the redirect lands on the running
// server.
func AuthorizeAccount(ctx context.Context, cfg *oauth2.Config, store TokenStore, opts ...option.ClientOption) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	flow, err := NewAuthFlow(fmt.Sprintf("http://%s/callback", ln.Addr()))
	if err != nil {
		ln.Close()
		return "", err
	}

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.FormValue("state") != flow.State:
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

	fmt.Printf("Open this URL in your browser and approve access:\n\n%s\n\nWaiting...\n", flow.AuthCodeURL(cfg, ""))

	var code string
	select {
	case code = <-codeCh:
	case err := <-errCh:
		return "", err
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return flow.Finish(ctx, cfg, code, store, opts...)
}

// AuthFlow is one browser consent in progress: the OAuth state, the PKCE
// verifier and the loopback redirect URL Google sends the browser back to.
// Keep it server-side between AuthCodeURL and Finish; only State travels
// through the browser.
type AuthFlow struct {
	State       string
	Verifier    string
	RedirectURL string
}

// NewAuthFlow starts a consent flow whose redirect goes to redirectURL, a
// loopback URL on the server that will receive the callback.
func NewAuthFlow(redirectURL string) (*AuthFlow, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return &AuthFlow{
		State:       base64.RawURLEncoding.EncodeToString(b),
		Verifier:    oauth2.GenerateVerifier(),
		RedirectURL: redirectURL,
	}, nil
}

func (f *AuthFlow) config(cfg *oauth2.Config) *oauth2.Config {
	c := *cfg
	c.RedirectURL = f.RedirectURL
	return &c
}

// AuthCodeURL is Google's consent page for this flow: offline access, the
// PKCE S256 challenge, and ApprovalForce so a refresh token is always
// issued. loginHint, if set, preselects the account (for reconnecting).
func (f *AuthFlow) AuthCodeURL(cfg *oauth2.Config, loginHint string) string {
	opts := []oauth2.AuthCodeOption{
		oauth2.AccessTypeOffline,
		oauth2.S256ChallengeOption(f.Verifier),
		oauth2.ApprovalForce,
	}
	if loginHint != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", loginHint))
	}
	return f.config(cfg).AuthCodeURL(f.State, opts...)
}

// Finish exchanges the authorization code (with the PKCE verifier), asks
// Gmail which account was authorized (users.getProfile), and saves the
// token in store under that email address, which it returns. opts are
// appended to the Gmail service options (tests point them at a fake).
func (f *AuthFlow) Finish(ctx context.Context, cfg *oauth2.Config, code string, store TokenStore, opts ...option.ClientOption) (string, error) {
	if code == "" {
		return "", errors.New("no authorization code")
	}
	c := f.config(cfg)
	tok, err := c.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return "", fmt.Errorf("exchange code: %w", err)
	}
	svcOpts := append([]option.ClientOption{option.WithTokenSource(c.TokenSource(ctx, tok))}, opts...)
	svc, err := gmail.NewService(ctx, svcOpts...)
	if err != nil {
		return "", err
	}
	p, err := NewClient(svc).Profile(ctx)
	if err != nil {
		return "", err
	}
	if p.EmailAddress == "" {
		return "", errors.New("Gmail returned no email address for the account")
	}
	if err := store.SaveToken(p.EmailAddress, tok); err != nil {
		return "", err
	}
	return p.EmailAddress, nil
}

// NewService builds a Gmail client from the saved token, persisting refreshes.
func NewService(ctx context.Context, cfg *oauth2.Config, tokenFile string) (*gmail.Service, error) {
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("no token at %s: connect Gmail on the Accounts page of the web admin", tokenFile)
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
