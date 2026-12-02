package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

const testPort = 8787

type testEnv struct {
	t     *testing.T
	store *store.Store
	admin *Admin
	srv   *httptest.Server
	mu    sync.Mutex
	clock time.Time
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	key := make([]byte, store.KeySize)
	rand.Read(key)
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mb.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	e := &testEnv{t: t, store: openStore(t), clock: time.Now()}
	e.start()
	return e
}

// start (re)creates the Admin on the env's store, like a server restart.
func (e *testEnv) start() {
	e.t.Helper()
	if e.srv != nil {
		e.srv.Close()
	}
	a, err := New(context.Background(), Config{Store: e.store, Port: testPort, Now: e.now})
	if err != nil {
		e.t.Fatal(err)
	}
	e.admin = a
	mux := http.NewServeMux()
	mux.Handle("/admin/", a)
	e.srv = httptest.NewServer(mux)
	e.t.Cleanup(e.srv.Close)
}

func (e *testEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.clock
}

func (e *testEnv) advance(d time.Duration) {
	e.mu.Lock()
	e.clock = e.clock.Add(d)
	e.mu.Unlock()
}

// browser is a cookie-keeping client that doesn't follow redirects.
type browser struct {
	e    *testEnv
	c    *http.Client
	csrf string
}

func (e *testEnv) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e: e, c: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (b *browser) do(method, path string, body []byte, hdr map[string]string) resp {
	b.e.t.Helper()
	req, err := http.NewRequest(method, b.e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		b.e.t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer r.Body.Close()
	data, _ := io.ReadAll(r.Body)
	return resp{r.StatusCode, r.Header, data}
}

var csrfMeta = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)">`)

// get loads a page and remembers its CSRF token.
func (b *browser) get(path string) resp {
	b.e.t.Helper()
	r := b.do("GET", path, nil, nil)
	if m := csrfMeta.FindSubmatch(r.body); m != nil {
		b.csrf = string(m[1])
	}
	return r
}

// post sends JSON with the remembered CSRF token.
func (b *browser) post(path string, v any) resp {
	b.e.t.Helper()
	var body []byte
	switch x := v.(type) {
	case []byte:
		body = x
	default:
		body, _ = json.Marshal(v)
	}
	return b.do("POST", path, body, map[string]string{"Content-Type": "application/json", csrfHeader: b.csrf})
}

func wantStatus(t *testing.T, what string, r resp, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s: status %d, want %d; body %s", what, r.status, status, r.body)
	}
}

func wantRedirect(t *testing.T, what string, r resp, to string) {
	t.Helper()
	if r.status != http.StatusSeeOther || r.header.Get("Location") != to {
		t.Fatalf("%s: %d to %q, want 303 to %q", what, r.status, r.header.Get("Location"), to)
	}
}

// setup registers the first passkey through the setup page and returns the
// signed-in browser and its authenticator.
func (e *testEnv) setup() (*browser, *fakeAuthenticator) {
	e.t.Helper()
	code, ok := e.admin.SetupCode()
	if !ok {
		e.t.Fatal("no setup code")
	}
	b := e.browser()
	wantStatus(e.t, "setup page", b.get("/admin/setup"), http.StatusOK)
	opts := b.post("/admin/setup/begin", map[string]string{"code": code, "name": "Laptop"})
	wantStatus(e.t, "setup begin", opts, http.StatusOK)
	fa := newFakeAuthenticator(e.t, e.admin.Origin())
	wantStatus(e.t, "setup finish", b.post("/admin/setup/finish", fa.register(e.t, opts.body)), http.StatusOK)
	wantStatus(e.t, "home after setup", b.get("/admin/"), http.StatusOK)
	return b, fa
}

func TestSetupCodeLifecycle(t *testing.T) {
	e := newEnv(t)
	code, ok := e.admin.SetupCode()
	if !ok || !regexp.MustCompile(`^[A-Z2-9]{4}(-[A-Z2-9]{4}){3}$`).MatchString(code) {
		t.Fatalf("SetupCode = %q, %v", code, ok)
	}
	var out bytes.Buffer
	if printed, err := e.admin.PrintSetupCode(&out); !printed || err != nil || !strings.Contains(out.String(), code) ||
		!strings.Contains(out.String(), "http://localhost:8787/admin/setup") {
		t.Fatalf("PrintSetupCode = %v, %v: %q", printed, err, out.String())
	}

	// Signed out with no passkey: sign-in sends you to setup.
	b := e.browser()
	wantRedirect(t, "login with no passkey", b.get("/admin/login"), "/admin/setup")
	wantStatus(t, "setup page", b.get("/admin/setup"), http.StatusOK)

	// A wrong code is refused; begin alone doesn't use the right one up.
	wantStatus(t, "wrong code", b.post("/admin/setup/begin", map[string]string{"code": "AAAA-BBBB-CCCC-DDDD"}), http.StatusForbidden)
	wantStatus(t, "right code, lower case", b.post("/admin/setup/begin", map[string]string{"code": strings.ToLower(code)}), http.StatusOK)
	if _, ok := e.admin.SetupCode(); !ok {
		t.Fatal("begin used up the setup code")
	}
	// Finishing without having begun this ceremony fails.
	other := e.browser()
	other.get("/admin/setup")
	fa := newFakeAuthenticator(t, e.admin.Origin())
	wantStatus(t, "finish without begin", other.post("/admin/setup/finish", []byte(`{}`)), http.StatusBadRequest)

	// Register the first passkey.
	opts := b.post("/admin/setup/begin", map[string]string{"code": code, "name": "Laptop"})
	wantStatus(t, "setup begin", opts, http.StatusOK)
	wantStatus(t, "setup finish", b.post("/admin/setup/finish", fa.register(t, opts.body)), http.StatusOK)

	// The code is gone, and isn't printed again.
	if c, ok := e.admin.SetupCode(); ok {
		t.Fatalf("setup code %q still valid after use", c)
	}
	out.Reset()
	if printed, _ := e.admin.PrintSetupCode(&out); printed || out.Len() != 0 {
		t.Fatalf("PrintSetupCode after use printed %q", out.String())
	}
	keys, err := e.store.ListPasskeys(context.Background())
	if err != nil || len(keys) != 1 || keys[0].Name != "Laptop" {
		t.Fatalf("passkeys = %+v, %v", keys, err)
	}

	// Reusing the code from another browser fails; setup now points to sign-in.
	c2 := e.browser()
	wantRedirect(t, "setup page after setup", c2.get("/admin/setup"), "/admin/login")
	c2.get("/admin/login")
	wantStatus(t, "reuse code", c2.post("/admin/setup/begin", map[string]string{"code": code}), http.StatusConflict)

	// A restart with a passkey registered makes no new code.
	e.start()
	if _, ok := e.admin.SetupCode(); ok {
		t.Fatal("restart with a passkey created a setup code")
	}
}

func TestSetupCodeConcurrentFinishUsesCodeOnce(t *testing.T) {
	e := newEnv(t)
	code, _ := e.admin.SetupCode()
	b1, b2 := e.browser(), e.browser()
	b1.get("/admin/setup")
	b2.get("/admin/setup")
	o1 := b1.post("/admin/setup/begin", map[string]string{"code": code})
	o2 := b2.post("/admin/setup/begin", map[string]string{"code": code})
	wantStatus(t, "begin 1", o1, http.StatusOK)
	wantStatus(t, "begin 2", o2, http.StatusOK)
	f1, f2 := newFakeAuthenticator(t, e.admin.Origin()), newFakeAuthenticator(t, e.admin.Origin())
	wantStatus(t, "finish 1", b1.post("/admin/setup/finish", f1.register(t, o1.body)), http.StatusOK)
	wantStatus(t, "finish 2", b2.post("/admin/setup/finish", f2.register(t, o2.body)), http.StatusForbidden)
	if n, _ := e.store.CountPasskeys(context.Background()); n != 1 {
		t.Fatalf("%d passkeys registered, want 1", n)
	}
	wantRedirect(t, "second browser not signed in", b2.get("/admin/"), "/admin/login")
}

func TestSetupCodeInvalidatedAfterTooManyFailures(t *testing.T) {
	e := newEnv(t)
	code, _ := e.admin.SetupCode()
	b := e.browser()
	b.get("/admin/setup")
	for i := 0; i < maxSetupFailures; i++ {
		wantStatus(t, "wrong code", b.post("/admin/setup/begin", map[string]string{"code": "WRONG"}), http.StatusForbidden)
	}
	if _, ok := e.admin.SetupCode(); ok {
		t.Fatal("setup code still valid after too many failures")
	}
	wantStatus(t, "right code after lockout", b.post("/admin/setup/begin", map[string]string{"code": code}), http.StatusForbidden)
}

func TestSessionRequiredOnAdminRoutes(t *testing.T) {
	e := newEnv(t)
	signedIn, _ := e.setup()

	anon := e.browser()
	for _, p := range []string{"/admin/", "/admin/passkeys"} {
		wantRedirect(t, "GET "+p, anon.get(p), "/admin/login")
	}
	for _, p := range []string{"/admin/passkeys/begin", "/admin/passkeys/finish", "/admin/logout"} {
		wantStatus(t, "POST "+p, anon.post(p, map[string]string{}), http.StatusUnauthorized)
	}
	// Later passkeys need a session: signed out, setup is closed too.
	anon.get("/admin/login")
	wantStatus(t, "setup begin when set up", anon.post("/admin/setup/begin", map[string]string{"code": "x"}), http.StatusConflict)

	wantStatus(t, "signed-in passkeys page", signedIn.get("/admin/passkeys"), http.StatusOK)
	wantRedirect(t, "login when signed in", signedIn.get("/admin/login"), "/admin/")

	// Sessions expire.
	e.advance(DefaultSessionTTL + time.Minute)
	wantRedirect(t, "expired session", signedIn.get("/admin/"), "/admin/login")
}

func TestSessionCookieAttributes(t *testing.T) {
	e := newEnv(t)
	code, _ := e.admin.SetupCode()
	b := e.browser()
	b.get("/admin/setup")
	opts := b.post("/admin/setup/begin", map[string]string{"code": code})
	fa := newFakeAuthenticator(t, e.admin.Origin())
	r := b.post("/admin/setup/finish", fa.register(t, opts.body))
	wantStatus(t, "finish", r, http.StatusOK)
	var found bool
	for _, line := range r.header.Values("Set-Cookie") {
		if !strings.HasPrefix(line, sessionCookie+"=") {
			continue
		}
		found = true
		for _, attr := range []string{"HttpOnly", "SameSite=Strict", "Path=/admin", "Expires=", "Max-Age="} {
			if !strings.Contains(line, attr) {
				t.Errorf("session cookie %q lacks %s", line, attr)
			}
		}
	}
	if !found {
		t.Fatal("no session cookie set")
	}
}

func TestAgentKeyRefusedOnAdminRoutes(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	token := "mbk_" + randomToken(32)
	if _, err := e.store.CreateAgentKey(context.Background(), "agent", store.HashToken(token), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/admin/"}, {"GET", "/admin/passkeys"}, {"GET", "/admin/login"}, {"GET", "/admin/setup"},
		{"POST", "/admin/passkeys/begin"}, {"POST", "/admin/login/begin"}, {"GET", "/admin/static/admin.css"},
	} {
		// Even alongside a valid session cookie, a key marks the caller as an agent.
		for _, hdr := range []map[string]string{
			{"Authorization": "Bearer " + token, csrfHeader: b.csrf},
			{"X-API-Key": token, csrfHeader: b.csrf},
		} {
			r := b.do(tc.method, tc.path, []byte(`{}`), hdr)
			wantStatus(t, tc.method+" "+tc.path+" with agent key", r, http.StatusForbidden)
		}
	}
	// And without a session, a key gets nowhere either.
	anon := e.browser()
	r := anon.do("GET", "/admin/", nil, map[string]string{"Authorization": "Bearer " + token})
	wantStatus(t, "agent key alone", r, http.StatusForbidden)
}

func TestCSRFRejection(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	good := b.csrf
	if good == "" {
		t.Fatal("signed-in page has no CSRF token")
	}

	// fetch-style requests: X-CSRF-Token header.
	for _, tok := range []string{"", "wrong", good + "x"} {
		r := b.do("POST", "/admin/passkeys/begin", []byte(`{}`), map[string]string{csrfHeader: tok})
		wantStatus(t, "passkeys/begin with CSRF "+tok, r, http.StatusForbidden)
	}
	wantStatus(t, "passkeys/begin with CSRF", b.post("/admin/passkeys/begin", map[string]string{"name": "x"}), http.StatusOK)

	// Cross-origin writes are refused even with the token.
	r := b.do("POST", "/admin/passkeys/begin", []byte(`{}`), map[string]string{csrfHeader: good, "Origin": "http://evil.example"})
	wantStatus(t, "cross-origin", r, http.StatusForbidden)

	// Form posts: the csrf field.
	form := func(v url.Values) resp {
		return b.do("POST", "/admin/logout", []byte(v.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	}
	wantStatus(t, "logout without CSRF", form(url.Values{}), http.StatusForbidden)
	wantStatus(t, "logout with wrong CSRF", form(url.Values{"csrf": {"nope"}}), http.StatusForbidden)
	wantStatus(t, "still signed in", b.get("/admin/"), http.StatusOK)
	wantRedirect(t, "logout", form(url.Values{"csrf": {good}}), "/admin/login")
	wantRedirect(t, "signed out", b.get("/admin/"), "/admin/login")

	// Signed-out ceremony endpoints need the sign-in page's token.
	anon := e.browser()
	wantStatus(t, "login/begin with no page", anon.post("/admin/login/begin", map[string]string{}), http.StatusForbidden)
	anon.get("/admin/login")
	r = anon.do("POST", "/admin/login/begin", []byte(`{}`), map[string]string{csrfHeader: "wrong"})
	wantStatus(t, "login/begin wrong token", r, http.StatusForbidden)
	wantStatus(t, "login/begin", anon.post("/admin/login/begin", map[string]string{}), http.StatusOK)
}

func TestLoginAndAddPasskey(t *testing.T) {
	e := newEnv(t)
	_, fa := e.setup()
	ctx := context.Background()

	// Sign in from a new browser with the registered passkey.
	b := e.browser()
	wantStatus(t, "login page", b.get("/admin/login"), http.StatusOK)
	opts := b.post("/admin/login/begin", map[string]string{})
	wantStatus(t, "login begin", opts, http.StatusOK)
	wantStatus(t, "login finish", b.post("/admin/login/finish", fa.login(t, opts.body)), http.StatusOK)
	wantStatus(t, "home", b.get("/admin/"), http.StatusOK)
	keys, _ := e.store.ListPasskeys(ctx)
	if len(keys) != 1 || keys[0].LastUsed == nil {
		t.Fatalf("passkey not marked used: %+v", keys)
	}

	// A replayed assertion is refused: the challenge was used up.
	replay := e.browser()
	replay.get("/admin/login")
	wantStatus(t, "replayed finish", replay.post("/admin/login/finish", fa.login(t, opts.body)), http.StatusBadRequest)

	// A passkey that isn't registered can't sign in.
	stranger := newFakeAuthenticator(t, e.admin.Origin())
	stranger.userID = fa.userID
	s := e.browser()
	s.get("/admin/login")
	o := s.post("/admin/login/begin", map[string]string{})
	wantStatus(t, "unknown passkey", s.post("/admin/login/finish", stranger.login(t, o.body)), http.StatusForbidden)
	wantRedirect(t, "unknown passkey not signed in", s.get("/admin/"), "/admin/login")

	// Add a second passkey from the signed-in session, then sign in with it.
	b.get("/admin/passkeys")
	add := b.post("/admin/passkeys/begin", map[string]string{"name": "Phone"})
	wantStatus(t, "add begin", add, http.StatusOK)
	if !strings.Contains(string(add.body), b64.EncodeToString(fa.credID)) {
		t.Errorf("registration options don't exclude the existing passkey: %s", add.body)
	}
	phone := newFakeAuthenticator(t, e.admin.Origin())
	wantStatus(t, "add finish", b.post("/admin/passkeys/finish", phone.register(t, add.body)), http.StatusOK)
	if n, _ := e.store.CountPasskeys(ctx); n != 2 {
		t.Fatalf("%d passkeys, want 2", n)
	}
	if page := b.get("/admin/passkeys"); !strings.Contains(string(page.body), "Phone") {
		t.Fatalf("passkeys page lacks the new passkey: %s", page.body)
	}
	p := e.browser()
	p.get("/admin/login")
	o = p.post("/admin/login/begin", map[string]string{})
	wantStatus(t, "phone login", p.post("/admin/login/finish", phone.login(t, o.body)), http.StatusOK)

	// Sign-ins and registrations are in the audit log.
	audit, _ := e.store.ListAudit(ctx, 0, 0)
	var actions []string
	for _, a := range audit {
		actions = append(actions, a.Action)
	}
	if got := strings.Join(actions, ","); got != "admin.signin,admin.passkey.register,admin.signin,admin.passkey.register" {
		t.Errorf("audit actions = %s", got)
	}
}

func TestRouterAndLayout(t *testing.T) {
	e := newEnv(t)
	b, _ := e.setup()
	r := b.get("/admin/passkeys")
	body := string(r.body)
	for _, want := range []string{`href="/admin/static/admin.css"`, `class="active" aria-current="page">Passkeys`, `name="csrf" value="` + b.csrf + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("passkeys page lacks %q", want)
		}
	}
	for _, h := range []string{"Content-Security-Policy", "X-Frame-Options"} {
		if r.header.Get(h) == "" {
			t.Errorf("missing %s header", h)
		}
	}
	css := b.get("/admin/static/admin.css")
	wantStatus(t, "static css", css, http.StatusOK)
	if !strings.Contains(string(css.body), "#0E2A33") {
		t.Error("admin.css lacks the palette")
	}
	defer func() {
		if recover() == nil {
			t.Error("route outside /admin/ did not panic")
		}
	}()
	(&Router{a: e.admin, mux: http.NewServeMux()}).Page("GET /api/x", nil)
}
