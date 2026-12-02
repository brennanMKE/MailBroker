// Package gmailsrc talks to Gmail with the gmail.metadata scope only:
// Google itself refuses message bodies and sending with this token.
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

// Scope is the only permission MailBroker asks for: labels and headers,
// no bodies, no attachments, no send, no modify.
const Scope = gmail.GmailMetadataScope

func OAuthConfig(credentialsFile string) (*oauth2.Config, error) {
	b, err := os.ReadFile(credentialsFile)
	if err != nil {
		return nil, fmt.Errorf("read OAuth client file: %w", err)
	}
	return google.ConfigFromJSON(b, Scope)
}

// Authorize runs the browser consent flow on a loopback redirect and saves
// the resulting token.
func Authorize(ctx context.Context, cfg *oauth2.Config, tokenFile string) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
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
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	tok, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("exchange code: %w", err)
	}
	return saveToken(tokenFile, tok)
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
	ts := &savingSource{base: cfg.TokenSource(ctx, tok), file: tokenFile, last: tok.AccessToken}
	return gmail.NewService(ctx, option.WithTokenSource(oauth2.ReuseTokenSource(tok, ts)))
}

type savingSource struct {
	base oauth2.TokenSource
	file string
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
		_ = saveToken(s.file, t)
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
