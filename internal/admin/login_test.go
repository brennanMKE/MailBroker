package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/admin/admintest"
	"github.com/brennanMKE/mailbroker/internal/localauth"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func cookiesOf(r resp) []*http.Cookie { return (&http.Response{Header: r.header}).Cookies() }

func sessionCookieOf(r resp) *http.Cookie {
	for _, c := range cookiesOf(r) {
		if c.Name == SessionCookie {
			return c
		}
	}
	return nil
}

// loginAudits returns the outcomes of the admin.login audit entries, oldest
// first.
func loginAudits(t *testing.T, e *testEnv) []string {
	t.Helper()
	entries, err := e.store.ListAudit(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action == "admin.login" {
			out = append(out, entries[i].Outcome)
		}
	}
	return out
}

func wantAudits(t *testing.T, e *testEnv, want ...string) {
	t.Helper()
	if got := loginAudits(t, e); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("admin.login audits = %v, want %v", got, want)
	}
}

// TestLoginSuccess: a page needs a session; the login page shows a code,
// the prompt's reason shows the same code, and approving sets the session
// cookie and returns to the page first asked for.
func TestLoginSuccess(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	r := b.get("/admin/keys?x=1")
	wantRedirect(t, "keys without a session", r, "/admin/login?next=%2Fadmin%2Fkeys%3Fx%3D1")
	if strings.Contains(string(r.body), "Agent keys") {
		t.Fatal("redirect body leaks the page")
	}

	p := b.loginPage(r.header.Get("Location"))
	if len(p.Code) != loginCodeLen || p.Next != "/admin/keys?x=1" {
		t.Fatalf("login page = %+v", p)
	}
	lp := b.get("/admin/login")
	for _, want := range []string{"Unlock with Touch ID", "Only approve it if it shows the code above"} {
		if !strings.Contains(string(lp.body), want) {
			t.Errorf("login page lacks %q", want)
		}
	}
	if strings.Contains(string(lp.body), "<nav>") || strings.Contains(string(lp.body), "Log out") {
		t.Error("login page shows the nav or Log out")
	}

	r = b.submitLogin(p)
	wantRedirect(t, "login", r, "/admin/keys?x=1")
	reasons := e.auth.Reasons()
	want := "open the MailBroker admin. Only approve if you just clicked Unlock in your browser and this code matches: " + p.Code
	if len(reasons) != 1 || reasons[len(reasons)-1] != want {
		t.Fatalf("prompt reasons = %q, want %q", reasons, want)
	}

	// Cookie attributes.
	c := sessionCookieOf(r)
	if c == nil {
		t.Fatalf("no %s cookie: %v", SessionCookie, r.header.Values("Set-Cookie"))
	}
	raw := strings.Join(r.header.Values("Set-Cookie"), "; ")
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/admin" || c.Secure ||
		c.MaxAge != int((8*time.Hour)/time.Second) || len(c.Value) < 43 || strings.Contains(raw, "Domain=") {
		t.Fatalf("session cookie %q", raw)
	}

	r = b.get("/admin/keys")
	wantStatus(t, "keys with a session", r, http.StatusOK)
	for _, want := range []string{"<nav>", "Log out", `action="/admin/logout"`} {
		if !strings.Contains(string(r.body), want) {
			t.Errorf("keys page lacks %q", want)
		}
	}
	// The login page sends a logged-in browser on.
	wantRedirect(t, "login page with a session", b.get("/admin/login?next=/admin/groups"), "/admin/groups")
	wantAudits(t, e, "ok")
}

func TestLoginDeniedAndCancelled(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	for _, tc := range []struct {
		err     error
		outcome string
		msg     string
	}{
		{fmt.Errorf("%w: LAError -1", localauth.ErrDenied), "denied", "was not accepted"},
		{fmt.Errorf("%w: LAError -2", localauth.ErrCanceled), "cancelled", "cancelled or timed out"},
	} {
		e.auth.SetErr(tc.err)
		p := b.loginPage("/admin/login")
		r := b.submitLogin(p)
		wantStatus(t, tc.outcome, r, http.StatusUnauthorized)
		if sessionCookieOf(r) != nil {
			t.Fatalf("%s set a session cookie", tc.outcome)
		}
		np, ok := admintest.ParseLoginPage(string(r.body))
		if !ok || np.Code == p.Code || !strings.Contains(string(r.body), tc.msg) {
			t.Fatalf("%s: page should show %q and a new code\n%s", tc.outcome, tc.msg, r.body)
		}
		wantRedirect(t, "home after "+tc.outcome, b.get("/admin/"), "/admin/login?next=%2Fadmin%2F")
	}
	wantAudits(t, e, "denied", "cancelled")
}

// TestLoginNoUI: a prompt that can't be shown (or no authenticator, or not
// macOS) says why, doesn't count toward the rate limit, and lets no one in.
func TestLoginNoUI(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	e.auth.SetErr(fmt.Errorf("%w: canEvaluatePolicy: interaction not allowed", localauth.ErrNoUI))
	for range maxLoginFailures + 1 {
		r := b.submitLogin(b.loginPage("/admin/login"))
		wantStatus(t, "no UI", r, http.StatusServiceUnavailable)
		if !strings.Contains(string(r.body), "could not show the Touch ID prompt") ||
			!strings.Contains(string(r.body), "interaction not allowed") {
			t.Fatalf("no-UI page:\n%s", r.body)
		}
	}
	e.auth.SetErr(fmt.Errorf("%w", localauth.ErrUnsupported))
	r := b.submitLogin(b.loginPage("/admin/login"))
	wantStatus(t, "unsupported", r, http.StatusServiceUnavailable)
	if !strings.Contains(string(r.body), "needs macOS") {
		t.Fatalf("unsupported page:\n%s", r.body)
	}
	e.auth.SetErr(nil)
	b.login() // not locked out

	// No authenticator at all refuses every login.
	e.noAuth = true
	e.start()
	b = e.browser()
	r = b.submitLogin(b.loginPage("/admin/login"))
	wantStatus(t, "no authenticator", r, http.StatusServiceUnavailable)
	if sessionCookieOf(r) != nil {
		t.Fatal("no authenticator set a session cookie")
	}
}

// TestLoginRateLimit: after 3 failed or cancelled prompts, logins are
// refused for a minute without a prompt; a second lockout in a row lasts
// two minutes; a success resets it.
func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	fail := func() {
		t.Helper()
		wantStatus(t, "failed login", b.submitLogin(b.loginPage("/admin/login")), http.StatusUnauthorized)
	}
	locked := func(what string) {
		t.Helper()
		n := len(e.auth.Reasons())
		r := b.submitLogin(b.loginPage("/admin/login"))
		wantStatus(t, what, r, http.StatusTooManyRequests)
		if !strings.Contains(string(r.body), "Too many failed or cancelled attempts") || r.header.Get("Retry-After") == "" {
			t.Fatalf("%s: page\n%s", what, r.body)
		}
		if len(e.auth.Reasons()) != n {
			t.Fatalf("%s: a prompt was shown while locked out", what)
		}
	}

	e.auth.SetErr(localauth.ErrDenied)
	fail()
	fail()
	e.auth.SetErr(localauth.ErrCanceled)
	fail()
	e.auth.SetErr(nil)
	locked("after 3 failures")
	if r := b.get("/admin/login"); !strings.Contains(string(r.body), "Too many failed") {
		t.Error("login page doesn't say it is locked")
	}
	e.advance(61 * time.Second)

	// Backoff: the next lockout in a row is two minutes.
	e.auth.SetErr(localauth.ErrDenied)
	fail()
	fail()
	fail()
	e.auth.SetErr(nil)
	e.advance(61 * time.Second)
	locked("second lockout after a minute")
	e.advance(60 * time.Second)
	e.browser().login()

	// A success resets the count and the backoff.
	e.auth.SetErr(localauth.ErrDenied)
	fail()
	fail()
	fail()
	e.advance(61 * time.Second)
	e.auth.SetErr(nil)
	e.browser().login()
	wantAudits(t, e, "denied", "denied", "cancelled", "denied", "denied", "denied", "denied", "denied", "ok",
		"denied", "denied", "denied", "ok")
}

func TestLoginCodeExpiredOrReused(t *testing.T) {
	e := newEnv(t)
	b := e.browser()

	p := b.loginPage("/admin/login")
	e.advance(LoginCodeLifetime + time.Second)
	r := b.submitLogin(p)
	wantStatus(t, "expired code", r, http.StatusBadRequest)
	if !strings.Contains(string(r.body), "expired or was already used") {
		t.Fatalf("expired page:\n%s", r.body)
	}

	p = b.loginPage("/admin/login")
	wantRedirect(t, "fresh code", b.submitLogin(p), "/admin/")
	other := e.browser()
	r = other.submitLogin(p)
	wantStatus(t, "reused code", r, http.StatusBadRequest)
	if sessionCookieOf(r) != nil {
		t.Fatal("a reused code set a session cookie")
	}
	wantStatus(t, "made-up challenge", other.submitLogin(admintest.Page{CSRF: p.CSRF, Challenge: "nope"}), http.StatusBadRequest)
	if n := len(e.auth.Reasons()); n != 1 {
		t.Fatalf("%d prompts, want 1 (expired and reused codes show none)", n)
	}
	wantAudits(t, e, "denied", "ok", "denied", "denied")
}

func TestSessionExpiry(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	e.advance(SessionLifetime - time.Minute)
	wantStatus(t, "before expiry", b.get("/admin/keys"), http.StatusOK)
	e.advance(2 * time.Minute)
	wantRedirect(t, "after expiry", b.get("/admin/keys"), "/admin/login?next=%2Fadmin%2Fkeys")
	wantStatus(t, "write after expiry", b.post("/admin/settings/timezone", map[string]string{}), http.StatusUnauthorized)

	// A restart logs everyone out.
	b = e.open()
	e.start()
	wantRedirect(t, "after restart", b.get("/admin/keys"), "/admin/login?next=%2Fadmin%2Fkeys")
}

func TestLogout(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	token := b.sessionCookie()
	if token == "" {
		t.Fatal("no session cookie in the jar")
	}
	form := url.Values{"csrf": {b.csrf}}
	r := b.do("POST", "/admin/logout", []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	wantRedirect(t, "logout", r, "/admin/login")
	if c := sessionCookieOf(r); c == nil || c.MaxAge >= 0 {
		t.Fatalf("logout cookie %v", r.header.Values("Set-Cookie"))
	}
	wantRedirect(t, "after logout", b.get("/admin/keys"), "/admin/login?next=%2Fadmin%2Fkeys")
	// The old cookie no longer works, even replayed.
	replay := e.browser()
	r = replay.do("GET", "/admin/keys", nil, map[string]string{"Cookie": SessionCookie + "=" + token})
	wantRedirect(t, "replayed cookie", r, "/admin/login?next=%2Fadmin%2Fkeys")
	// Logging out needs a session (and the CSRF token).
	wantStatus(t, "logout without a session", replay.post("/admin/logout", map[string]string{}), http.StatusUnauthorized)
}

func TestLoginNextRejectsOpenRedirect(t *testing.T) {
	for in, want := range map[string]string{
		"":                           "/admin/",
		"/admin/keys":                "/admin/keys",
		"/admin/keys?x=1&y=2":        "/admin/keys?x=1&y=2",
		"/admin":                     "/admin",
		"/admin/groups/3/":           "/admin/groups/3/",
		"//evil.example/admin/":      "/admin/",
		"///evil.example":            "/admin/",
		"http://evil.example/admin/": "/admin/",
		"https:evil.example":         "/admin/",
		"/\\evil.example":            "/admin/",
		"/admin\\..\\..\\x":          "/admin/",
		"/admin/../evil":             "/admin/",
		"/adminx":                    "/admin/",
		"/api/groups":                "/admin/",
		"javascript:alert(1)":        "/admin/",
		"admin/keys":                 "/admin/",
		"/admin/login":               "/admin/",
		"/admin/login?next=//e.x":    "/admin/",
		"/admin/%2e%2e/x":            "/admin/",
		"/admin/keys\r\nX: y":        "/admin/",
	} {
		got := safeNext(in)
		if got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
		if !strings.HasPrefix(got, "/admin") || strings.HasPrefix(got, "//") {
			t.Errorf("safeNext(%q) = %q leaves the admin", in, got)
		}
	}

	e := newEnv(t)
	b := e.browser()
	p := b.loginPage("/admin/login?next=" + url.QueryEscape("//evil.example/"))
	if p.Next != "/admin/" {
		t.Fatalf("login page next = %q", p.Next)
	}
	p.Next = "https://evil.example/"
	wantRedirect(t, "login with an outside next", b.submitLogin(p), "/admin/")
}

// TestConcurrentLoginRefused: one prompt at a time. A second login while
// the first prompt is showing is refused without a prompt.
func TestConcurrentLoginRefused(t *testing.T) {
	e := newEnv(t)
	first, second := e.browser(), e.browser()
	p1 := first.loginPage("/admin/login")
	p2 := second.loginPage("/admin/login")
	release, started := e.auth.Hold()
	defer release()
	done := make(chan resp, 1)
	go func() { done <- first.submitLogin(p1) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first prompt never started")
	}
	r := second.submitLogin(p2)
	wantStatus(t, "second login", r, http.StatusConflict)
	if !strings.Contains(string(r.body), "already waiting") {
		t.Fatalf("second login page:\n%s", r.body)
	}
	release()
	select {
	case r := <-done:
		if r.status != http.StatusSeeOther {
			t.Fatalf("first login: %d", r.status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first login never finished")
	}
	if n := len(e.auth.Reasons()); n != 1 {
		t.Fatalf("%d prompts, want 1", n)
	}
	// The refused login didn't use up p2's code.
	wantRedirect(t, "second login after the first", second.submitLogin(p2), "/admin/")
}

// TestEveryRouteNeedsSession walks every registered admin route without a
// session: pages redirect to the login page, fetch calls and writes get
// 401, and nothing answers 200 with data. Only the login page and the
// static assets are public.
func TestEveryRouteNeedsSession(t *testing.T) {
	e := newEnv(t)
	// Something to leak if a route were open.
	if _, err := e.store.CreateAgentKey(context.Background(), "secret-agent-name", store.HashToken("mbk_x"), nil); err != nil {
		t.Fatal(err)
	}
	csrf := e.admin.CSRFToken()
	routes := e.admin.Routes()
	if len(routes) < 30 {
		t.Fatalf("only %d routes registered", len(routes))
	}
	var public []string
	for _, rt := range routes {
		method, pattern, _ := strings.Cut(rt.Pattern, " ")
		if rt.Public {
			public = append(public, rt.Pattern)
			continue
		}
		path := strings.NewReplacer("{$}", "", "{id}", "1", "{thread}", "1", "{group}", "1").Replace(pattern)
		if strings.Contains(path, "{") {
			t.Fatalf("route %s has an unknown wildcard", rt.Pattern)
		}
		b := e.browser()
		hdrs := []map[string]string{
			{csrfHeader: csrf, "Content-Type": "application/json"},
			{"Accept": "application/json"},
			{"Sec-Fetch-Mode": "cors"},
			{"Accept": "text/html", "Sec-Fetch-Mode": "navigate"},
			{}, // curl
		}
		for _, h := range hdrs {
			r := b.do(method, path, []byte(`{}`), h)
			switch {
			case method == "GET" && h[csrfHeader] == "" && h["Accept"] != "application/json" && h["Sec-Fetch-Mode"] != "cors":
				wantRedirect(t, rt.Pattern+fmt.Sprint(h), r, "/admin/login?next="+url.QueryEscape(path))
			default:
				wantStatus(t, rt.Pattern+fmt.Sprint(h), r, http.StatusUnauthorized)
			}
			if strings.Contains(string(r.body), "secret-agent-name") || strings.Contains(string(r.body), "<nav>") {
				t.Errorf("%s leaked a page: %s", rt.Pattern, r.body)
			}
		}
	}
	if got := strings.Join(public, ", "); got != "GET /admin/static/, GET /admin/login, POST /admin/login" {
		t.Errorf("public routes = %s", got)
	}
	// Unregistered paths are 404 without a session too.
	wantStatus(t, "unknown path", e.browser().get("/admin/nope"), http.StatusNotFound)
}
