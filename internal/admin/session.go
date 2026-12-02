package admin

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
)

const (
	// sessionCookie holds the signed-in session token.
	sessionCookie = "mailbroker_admin"
	// ceremonyCookie identifies a signed-out browser's sign-in or setup
	// ceremony and the CSRF token for it.
	ceremonyCookie = "mailbroker_signin"
	// csrfHeader carries the CSRF token on fetch requests; forms use the
	// csrfField hidden input instead.
	csrfHeader = "X-CSRF-Token"
	csrfField  = "csrf"
)

// Session is a signed-in admin session.
type Session struct {
	// CSRFToken must accompany every state-changing request of this session.
	CSRFToken string
	ExpiresAt time.Time
	tokenHash []byte
}

// key identifies the session in in-memory stores without exposing the token.
func (s *Session) key() string { return "session:" + hex.EncodeToString(s.tokenHash) }

type sessionKey struct{}

// SessionFrom returns the session RequireSession put in the request context.
func SessionFrom(ctx context.Context) (*Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(*Session)
	return s, ok
}

// loadSession returns the request's live session, if any.
func (a *Admin) loadSession(r *http.Request) (*Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, false
	}
	hash := store.HashToken(c.Value)
	rec, err := a.store.GetAdminSession(r.Context(), hash, a.now())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("admin: load session: %v", err)
		}
		return nil, false
	}
	return &Session{CSRFToken: rec.CSRFToken, ExpiresAt: rec.ExpiresAt, tokenHash: hash}, true
}

// startSession creates a session and sets its cookie.
func (a *Admin) startSession(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	now := a.now()
	if err := a.store.DeleteExpiredAdminSessions(ctx, now); err != nil {
		return err
	}
	token := randomToken(32)
	exp := now.Add(a.ttl)
	if err := a.store.CreateAdminSession(ctx, store.AdminSession{
		TokenHash: store.HashToken(token), CSRFToken: randomToken(32), CreatedAt: now, ExpiresAt: exp,
	}); err != nil {
		return err
	}
	http.SetCookie(w, a.cookie(sessionCookie, token, exp))
	if c, err := r.Cookie(ceremonyCookie); err == nil {
		a.ceremonies.drop(c.Value)
		http.SetCookie(w, a.cookie(ceremonyCookie, "", time.Time{}))
	}
	return nil
}

// endSession deletes the session and clears its cookie.
func (a *Admin) endSession(w http.ResponseWriter, r *http.Request, s *Session) error {
	a.ceremonies.drop(s.key())
	http.SetCookie(w, a.cookie(sessionCookie, "", time.Time{}))
	return a.store.DeleteAdminSession(r.Context(), s.tokenHash)
}

// cookie builds an admin cookie: HttpOnly, SameSite=Strict, scoped to
// /admin. A zero expiry deletes it. It isn't Secure because the server is
// plain HTTP on loopback.
func (a *Admin) cookie(name, value string, expires time.Time) *http.Cookie {
	c := &http.Cookie{
		Name: name, Value: value, Path: Prefix,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
	if expires.IsZero() {
		c.MaxAge = -1
	} else {
		c.Expires = expires
		c.MaxAge = max(int(expires.Sub(a.now()).Seconds()), 1)
	}
	return c
}

// RequireSession lets only signed-in requests through and puts the Session
// in the context (see SessionFrom). Signed-out page loads are redirected to
// the sign-in page; other requests get 401.
func (a *Admin) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.loadSession(r)
		if !ok {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, Prefix+"/login", http.StatusSeeOther)
				return
			}
			writeError(w, http.StatusUnauthorized, "sign in first")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, s)))
	})
}

// RequireCSRF rejects state-changing requests whose CSRF token (the
// X-CSRF-Token header or the "csrf" form field) doesn't match the session's.
// Use it inside RequireSession; Router.Action does both.
func (a *Admin) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !safeMethod(r.Method) {
			s, ok := SessionFrom(r.Context())
			if !ok || !tokenMatches(requestCSRF(r), s.CSRFToken) {
				writeError(w, http.StatusForbidden, "missing or wrong CSRF token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

func requestCSRF(r *http.Request) string {
	if v := r.Header.Get(csrfHeader); v != "" {
		return v
	}
	// Only read url-encoded or multipart forms; JSON bodies must use the header.
	return r.PostFormValue(csrfField)
}

func tokenMatches(got, want string) bool {
	return got != "" && want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// guard wraps every admin route: it refuses agent API keys, refuses
// cross-origin writes, and sets security headers.
func (a *Admin) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Admin access is by passkey session only. A request carrying an API
		// key is an agent (or a script using one), never the admin.
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" {
			writeError(w, http.StatusForbidden, "admin routes don't accept API keys; sign in with a passkey")
			return
		}
		if !safeMethod(r.Method) {
			if o := r.Header.Get("Origin"); o != "" && o != a.origin {
				writeError(w, http.StatusForbidden, "cross-origin request refused")
				return
			}
		}
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
