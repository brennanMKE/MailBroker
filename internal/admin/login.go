package admin

// Login: the admin needs a session, and a session needs Touch ID or the Mac
// password (docs/design.md, "Trust boundary").
//
// GET /admin/login shows a short random code and an "Unlock with Touch ID"
// button. The button POSTs the code's challenge ID; the server (never the
// browser) asks the Authenticator, whose system prompt shows the same code.
// Any local process can load the login page and trigger a prompt, so the
// person must approve only a prompt whose code matches what their browser
// shows. On success the browser gets an HttpOnly, SameSite=Strict session
// cookie that lasts 8 hours. Sessions live in memory, so a restart logs
// everyone out.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/localauth"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// Authenticator confirms that the person at this Mac wants to log in to the
// admin. localauth.Authenticator (Touch ID or the Mac password) is the real
// one; tests use admintest.Authenticator. Authenticate blocks until the
// person answers or ctx ends. Its errors should wrap the localauth errors
// (ErrDenied, ErrCanceled, ErrNoUI, ErrUnavailable, ErrUnsupported) so the
// login page can say what happened.
type Authenticator interface {
	Authenticate(ctx context.Context, reason string) error
}

const (
	// SessionCookie is the admin session cookie's name.
	SessionCookie = "mb_admin"
	// SessionLifetime is how long a session lasts after login.
	SessionLifetime = 8 * time.Hour
	// LoginCodeLifetime is how long a login page's code can be used.
	LoginCodeLifetime = 2 * time.Minute
	// LoginTimeout bounds one Touch ID prompt.
	LoginTimeout = 60 * time.Second

	loginPath        = Prefix + "/login"
	loginCodeLen     = 6
	loginAlphabet    = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no I, L, O, 0 or 1
	maxLoginFailures = 3                                 // failed or cancelled prompts before a lockout
	loginLockout     = time.Minute                       // doubles with each lockout in a row
	maxLoginLockout  = 15 * time.Minute
	maxPendingLogins = 32
	maxSessions      = 16
)

// loginReason is the text of the system prompt, after macOS's
// `"mailbroker" is trying to`.
func loginReason(code string) string {
	return "open the MailBroker admin. Only approve if you just clicked Unlock in your browser and this code matches: " + code
}

type pendingLogin struct {
	code    string
	expires time.Time
}

type session struct {
	hash    [32]byte // SHA-256 of the cookie value
	expires time.Time
}

// logins is the admin's login state: pending codes, sessions and the rate
// limit. All of it is in memory.
type logins struct {
	mu          sync.Mutex
	pending     map[string]pendingLogin // challenge ID -> code
	sessions    []session
	failures    int // failed or cancelled prompts since the last lockout or success
	lockouts    int // lockouts in a row, for backoff
	lockedUntil time.Time
	inFlight    bool // a prompt is showing
}

// newChallenge makes a login code and its challenge ID.
func (l *logins) newChallenge(now time.Time) (id, code string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == nil {
		l.pending = map[string]pendingLogin{}
	}
	for k, p := range l.pending {
		if !now.Before(p.expires) {
			delete(l.pending, k)
		}
	}
	for len(l.pending) >= maxPendingLogins {
		var oldest string
		for k, p := range l.pending {
			if oldest == "" || p.expires.Before(l.pending[oldest].expires) {
				oldest = k
			}
		}
		delete(l.pending, oldest)
	}
	id = randomToken(16)
	code = randomCode()
	l.pending[id] = pendingLogin{code: code, expires: now.Add(LoginCodeLifetime)}
	return id, code
}

// takeChallenge removes a challenge and returns its code if it hadn't
// expired. A challenge is used at most once, whatever the outcome.
func (l *logins) takeChallenge(id string, now time.Time) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p, ok := l.pending[id]
	if !ok {
		return "", false
	}
	delete(l.pending, id)
	if !now.Before(p.expires) {
		return "", false
	}
	return p.code, true
}

// begin reserves the one prompt slot. It fails while locked out (returning
// how long is left) or while another prompt is showing.
func (l *logins) begin(now time.Time) (wait time.Duration, busy bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.lockedUntil) {
		return l.lockedUntil.Sub(now), false
	}
	if l.inFlight {
		return 0, true
	}
	l.inFlight = true
	return 0, false
}

// lockedFor is how long logins are refused, zero when they aren't.
func (l *logins) lockedFor(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.lockedUntil) {
		return l.lockedUntil.Sub(now)
	}
	return 0
}

// end releases the prompt slot and records the outcome: a success resets
// the rate limit; a failure (denied or cancelled) counts toward a lockout.
// Errors that aren't the person's answer (no UI, unsupported) don't count.
func (l *logins) end(now time.Time, ok, counts bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inFlight = false
	switch {
	case ok:
		l.failures, l.lockouts, l.lockedUntil = 0, 0, time.Time{}
	case counts:
		l.failures++
		if l.failures >= maxLoginFailures {
			d := loginLockout << l.lockouts
			if d > maxLoginLockout || d <= 0 {
				d = maxLoginLockout
			}
			l.lockedUntil = now.Add(d)
			l.failures = 0
			l.lockouts++
		}
	}
}

// newSession stores a session and returns its cookie value.
func (l *logins) newSession(now time.Time) string {
	token := randomToken(32)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	if len(l.sessions) >= maxSessions {
		l.sessions = l.sessions[1:] // the oldest
	}
	l.sessions = append(l.sessions, session{hash: sha256.Sum256([]byte(token)), expires: now.Add(SessionLifetime)})
	return token
}

func (l *logins) prune(now time.Time) {
	kept := l.sessions[:0]
	for _, s := range l.sessions {
		if now.Before(s.expires) {
			kept = append(kept, s)
		}
	}
	l.sessions = kept
}

// find returns the index of the live session for token, or -1. It compares
// every session's hash in constant time.
func (l *logins) find(token string, now time.Time) int {
	if token == "" {
		return -1
	}
	h := sha256.Sum256([]byte(token))
	found := -1
	for i, s := range l.sessions {
		if subtle.ConstantTimeCompare(h[:], s.hash[:]) == 1 && now.Before(s.expires) {
			found = i
		}
	}
	return found
}

func (l *logins) valid(token string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.find(token, now) >= 0
}

func (l *logins) remove(token string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := l.find(token, now); i >= 0 {
		l.sessions = append(l.sessions[:i], l.sessions[i+1:]...)
	}
}

func randomCode() string {
	var b strings.Builder
	max := big.NewInt(int64(len(loginAlphabet)))
	for range loginCodeLen {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic("admin: crypto/rand failed: " + err.Error())
		}
		b.WriteByte(loginAlphabet[n.Int64()])
	}
	return b.String()
}

// hasSession reports whether r carries a live session cookie.
func (a *Admin) hasSession(r *http.Request) bool {
	c, err := r.Cookie(SessionCookie)
	return err == nil && a.logins.valid(c.Value, a.now())
}

// requireSession lets requests with a session through. Without one, a
// browser page load is redirected to the login page (which returns to the
// page afterwards) and everything else (fetch calls, JSON, writes) gets 401.
func (a *Admin) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.hasSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		if wantsPage(r) {
			http.Redirect(w, r, loginPath+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		writeError(w, http.StatusUnauthorized, "log in to the MailBroker admin first")
	})
}

// wantsPage reports whether r is a browser loading a page, as opposed to a
// fetch call or a write.
func wantsPage(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if m := r.Header.Get("Sec-Fetch-Mode"); m != "" && m != "navigate" {
		return false
	}
	if r.Header.Get(csrfHeader) != "" {
		return false
	}
	accept := r.Header.Get("Accept")
	return !strings.Contains(accept, "application/json") || strings.Contains(accept, "text/html")
}

// safeNext returns the admin path to go to after login: next if it is a
// path on this site under /admin/, else /admin/. It never returns another
// origin (no open redirect) or the login page itself.
func safeNext(next string) string {
	const home = Prefix + "/"
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.ContainsAny(next, "\\\r\n\t") {
		return home
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return home
	}
	p := path.Clean(u.Path)
	if p != Prefix && !strings.HasPrefix(p, Prefix+"/") {
		return home
	}
	if p == loginPath || strings.HasPrefix(p, loginPath+"/") {
		return home
	}
	if strings.HasSuffix(u.Path, "/") && p != "/" {
		p += "/"
	}
	out := (&url.URL{Path: p, RawQuery: u.RawQuery}).String()
	if strings.HasPrefix(out, "//") {
		return home
	}
	return out
}

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.PublicPage("GET "+loginPath, a.loginPage)
		rt.PublicAction("POST "+loginPath, a.login)
		rt.Action("POST "+Prefix+"/logout", a.logout)
	})
}

type loginData struct {
	Code      string
	Challenge string
	Next      string
	Minutes   int
}

func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if a.hasSession(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	v := View{}
	if d := a.logins.lockedFor(a.now()); d > 0 {
		v.Error = lockedMessage(d)
	}
	a.renderLogin(w, r, http.StatusOK, next, v)
}

func (a *Admin) renderLogin(w http.ResponseWriter, r *http.Request, status int, next string, v View) {
	id, code := a.logins.newChallenge(a.now())
	v.Title = "Log in · MailBroker"
	v.Data = loginData{Code: code, Challenge: id, Next: next, Minutes: int(LoginCodeLifetime / time.Minute)}
	a.render(w, r, status, "login.html", v)
}

func lockedMessage(d time.Duration) string {
	secs := int((d + time.Second - 1) / time.Second)
	return fmt.Sprintf("Too many failed or cancelled attempts. Try again in %d seconds.", secs)
}

func (a *Admin) login(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.PostFormValue("next"))
	now := a.now()
	if wait, busy := a.logins.begin(now); wait > 0 || busy {
		if busy {
			a.auditLogin(r, "denied", "another login prompt is already showing")
			a.renderLogin(w, r, http.StatusConflict, next, View{
				Error: "A Touch ID prompt is already waiting. Answer or cancel it, then try again."})
			return
		}
		a.auditLogin(r, "denied", "rate limited")
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		a.renderLogin(w, r, http.StatusTooManyRequests, next, View{Error: lockedMessage(wait)})
		return
	}
	code, ok := a.logins.takeChallenge(r.PostFormValue("challenge"), now)
	if !ok {
		a.logins.end(now, false, false)
		a.auditLogin(r, "denied", "expired or unknown code")
		a.renderLogin(w, r, http.StatusBadRequest, next, View{
			Error: "That code expired or was already used. Check the new code below and try again."})
		return
	}
	if a.auth == nil {
		a.logins.end(now, false, false)
		log.Printf("admin: login refused: no authenticator configured")
		a.auditLogin(r, "denied", "code "+code+": no authenticator")
		a.renderLogin(w, r, http.StatusServiceUnavailable, next, View{
			Error: "Login is not available: this server has no Touch ID authenticator."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), LoginTimeout)
	err := a.auth.Authenticate(ctx, loginReason(code))
	cancel()
	done := a.now()
	if err == nil {
		a.logins.end(done, true, false)
		token := a.logins.newSession(done)
		http.SetCookie(w, &http.Cookie{
			Name:     SessionCookie,
			Value:    token,
			Path:     Prefix,
			MaxAge:   int(SessionLifetime / time.Second),
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
			// No Secure: the admin is plain HTTP on localhost.
		})
		a.auditLogin(r, "ok", "code "+code)
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}

	var (
		outcome = "denied"
		status  = http.StatusUnauthorized
		msg     string
		counts  = true
	)
	switch {
	case errors.Is(err, localauth.ErrCanceled):
		outcome = "cancelled"
		msg = "The Touch ID prompt was cancelled or timed out."
	case errors.Is(err, localauth.ErrDenied):
		msg = "Touch ID or the password was not accepted."
	case errors.Is(err, localauth.ErrNoUI):
		counts, status = false, http.StatusServiceUnavailable
		msg = "MailBroker could not show the Touch ID prompt: it needs to run in your logged-in Mac session " +
			"(a LaunchAgent with LimitLoadToSessionType Aqua). Details: " + err.Error()
	case errors.Is(err, localauth.ErrUnsupported), errors.Is(err, localauth.ErrUnavailable):
		counts, status = false, http.StatusServiceUnavailable
		msg = "Login is not available on this Mac: " + err.Error()
	default:
		msg = "Login failed: " + err.Error()
	}
	a.logins.end(done, false, counts)
	log.Printf("admin: login %s (code %s): %v", outcome, code, err)
	a.auditLogin(r, outcome, "code "+code+": "+err.Error())
	if d := a.logins.lockedFor(done); d > 0 {
		msg += " " + lockedMessage(d)
	}
	a.renderLogin(w, r, status, next, View{Error: msg})
}

func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		a.logins.remove(c.Value, a.now())
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: Prefix, MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode})
	a.audit(r, "admin.logout", "")
	http.Redirect(w, r, loginPath, http.StatusSeeOther)
}

func (a *Admin) auditLogin(r *http.Request, outcome, args string) {
	// The prompt can outlast the request (the browser gave up), and the
	// attempt is still audited.
	if _, err := a.store.AppendAudit(context.WithoutCancel(r.Context()), store.AuditEntry{
		ActorKind: store.ActorAdmin, ActorName: "admin", Action: "admin.login", Args: args, Outcome: outcome,
	}); err != nil {
		log.Printf("admin: audit admin.login: %v", err)
	}
}
