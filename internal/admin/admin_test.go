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

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/store"
)

const (
	testPort      = 8787
	testAgentPort = 8786
)

type testEnv struct {
	t     *testing.T
	store *store.Store
	admin *Admin
	srv   *httptest.Server
	auth  *admintest.Authenticator
	// noAuth starts the Admin with no Authenticator.
	noAuth bool
	mu     sync.Mutex
	clock  time.Time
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
	e := &testEnv{t: t, store: openStore(t), clock: time.Now(), auth: admintest.Allow()}
	e.start()
	return e
}

// start (re)creates the Admin on the env's store, like a server restart.
func (e *testEnv) start() {
	e.t.Helper()
	if e.srv != nil {
		e.srv.Close()
	}
	cfg := Config{Store: e.store, Port: testPort, AgentPort: testAgentPort, Now: e.now, Authenticator: e.auth}
	if e.noAuth {
		cfg.Authenticator = nil
	}
	a, err := New(context.Background(), cfg)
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

// browser is a cookie-keeping client that doesn't follow redirects. Like a
// real browser on the admin page, it sends the admin's Origin on writes.
type browser struct {
	e    *testEnv
	c    *http.Client
	csrf string
	// createdURL is where the last createKey was redirected to.
	createdURL string
}

func (e *testEnv) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e: e, c: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// open is a browser that has logged in (through the fake authenticator)
// and loaded the admin home page, so it holds the page's CSRF token.
func (e *testEnv) open() *browser {
	e.t.Helper()
	b := e.browser()
	b.login()
	wantStatus(e.t, "home", b.get("/admin/"), http.StatusOK)
	if b.csrf == "" {
		e.t.Fatal("home page has no CSRF token")
	}
	return b
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

// sessionCookie is the browser's session cookie value, "" if none.
func (b *browser) sessionCookie() string {
	u, _ := url.Parse(b.e.srv.URL + Prefix + "/")
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == SessionCookie {
			return c.Value
		}
	}
	return ""
}

// loginPage loads the login page and returns what it shows.
func (b *browser) loginPage(path string) admintest.Page {
	b.e.t.Helper()
	r := b.get(path)
	p, ok := admintest.ParseLoginPage(string(r.body))
	if r.status != http.StatusOK || !ok {
		b.e.t.Fatalf("login page %s: %d\n%s", path, r.status, r.body)
	}
	return p
}

// submitLogin clicks Unlock on a login page.
func (b *browser) submitLogin(p admintest.Page) resp {
	b.e.t.Helper()
	form := url.Values{"csrf": {p.CSRF}, "challenge": {p.Challenge}, "next": {p.Next}}
	return b.do("POST", "/admin/login", []byte(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

// login logs the browser in; the env's authenticator must approve.
func (b *browser) login() {
	b.e.t.Helper()
	r := b.submitLogin(b.loginPage("/admin/login"))
	if r.status != http.StatusSeeOther {
		b.e.t.Fatalf("login: %d\n%s", r.status, r.body)
	}
}

// do sends a request. Writes get Origin: the admin origin unless hdr sets
// "Origin" (an empty value sends none).
func (b *browser) do(method, path string, body []byte, hdr map[string]string) resp {
	b.e.t.Helper()
	req, err := http.NewRequest(method, b.e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		b.e.t.Fatal(err)
	}
	if !safeMethod(method) {
		req.Header.Set("Origin", b.e.admin.Origin())
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		if k == "Host" {
			req.Host = v
			continue
		}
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

// TestOriginRequiredOnWrites covers the browser-attack protection on
// writes: a cross-origin POST and a POST with no Origin (and no
// Sec-Fetch-Site) are refused even with the right CSRF token; same-origin
// POSTs, by Origin or by Sec-Fetch-Site, are accepted.
func TestOriginRequiredOnWrites(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	post := func(hdr map[string]string) resp {
		t.Helper()
		form := url.Values{"timezone": {"Asia/Tokyo"}, "csrf": {b.csrf}}
		h := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
		for k, v := range hdr {
			h[k] = v
		}
		return b.do("POST", "/admin/settings/timezone", []byte(form.Encode()), h)
	}
	refused := []struct {
		name string
		hdr  map[string]string
	}{
		{"cross-origin", map[string]string{"Origin": "http://evil.example"}},
		{"cross-origin with same-origin fetch metadata", map[string]string{"Origin": "http://evil.example", "Sec-Fetch-Site": "same-origin"}},
		{"another localhost port", map[string]string{"Origin": "http://localhost:9999"}},
		{"127.0.0.1 origin", map[string]string{"Origin": "http://127.0.0.1:8787"}},
		{"null origin", map[string]string{"Origin": "null"}},
		{"missing Origin", map[string]string{"Origin": ""}},
		{"missing Origin, cross-site fetch", map[string]string{"Origin": "", "Sec-Fetch-Site": "cross-site"}},
		{"missing Origin, same-site fetch", map[string]string{"Origin": "", "Sec-Fetch-Site": "same-site"}},
	}
	for _, tc := range refused {
		wantStatus(t, tc.name, post(tc.hdr), http.StatusForbidden)
	}
	if tz, _ := e.store.TimeZone(ctx); tz != "" {
		t.Fatalf("time zone changed to %q by a refused request", tz)
	}

	r := post(nil) // Origin: http://localhost:8787
	if r.status != http.StatusSeeOther {
		t.Fatalf("same-origin POST = %d; body %s", r.status, r.body)
	}
	if tz, _ := e.store.TimeZone(ctx); tz != "Asia/Tokyo" {
		t.Fatalf("time zone = %q after same-origin POST", tz)
	}
	r = post(map[string]string{"Origin": "", "Sec-Fetch-Site": "same-origin"})
	if r.status != http.StatusSeeOther {
		t.Fatalf("Sec-Fetch-Site same-origin POST = %d; body %s", r.status, r.body)
	}

	// JSON fetch writes are held to the same rule.
	r = b.do("POST", "/admin/accounts/1/switch-imap/test", []byte(`{}`), map[string]string{
		"Content-Type": "application/json", csrfHeader: b.csrf, "Origin": "http://evil.example"})
	wantStatus(t, "cross-origin fetch", r, http.StatusForbidden)

	// Reads need no Origin.
	wantStatus(t, "GET without Origin", b.get("/admin/settings"), http.StatusOK)
}

// TestLoopbackHostRequired blocks DNS rebinding: a page on evil.example
// that resolves to 127.0.0.1 still sends Host: evil.example.
func TestLoopbackHostRequired(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	for _, host := range []string{"evil.example", "evil.example:8787", "localhost.evil.example:8787", "10.0.0.1:8787"} {
		r := b.do("GET", "/admin/", nil, map[string]string{"Host": host})
		wantStatus(t, "Host "+host, r, http.StatusForbidden)
	}
	// The jar files the session cookie under the server's 127.0.0.1 URL,
	// so send it by hand with another Host.
	cookie := b.sessionCookie()
	for _, host := range []string{"localhost:8787", "127.0.0.1:8787", "[::1]:8787", "LOCALHOST:8787"} {
		r := b.do("GET", "/admin/", nil, map[string]string{"Host": host, "Cookie": SessionCookie + "=" + cookie})
		wantStatus(t, "Host "+host, r, http.StatusOK)
	}
}

func TestAgentKeyRefusedOnAdminRoutes(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	token := "mbk_" + randomToken(32)
	if _, err := e.store.CreateAgentKey(context.Background(), "agent", store.HashToken(token), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/admin/"}, {"GET", "/admin/keys"}, {"GET", "/admin/accounts/callback"},
		{"POST", "/admin/keys"}, {"POST", "/admin/accounts/1/switch-imap"}, {"GET", "/admin/static/admin.css"},
	} {
		for _, hdr := range []map[string]string{
			{"Authorization": "Bearer " + token, csrfHeader: b.csrf},
			{"X-API-Key": token, csrfHeader: b.csrf},
		} {
			r := b.do(tc.method, tc.path, []byte(`{}`), hdr)
			wantStatus(t, tc.method+" "+tc.path+" with agent key", r, http.StatusForbidden)
		}
	}
}

func TestCSRFRejection(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	good := b.csrf

	// Every page carries the same per-process token.
	other := e.open()
	other.get("/admin/keys")
	if other.csrf != good {
		t.Fatalf("CSRF token differs between pages: %q vs %q", other.csrf, good)
	}

	// fetch-style requests: X-CSRF-Token header.
	for _, tok := range []string{"", "wrong", good + "x"} {
		r := b.do("POST", "/admin/accounts/1/switch-imap/test", []byte(`{}`), map[string]string{csrfHeader: tok})
		wantStatus(t, "connect with CSRF "+tok, r, http.StatusForbidden)
	}
	// Past the CSRF check, the switch test says IMAP isn't enabled.
	wantStatus(t, "switch test with CSRF", b.post("/admin/accounts/1/switch-imap/test", map[string]string{}), http.StatusServiceUnavailable)

	// Form posts: the csrf field.
	form := func(v url.Values) resp {
		return b.do("POST", "/admin/settings/timezone", []byte(v.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	}
	wantStatus(t, "form without CSRF", form(url.Values{"timezone": {"UTC"}}), http.StatusForbidden)
	wantStatus(t, "form with wrong CSRF", form(url.Values{"timezone": {"UTC"}, "csrf": {"nope"}}), http.StatusForbidden)
	if r := form(url.Values{"timezone": {"UTC"}, "csrf": {good}}); r.status != http.StatusSeeOther {
		t.Fatalf("form with CSRF = %d; body %s", r.status, r.body)
	}

	// A restart makes a new secret, so the old token stops working (and
	// logs everyone out).
	e.start()
	b.login()
	wantStatus(t, "old token after restart", form(url.Values{"timezone": {"UTC"}, "csrf": {good}}), http.StatusForbidden)
	b.get("/admin/")
	if b.csrf == good || b.csrf == "" {
		t.Fatalf("token after restart = %q (was %q)", b.csrf, good)
	}
	if r := form(url.Values{"timezone": {"UTC"}, "csrf": {b.csrf}}); r.status != http.StatusSeeOther {
		t.Fatalf("form with new CSRF = %d", r.status)
	}
}

func TestNewRejectsBadPorts(t *testing.T) {
	st := openStore(t)
	for _, cfg := range []Config{
		{Store: st, Port: 0, AgentPort: 8025},
		{Store: st, Port: 8026, AgentPort: 0},
		{Store: st, Port: 8025, AgentPort: 8025},
		{Store: st, Port: 70000, AgentPort: 8025},
	} {
		if _, err := New(context.Background(), cfg); err == nil {
			t.Errorf("New(%d, agent %d) succeeded", cfg.Port, cfg.AgentPort)
		}
	}
}

func TestRouterAndLayout(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	r := b.get("/admin/keys")
	body := string(r.body)
	for _, want := range []string{`href="/admin/static/admin.css"`, `class="active" aria-current="page">Agent keys`, `name="csrf" value="` + b.csrf + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("keys page lacks %q", want)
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
	js := b.get("/admin/static/admin.js")
	wantStatus(t, "static js", js, http.StatusOK)
	if s := string(js.body); !strings.Contains(s, "data-imap-form") || strings.Contains(s, "navigator.credentials") || strings.Contains(s, "json-redirect") {
		t.Error("admin.js should keep the IMAP test button and drop the passkey ceremonies and the OAuth redirect")
	}
	defer func() {
		if recover() == nil {
			t.Error("route outside /admin/ did not panic")
		}
	}()
	(&Router{a: e.admin, mux: http.NewServeMux()}).Page("GET /api/x", nil)
}
