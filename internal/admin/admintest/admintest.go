// Package admintest helps tests use the web admin, which needs a login: a
// fake Authenticator that never shows a real Touch ID prompt, and Login
// helpers that go through the login page as a browser does and return the
// session cookie.
//
// It doesn't import internal/admin, so admin's own tests can use it.
package admintest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/brennanMKE/mailbroker/internal/localauth"
)

// SessionCookie is admin.SessionCookie.
const SessionCookie = "mb_admin"

// Authenticator is a fake admin.Authenticator. By default it approves
// every prompt. It records each prompt's reason.
type Authenticator struct {
	mu      sync.Mutex
	err     error
	reasons []string
	hold    chan struct{}
	started chan string
}

// Allow returns a fake that approves every prompt.
func Allow() *Authenticator { return &Authenticator{} }

// SetErr makes later prompts fail with err (nil approves).
func (f *Authenticator) SetErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

// Hold makes later prompts block until release is called (or their context
// ends). Each blocked prompt sends its reason on started.
func (f *Authenticator) Hold() (release func(), started <-chan string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hold := make(chan struct{})
	ch := make(chan string, 8)
	f.hold, f.started = hold, ch
	var once sync.Once
	return func() {
		once.Do(func() {
			close(hold)
			f.mu.Lock()
			f.hold, f.started = nil, nil
			f.mu.Unlock()
		})
	}, ch
}

// Reasons returns the reason of every prompt so far.
func (f *Authenticator) Reasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reasons...)
}

// Authenticate implements admin.Authenticator.
func (f *Authenticator) Authenticate(ctx context.Context, reason string) error {
	f.mu.Lock()
	f.reasons = append(f.reasons, reason)
	hold, started := f.hold, f.started
	f.mu.Unlock()
	if hold != nil {
		started <- reason
		select {
		case <-hold:
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", localauth.ErrCanceled, ctx.Err())
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Page is what the login page shows.
type Page struct {
	CSRF      string
	Challenge string
	Code      string
	Next      string
}

var (
	csrfRe      = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)">`)
	challengeRe = regexp.MustCompile(`name="challenge" value="([^"]+)"`)
	codeRe      = regexp.MustCompile(`data-login-code>([A-Z0-9]+)<`)
	nextRe      = regexp.MustCompile(`name="next" value="([^"]*)"`)
)

// ParseLoginPage reads the login page's CSRF token, challenge and code. It
// reports false if body isn't the login page.
func ParseLoginPage(body string) (Page, bool) {
	var p Page
	for _, f := range []struct {
		re  *regexp.Regexp
		dst *string
	}{{csrfRe, &p.CSRF}, {challengeRe, &p.Challenge}, {codeRe, &p.Code}, {nextRe, &p.Next}} {
		m := f.re.FindStringSubmatch(body)
		if m == nil {
			return p, false
		}
		*f.dst = m[1]
	}
	p.Next = strings.ReplaceAll(p.Next, "&#43;", "+")
	return p, true
}

// Login logs in to the admin served by h (the admin handler, or the admin
// port's whole handler) as a browser at http://<host> does, and returns the
// session cookie. The admin's Authenticator must approve (Allow).
func Login(t testing.TB, h http.Handler, host string) *http.Cookie {
	t.Helper()
	return login(t, "http://"+host, func(req *http.Request) *http.Response {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Result()
	})
}

// LoginClient logs c in to the admin at base (http://localhost:<port>).
// c needs a cookie jar; it then sends the session cookie on its own.
func LoginClient(t testing.TB, c *http.Client, base string) *http.Cookie {
	t.Helper()
	if c.Jar == nil {
		t.Fatal("admintest: LoginClient needs a client with a cookie jar")
	}
	nc := *c
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return login(t, base, func(req *http.Request) *http.Response {
		resp, err := nc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	})
}

func login(t testing.TB, base string, do func(*http.Request) *http.Response) *http.Cookie {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", base+"/admin/login", nil)
	req.RequestURI = ""
	req.Host = u.Host
	resp := do(req)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page, ok := ParseLoginPage(string(body))
	if resp.StatusCode != http.StatusOK || !ok {
		t.Fatalf("admintest: login page: %d\n%s", resp.StatusCode, body)
	}
	form := url.Values{"csrf": {page.CSRF}, "challenge": {page.Challenge}, "next": {"/admin/"}}
	req = httptest.NewRequest("POST", base+"/admin/login", strings.NewReader(form.Encode()))
	req.RequestURI = ""
	req.Host = u.Host
	req.Header.Set("Origin", base)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp = do(req)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admintest: login: %d\n%s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("admintest: login set no %s cookie", SessionCookie)
	return nil
}
