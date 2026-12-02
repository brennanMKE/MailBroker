package admin

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Sign-in, first-run setup, sign-out, passkey management and the home page.

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/{$}", a.home)

		rt.Public("GET "+Prefix+"/setup", a.setupPage)
		rt.Public("POST "+Prefix+"/setup/begin", a.setupBegin)
		rt.Public("POST "+Prefix+"/setup/finish", a.setupFinish)

		rt.Public("GET "+Prefix+"/login", a.loginPage)
		rt.Public("POST "+Prefix+"/login/begin", a.loginBegin)
		rt.Public("POST "+Prefix+"/login/finish", a.loginFinish)

		rt.Action("POST "+Prefix+"/logout", a.logout)

		rt.Page("GET "+Prefix+"/passkeys", a.passkeysPage)
		rt.Action("POST "+Prefix+"/passkeys/begin", a.addPasskeyBegin)
		rt.Action("POST "+Prefix+"/passkeys/finish", a.addPasskeyFinish)
	})
	registerNav(NavItem{Label: "Passkeys", Path: Prefix + "/passkeys", Order: 90})
}

const maxBody = 64 << 10

func (a *Admin) home(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "home.html", View{Title: "MailBroker"})
}

// openCeremony gives a signed-out browser its ceremony cookie and CSRF token.
func (a *Admin) openCeremony(w http.ResponseWriter, r *http.Request) (string, bool) {
	var id string
	if c, err := r.Cookie(ceremonyCookie); err == nil {
		id = c.Value
	}
	newID, c, err := a.ceremonies.open(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return "", false
	}
	if newID != id {
		http.SetCookie(w, a.cookie(ceremonyCookie, newID, a.now().Add(ceremonyTTL)))
	}
	return c.csrf, true
}

// ceremonyID checks a signed-out request's ceremony cookie and CSRF header.
func (a *Admin) ceremonyID(w http.ResponseWriter, r *http.Request) (string, bool) {
	ck, err := r.Cookie(ceremonyCookie)
	if err != nil {
		writeError(w, http.StatusForbidden, "reload the page and try again")
		return "", false
	}
	c, ok := a.ceremonies.get(ck.Value)
	if !ok || !tokenMatches(r.Header.Get(csrfHeader), c.csrf) {
		writeError(w, http.StatusForbidden, "missing or wrong CSRF token; reload the page")
		return "", false
	}
	return ck.Value, true
}

func (a *Admin) hasPasskeys(w http.ResponseWriter, r *http.Request) (bool, bool) {
	n, err := a.store.CountPasskeys(r.Context())
	if err != nil {
		log.Printf("admin: count passkeys: %v", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return false, false
	}
	return n > 0, true
}

// First-run setup: register the first passkey with the setup code.

func (a *Admin) setupPage(w http.ResponseWriter, r *http.Request) {
	has, ok := a.hasPasskeys(w, r)
	if !ok {
		return
	}
	if has {
		http.Redirect(w, r, Prefix+"/login", http.StatusSeeOther)
		return
	}
	csrf, ok := a.openCeremony(w, r)
	if !ok {
		return
	}
	_, available := a.SetupCode()
	a.render(w, r, http.StatusOK, "setup.html", View{
		Title: "Set up MailBroker", CSRF: csrf, Data: map[string]bool{"Available": available},
	})
}

type setupRequest struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

func (a *Admin) setupBegin(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ceremonyID(w, r)
	if !ok {
		return
	}
	var req setupRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	has, ok := a.hasPasskeys(w, r)
	if !ok {
		return
	}
	if has {
		writeError(w, http.StatusConflict, "a passkey is already registered; sign in instead")
		return
	}
	if !a.setup.check(req.Code) {
		writeError(w, http.StatusForbidden, "wrong or expired setup code")
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	creation, data, err := a.wa.BeginRegistration(user, registrationOptions(user)...)
	if err != nil {
		writeServerError(w, "begin registration", err)
		return
	}
	if !a.ceremonies.begin(id, kindSetup, data, passkeyName(req.Name), req.Code) {
		writeError(w, http.StatusForbidden, "reload the page and try again")
		return
	}
	writeJSON(w, http.StatusOK, creation)
}

func (a *Admin) setupFinish(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ceremonyID(w, r)
	if !ok {
		return
	}
	c, ok := a.ceremonies.take(id, kindSetup)
	if !ok {
		writeError(w, http.StatusBadRequest, "no setup in progress; start again")
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	cred, err := a.wa.FinishRegistration(user, *c.data, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "passkey registration failed: "+webauthnError(err))
		return
	}
	// The code is used up only now, after a valid passkey, and under the
	// setup lock so two browsers can't both register with it.
	matched, err := a.setup.consume(c.setupCode, func() error {
		n, err := a.store.CountPasskeys(r.Context())
		if err != nil {
			return err
		}
		if n > 0 {
			return errAlreadySetUp
		}
		return a.savePasskey(r, cred, c.name)
	})
	switch {
	case !matched:
		writeError(w, http.StatusForbidden, "wrong or expired setup code")
		return
	case errors.Is(err, errAlreadySetUp):
		a.setup.invalidate()
		writeError(w, http.StatusConflict, "a passkey is already registered; sign in instead")
		return
	case err != nil:
		writeServerError(w, "save passkey", err)
		return
	}
	a.audit(r, "admin.passkey.register", "first passkey: "+c.name)
	if err := a.startSession(w, r); err != nil {
		writeServerError(w, "start session", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": Prefix + "/"})
}

var errAlreadySetUp = errors.New("admin: a passkey is already registered")

// Sign-in.

func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.loadSession(r); ok {
		http.Redirect(w, r, Prefix+"/", http.StatusSeeOther)
		return
	}
	has, ok := a.hasPasskeys(w, r)
	if !ok {
		return
	}
	if !has {
		http.Redirect(w, r, Prefix+"/setup", http.StatusSeeOther)
		return
	}
	csrf, ok := a.openCeremony(w, r)
	if !ok {
		return
	}
	a.render(w, r, http.StatusOK, "login.html", View{Title: "Sign in", CSRF: csrf})
}

func (a *Admin) loginBegin(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ceremonyID(w, r)
	if !ok {
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	if len(user.creds) == 0 {
		writeError(w, http.StatusConflict, "no passkey is registered yet; use the setup code")
		return
	}
	assertion, data, err := a.wa.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		writeServerError(w, "begin login", err)
		return
	}
	if !a.ceremonies.begin(id, kindLogin, data, "", "") {
		writeError(w, http.StatusForbidden, "reload the page and try again")
		return
	}
	writeJSON(w, http.StatusOK, assertion)
}

func (a *Admin) loginFinish(w http.ResponseWriter, r *http.Request) {
	id, ok := a.ceremonyID(w, r)
	if !ok {
		return
	}
	c, ok := a.ceremonies.take(id, kindLogin)
	if !ok {
		writeError(w, http.StatusBadRequest, "no sign-in in progress; start again")
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	cred, err := a.wa.FinishLogin(user, *c.data, r)
	if err != nil {
		writeError(w, http.StatusForbidden, "sign-in failed: "+webauthnError(err))
		return
	}
	if cred.Authenticator.CloneWarning {
		log.Printf("admin: passkey sign count went backwards; the authenticator may be cloned")
	}
	if raw, err := json.Marshal(cred); err == nil {
		if err := a.store.UpdatePasskeyCredential(r.Context(), cred.ID, raw, a.now()); err != nil {
			log.Printf("admin: update passkey: %v", err)
		}
	}
	if err := a.startSession(w, r); err != nil {
		writeServerError(w, "start session", err)
		return
	}
	a.audit(r, "admin.signin", "")
	writeJSON(w, http.StatusOK, map[string]string{"redirect": Prefix + "/"})
}

func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	s, _ := SessionFrom(r.Context())
	if err := a.endSession(w, r, s); err != nil {
		log.Printf("admin: end session: %v", err)
	}
	http.Redirect(w, r, Prefix+"/login", http.StatusSeeOther)
}

// Passkey management (signed in).

type passkeyRow struct {
	Name      string
	CreatedAt time.Time
	LastUsed  *time.Time
}

func (a *Admin) passkeysPage(w http.ResponseWriter, r *http.Request) {
	keys, err := a.store.ListPasskeys(r.Context())
	if err != nil {
		log.Printf("admin: list passkeys: %v", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	rows := make([]passkeyRow, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, passkeyRow{Name: k.Name, CreatedAt: k.CreatedAt, LastUsed: k.LastUsed})
	}
	a.render(w, r, http.StatusOK, "passkeys.html", View{Title: "Passkeys", Data: rows})
}

func (a *Admin) addPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	s, _ := SessionFrom(r.Context())
	var req setupRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	creation, data, err := a.wa.BeginRegistration(user, registrationOptions(user)...)
	if err != nil {
		writeServerError(w, "begin registration", err)
		return
	}
	a.ceremonies.put(s.key(), kindAddPasskey, data, passkeyName(req.Name))
	writeJSON(w, http.StatusOK, creation)
}

func (a *Admin) addPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	s, _ := SessionFrom(r.Context())
	c, ok := a.ceremonies.take(s.key(), kindAddPasskey)
	if !ok {
		writeError(w, http.StatusBadRequest, "no registration in progress; start again")
		return
	}
	user, err := a.user(r.Context())
	if err != nil {
		writeServerError(w, "load user", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	cred, err := a.wa.FinishRegistration(user, *c.data, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "passkey registration failed: "+webauthnError(err))
		return
	}
	if err := a.savePasskey(r, cred, c.name); err != nil {
		writeServerError(w, "save passkey", err)
		return
	}
	a.audit(r, "admin.passkey.register", c.name)
	writeJSON(w, http.StatusOK, map[string]string{"redirect": Prefix + "/passkeys"})
}

// Helpers.

func registrationOptions(user *adminUser) []webauthn.RegistrationOption {
	exclude := make([]protocol.CredentialDescriptor, 0, len(user.creds))
	for _, c := range user.creds {
		exclude = append(exclude, c.Descriptor())
	}
	return []webauthn.RegistrationOption{
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		}),
		webauthn.WithExclusions(exclude),
	}
}

func (a *Admin) savePasskey(r *http.Request, cred *webauthn.Credential, name string) error {
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	_, err = a.store.AddPasskey(r.Context(), cred.ID, name, raw)
	return err
}

func passkeyName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Passkey"
	}
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

func (a *Admin) audit(r *http.Request, action, args string) {
	if _, err := a.store.AppendAudit(r.Context(), store.AuditEntry{
		ActorKind: store.ActorAdmin, ActorName: "admin", Action: action, Args: args, Outcome: "ok",
	}); err != nil {
		log.Printf("admin: audit %s: %v", action, err)
	}
}

func webauthnError(err error) string {
	var perr *protocol.Error
	if errors.As(err, &perr) && perr.Details != "" {
		return perr.Details
	}
	return "the passkey response was not valid"
}

func writeServerError(w http.ResponseWriter, what string, err error) {
	log.Printf("admin: %s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "server error")
}
