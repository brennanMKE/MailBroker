package admin

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strings"

	"github.com/brennanMKE/mailbroker/internal/store"
)

// Browser-attack protection. These checks stop a web page in your browser
// from using the admin. They come on top of the login session (login.go),
// which is what stops other local processes:
//
//   - guard, on every request: a loopback Host (blocks DNS rebinding), no
//     agent API key, and for writes a same-origin Origin or Sec-Fetch-Site.
//   - RequireCSRF, on every Action route: the per-process CSRF token.

const (
	// csrfHeader carries the CSRF token on fetch requests; forms use the
	// csrfField hidden input instead.
	csrfHeader = "X-CSRF-Token"
	csrfField  = "csrf"
)

// maxBody bounds JSON request bodies.
const maxBody = 64 << 10

// CSRFToken is the token every state-changing request must carry.
func (a *Admin) CSRFToken() string { return a.csrf }

// RequireCSRF rejects state-changing requests whose CSRF token (the
// X-CSRF-Token header or the "csrf" form field) doesn't match this process's
// token. Router.Action applies it.
func (a *Admin) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !safeMethod(r.Method) && !tokenMatches(requestCSRF(r), a.csrf) {
			writeError(w, http.StatusForbidden, "missing or wrong CSRF token; reload the page")
			return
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

// loopbackHost reports whether a Host header names this machine's loopback.
func loopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// sameOrigin reports whether a write came from the admin's own pages: its
// Origin header is the admin origin, or, when a browser sent no Origin,
// Sec-Fetch-Site says same-origin. A request with neither is refused, so a
// write needs a browser on the admin page (or a client that says it is one,
// which only unsandboxed local code can be).
func (a *Admin) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return o == a.origin
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

// guard wraps every admin route: it requires a loopback Host, refuses agent
// API keys, refuses writes from other origins, and sets security headers.
func (a *Admin) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeError(w, http.StatusForbidden, "forbidden host")
			return
		}
		// A request carrying an API key is an agent (or a script using
		// one), never the admin.
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" {
			writeError(w, http.StatusForbidden, "admin routes don't accept API keys")
			return
		}
		if !safeMethod(r.Method) && !a.sameOrigin(r) {
			writeError(w, http.StatusForbidden, "cross-origin request refused")
			return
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

func (a *Admin) audit(r *http.Request, action, args string) {
	if _, err := a.store.AppendAudit(r.Context(), store.AuditEntry{
		ActorKind: store.ActorAdmin, ActorName: "admin", Action: action, Args: args, Outcome: "ok",
	}); err != nil {
		log.Printf("admin: audit %s: %v", action, err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeServerError(w http.ResponseWriter, what string, err error) {
	log.Printf("admin: %s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "server error")
}
