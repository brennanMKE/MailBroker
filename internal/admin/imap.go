package admin

// IMAP accounts on the Accounts page: add an account with an email address
// and an app password, test the connection before saving, replace the
// password (or the server settings) later, and reconnect with a new app
// password when the login stops working.
//
// The app password goes only to the Keychain (secrets.SaveIMAPPassword). It
// is never written to the database, the audit log or the server log, and
// never sent back in a page or a JSON reply: a form that fails is shown
// again with every field but the password.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/imapsrc"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Action("POST "+Prefix+"/accounts/imap/test", a.imapTest)
		rt.Action("POST "+Prefix+"/accounts/imap", a.imapAdd)
		rt.Action("POST "+Prefix+"/accounts/{id}/imap", a.imapUpdate)
	})
}

// IMAPConfig lets the Accounts page add IMAP accounts.
type IMAPConfig struct {
	// Secrets holds the app passwords (the Keychain in production).
	Secrets secrets.Store
	// OnAccountChange, if set, is called after an IMAP account is added,
	// updated, checked or disconnected, with its new row. The server uses
	// it to start or stop syncing that account.
	OnAccountChange func(ctx context.Context, acct store.Account)
	// TLSConfig is used for the connection test. Nil means the system
	// roots; tests pass one that trusts their in-process server.
	TLSConfig *tls.Config
	// DialTimeout bounds connecting during a test. Zero means 20 seconds.
	DialTimeout time.Duration
}

// SetIMAP enables adding IMAP accounts. Call it before serving.
func (a *Admin) SetIMAP(cfg IMAPConfig) error {
	if cfg.Secrets == nil {
		return errors.New("admin: IMAPConfig needs Secrets")
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = 20 * time.Second
	}
	a.imap = &cfg
	return nil
}

// Provider presets.

// imapPreset is a provider's IMAP server settings and where to make an app
// password. Other has no server settings: the form asks for them.
type imapPreset struct {
	ID   string
	Name string
	Host string
	Port int
	TLS  store.IMAPTLS
	// PasswordURL is the provider's page for making an app password, and
	// HelpURL its help article about them.
	PasswordURL string
	HelpURL     string
	// TwoStep names the provider's two-step verification and says it must
	// be on.
	TwoStep string
	// Steps says how to make the app password there.
	Steps string
	// UsernameHelp is shown next to the optional username field.
	UsernameHelp string
}

// imapPresets are the providers the Add account form offers, in order.
var imapPresets = []imapPreset{
	{
		ID: "gmail", Name: "Gmail", Host: "imap.gmail.com", Port: 993, TLS: store.IMAPTLSImplicit,
		PasswordURL: "https://myaccount.google.com/apppasswords",
		HelpURL:     "https://support.google.com/accounts/answer/185833",
		TwoStep:     "2-Step Verification must be on in your Google Account. Google offers app passwords only once it is.",
		Steps:       "Open App passwords, enter a name such as MailBroker, click Create, and paste the 16-letter password below (spaces don't matter).",
	},
	{
		ID: "icloud", Name: "iCloud", Host: "imap.mail.me.com", Port: 993, TLS: store.IMAPTLSImplicit,
		PasswordURL: "https://account.apple.com/account/manage",
		HelpURL:     "https://support.apple.com/en-us/102654",
		TwoStep:     "Two-factor authentication must be on for your Apple Account. Apple offers app-specific passwords only once it is.",
		Steps:       "Sign in, open Sign-In and Security → App-Specific Passwords, create one named MailBroker, and paste it below.",
		UsernameHelp: "Use your iCloud Mail address (name@icloud.com, @me.com or @mac.com). " +
			"If the test fails with the full address, try just the part before the @.",
	},
	{
		ID: "fastmail", Name: "Fastmail", Host: "imap.fastmail.com", Port: 993, TLS: store.IMAPTLSImplicit,
		PasswordURL: "https://app.fastmail.com/settings/security/apps",
		HelpURL:     "https://www.fastmail.help/hc/en-us/articles/360058752854-App-passwords",
		TwoStep:     "Two-step verification must be on for your Fastmail account before you make the app password.",
		Steps:       "Open Settings → Privacy & Security → Manage app passwords and access, click New app password, choose access to Mail (IMAP/POP/SMTP), and paste it below.",
	},
	{
		ID: "yahoo", Name: "Yahoo", Host: "imap.mail.yahoo.com", Port: 993, TLS: store.IMAPTLSImplicit,
		PasswordURL: "https://login.yahoo.com/account/security",
		HelpURL:     "https://help.yahoo.com/kb/SLN15241.html",
		TwoStep:     "Two-step verification must be on for your Yahoo account. Yahoo offers app passwords only once it is.",
		Steps:       "Open Account security, click Generate app password, name it MailBroker, and paste it below.",
	},
	{
		ID: "other", Name: "Other",
		TwoStep:      "If your provider has two-step verification, it must be on, and you sign in with an app password made for MailBroker, not your normal password.",
		Steps:        "Your provider's help pages list its IMAP server name and port: usually port 993 with TLS, or 143 with STARTTLS.",
		UsernameHelp: "Usually your full email address.",
	},
}

func presetByID(id string) (imapPreset, bool) {
	for _, p := range imapPresets {
		if p.ID == id {
			return p, true
		}
	}
	return imapPreset{}, false
}

// microsoftDomains are Outlook.com addresses. Microsoft requires OAuth
// (no app passwords) for IMAP on them and on Microsoft 365, so they can't be
// added. Microsoft 365 addresses use the organization's own domain, so only
// the note on the page can cover them.
var microsoftDomains = map[string]bool{
	"outlook.com": true, "hotmail.com": true, "live.com": true, "msn.com": true,
	"outlook.co.uk": true, "hotmail.co.uk": true, "live.co.uk": true,
}

// microsoftNote explains why Outlook.com and Microsoft 365 aren't offered.
const microsoftNote = "Outlook.com, Hotmail and Microsoft 365 accounts aren't supported yet. " +
	"Microsoft no longer accepts app passwords for IMAP: it requires signing in with OAuth, which MailBroker doesn't do yet."

// The form.

// imapForm is the Add account or Edit form. Password is never rendered.
type imapForm struct {
	Preset   string
	Email    string
	Username string
	Host     string
	Port     string
	TLS      string
	Password string `json:"-"`
}

func readIMAPForm(r *http.Request) imapForm {
	f := imapForm{
		Preset:   strings.TrimSpace(r.PostFormValue("preset")),
		Email:    strings.TrimSpace(r.PostFormValue("email")),
		Username: strings.TrimSpace(r.PostFormValue("username")),
		Host:     strings.TrimSpace(r.PostFormValue("host")),
		Port:     strings.TrimSpace(r.PostFormValue("port")),
		TLS:      strings.TrimSpace(r.PostFormValue("tls")),
		// App passwords are often shown in groups ("abcd efgh ijkl mnop");
		// none contains spaces, so drop them.
		Password: strings.Join(strings.Fields(r.PostFormValue("password")), ""),
	}
	if f.Preset == "" {
		f.Preset = "other"
	}
	return f
}

// settings resolves the form into connection settings: a preset's server,
// or the typed one for Other. The username defaults to the email address.
func (f imapForm) settings() (store.IMAPSettings, error) {
	p, ok := presetByID(f.Preset)
	if !ok {
		return store.IMAPSettings{}, errors.New("Choose a provider.")
	}
	s := store.IMAPSettings{Host: p.Host, Port: p.Port, TLS: p.TLS, Username: f.Username}
	if s.Username == "" {
		s.Username = f.Email
	}
	if p.ID == "other" {
		s.Host = strings.ToLower(f.Host)
		if s.Host == "" {
			return s, errors.New("Enter the IMAP server name, for example imap.example.com.")
		}
		switch store.IMAPTLS(f.TLS) {
		case store.IMAPTLSImplicit, store.IMAPTLSStartTLS:
			s.TLS = store.IMAPTLS(f.TLS)
		default:
			return s, errors.New("Choose TLS or STARTTLS. MailBroker never connects without encryption.")
		}
		s.Port = defaultPort(s.TLS)
		if f.Port != "" {
			n, err := strconv.Atoi(f.Port)
			if err != nil || n <= 0 || n > 65535 {
				return s, errors.New("The port must be a number from 1 to 65535.")
			}
			s.Port = n
		}
	}
	if s.Username == "" {
		return s, errors.New("Enter the email address.")
	}
	return s, nil
}

func defaultPort(t store.IMAPTLS) int {
	if t == store.IMAPTLSStartTLS {
		return 143
	}
	return 993
}

// checkEmail validates the address of a new account.
func checkEmail(email string) error {
	at := strings.LastIndex(email, "@")
	if at <= 0 || at == len(email)-1 || strings.ContainsAny(email, " \t<>") {
		return errors.New("Enter the account's email address, for example you@example.com.")
	}
	if microsoftDomains[strings.ToLower(email[at+1:])] {
		return errors.New(microsoftNote)
	}
	return nil
}

// The connection test.

// imapTestResult is what "Test connection" reports.
type imapTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Inbox   string `json:"inbox,omitempty"`
	Sent    string `json:"sent,omitempty"`
	All     string `json:"all_mail,omitempty"`
}

// testIMAP logs in, lists the mailboxes and logs out. It changes nothing on
// the server or in MailBroker.
func (a *Admin) testIMAP(ctx context.Context, s store.IMAPSettings, password string) imapTestResult {
	sec := imapsrc.TLS
	if s.TLS == store.IMAPTLSStartTLS {
		sec = imapsrc.STARTTLS
	}
	ctx, cancel := context.WithTimeout(ctx, 2*a.imap.DialTimeout)
	defer cancel()
	c, err := imapsrc.Dial(ctx, imapsrc.Config{
		Host: s.Host, Port: s.Port, Security: sec, Username: s.Username, Password: password,
		TLSConfig: a.imap.TLSConfig, DialTimeout: a.imap.DialTimeout,
	})
	var boxes imapsrc.Mailboxes
	if err == nil {
		boxes, err = c.Mailboxes(ctx)
		c.Close()
	}
	if err != nil {
		msg := scrub(imapErrorText(err, s), password)
		// The error comes from imapsrc, which never includes the password;
		// scrub is a second guard.
		log.Printf("admin: IMAP test for %s at %s:%d: %s", s.Username, s.Host, s.Port, scrub(err.Error(), password))
		return imapTestResult{Message: msg}
	}
	res := imapTestResult{OK: true, Inbox: boxes.Inbox, Sent: boxes.Sent, All: boxes.All}
	found := []string{"the inbox (" + boxes.Inbox + ")"}
	if boxes.Sent != "" {
		found = append(found, "Sent ("+boxes.Sent+")")
	}
	if boxes.All != "" {
		found = append(found, "All Mail ("+boxes.All+")")
	}
	res.Message = "Signed in to " + s.Host + " and found " + joinAnd(found) + "."
	if boxes.Sent == "" {
		res.Message += " No Sent mailbox was found, so MailBroker can't see your replies from this account and every thread will look unanswered."
	}
	return res
}

func joinAnd(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// scrub removes the password from s, in case it was ever echoed.
func scrub(s, password string) string {
	if password == "" {
		return s
	}
	return strings.ReplaceAll(s, password, "[app password]")
}

// imapErrorText says in plain words what went wrong and what to do.
func imapErrorText(err error, s store.IMAPSettings) string {
	// Look only at what the server or network said, not at the sentinels'
	// own wording (ErrAuth's mentions "app password").
	text := err.Error()
	for _, s := range []error{imapsrc.ErrAuth, imapsrc.ErrConnection, imapsrc.ErrThrottled} {
		text = strings.ReplaceAll(text, s.Error(), "")
	}
	text = strings.ToLower(text)
	addr := s.Host + ":" + strconv.Itoa(s.Port)
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(text, sub) {
				return true
			}
		}
		return false
	}
	switch {
	case errors.Is(err, imapsrc.ErrThrottled):
		return "The server is limiting connections right now. Wait a few minutes, then try again."
	case errors.Is(err, imapsrc.ErrAuth):
		switch {
		case has("not enabled for imap", "imap access is disabled", "imap is disabled", "imap disabled", "enable imap", "imap access"):
			return "IMAP is turned off for this account at the provider. Turn on IMAP access in the provider's mail settings, then test again."
		case has("application-specific password", "app password", "web browser", "weblogin", "web login"):
			return "The provider refused your normal password. Two-step verification must be on, and you need an app password made for MailBroker: create one with the link above and paste it here."
		}
		return "Wrong email, username or app password: the server refused the sign-in. Paste an app password, not your normal password. " +
			"If you can't make one, turn on two-step verification first: providers offer app passwords only once it is on."
	case errors.Is(err, imapsrc.ErrConnection):
		switch {
		case has("starttls", "preauth"):
			return "The server at " + addr + " doesn't offer STARTTLS, and MailBroker never connects without encryption. Try TLS on port 993."
		case has("no such host"):
			return "There is no server called " + s.Host + ". Check the server name."
		case has("certificate", "x509"):
			return "The server's TLS certificate isn't valid for " + s.Host + ". Check the server name."
		case has("tls", "first record", "handshake", "record header"):
			return "The server at " + addr + " didn't answer with TLS. Check the port and the security setting: port 993 uses TLS, port 143 uses STARTTLS."
		}
		return "Couldn't reach " + addr + ": the server is unreachable. Check the server name and port, and that this Mac is online."
	case errors.Is(err, context.DeadlineExceeded):
		return "The server at " + addr + " didn't answer in time. Check the server name and port, then try again."
	}
	return "The server answered with an error: " + err.Error()
}

// Handlers.

// formView is what the page shows for an IMAP form that was posted:
// the values (never the password) and the test result or error.
type formView struct {
	Form imapForm
	Test *imapTestResult
}

// wantsJSON reports whether a fetch call asked for a JSON reply.
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func (a *Admin) imapDisabled(w http.ResponseWriter, r *http.Request) bool {
	if a.imap != nil {
		return false
	}
	a.accountsError(w, r, http.StatusServiceUnavailable, "IMAP accounts aren't enabled on this server.")
	return true
}

// imapTest is the "Test connection" button: it signs in and lists the
// mailboxes, and saves nothing. A fetch call (Accept: application/json)
// gets the result as JSON, so the password stays in the browser's field;
// a plain form post gets the page again, without the password.
func (a *Admin) imapTest(w http.ResponseWriter, r *http.Request) {
	if a.imapDisabled(w, r) {
		return
	}
	f := readIMAPForm(r)
	res, status := a.runFormTest(r, f, nil)
	if wantsJSON(r) {
		writeJSON(w, status, res)
		return
	}
	f.Password = ""
	a.renderIMAPForm(w, r, status, f, &res, "")
}

// runFormTest checks the form and tests the connection. acct is the account
// being edited (nil when adding); its stored password is used when the form
// leaves the password empty.
func (a *Admin) runFormTest(r *http.Request, f imapForm, acct *store.Account) (imapTestResult, int) {
	if acct == nil {
		if err := checkEmail(f.Email); err != nil {
			return imapTestResult{Message: err.Error()}, http.StatusBadRequest
		}
	}
	s, err := f.settings()
	if err != nil {
		return imapTestResult{Message: err.Error()}, http.StatusBadRequest
	}
	pw := f.Password
	if pw == "" && acct != nil {
		pw, err = secrets.LoadIMAPPassword(a.imap.Secrets, acct.Email)
		if err != nil {
			pw = ""
		}
	}
	if pw == "" {
		return imapTestResult{Message: "Paste the app password."}, http.StatusBadRequest
	}
	res := a.testIMAP(r.Context(), s, pw)
	if !res.OK {
		return res, http.StatusBadGateway
	}
	return res, http.StatusOK
}

// imapAdd saves a new IMAP account, after testing its connection. The
// password goes to the Keychain only.
func (a *Admin) imapAdd(w http.ResponseWriter, r *http.Request) {
	if a.imapDisabled(w, r) {
		return
	}
	f := readIMAPForm(r)
	fail := func(status int, msg string, res *imapTestResult) {
		f.Password = ""
		a.renderIMAPForm(w, r, status, f, res, msg)
	}
	if err := checkEmail(f.Email); err != nil {
		fail(http.StatusBadRequest, err.Error(), nil)
		return
	}
	if existing, err := a.store.GetAccountByEmail(r.Context(), f.Email); err == nil {
		if existing.Provider == mailsrc.ProviderIMAP {
			fail(http.StatusConflict, existing.Email+" is already added. Use its Edit or Reconnect form in the list above to change it.", nil)
		} else {
			fail(http.StatusConflict, existing.Email+" is already in the list, connected through the Gmail API, which MailBroker no longer uses. "+
				"Use its Switch to IMAP form in the list above instead of adding it again: that keeps its thread status, dismissals, groups and agent keys.", nil)
		}
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		writeServerError(w, "get account", err)
		return
	}
	res, status := a.runFormTest(r, f, nil)
	if !res.OK {
		fail(status, "", &res)
		return
	}
	s, _ := f.settings() // checked by runFormTest
	if err := secrets.SaveIMAPPassword(a.imap.Secrets, f.Email, f.Password); err != nil {
		log.Printf("admin: save IMAP password for %s: %v", f.Email, err)
		fail(http.StatusInternalServerError, "Saving the app password in the Keychain failed.", nil)
		return
	}
	acct, err := a.store.CreateIMAPAccount(r.Context(), f.Email, s)
	if err != nil {
		log.Printf("admin: create IMAP account %s: %v", f.Email, err)
		if derr := secrets.DeleteIMAPPassword(a.imap.Secrets, f.Email); derr != nil {
			log.Printf("admin: remove IMAP password for %s: %v", f.Email, derr)
		}
		fail(http.StatusInternalServerError, "Saving the account failed.", nil)
		return
	}
	a.audit(r, "admin.account.imap.add", fmt.Sprintf("%s %s:%d", acct.Email, s.Host, s.Port))
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=added&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// imapUpdate replaces an IMAP account's app password and, from the Edit
// form, its server settings. It is also Reconnect: a new password that
// works marks the account connected again. Fields the form leaves out keep
// their stored values; an empty password keeps the stored one.
func (a *Admin) imapUpdate(w http.ResponseWriter, r *http.Request) {
	if a.imapDisabled(w, r) {
		return
	}
	acct, ok := a.accountFromPath(w, r)
	if !ok {
		return
	}
	if acct.Provider != mailsrc.ProviderIMAP {
		a.accountsError(w, r, http.StatusConflict, acct.Email+" isn't an IMAP account.")
		return
	}
	f := readIMAPForm(r)
	f.Email = acct.Email
	if _, ok := r.PostForm["host"]; !ok { // the Reconnect form: password only
		f.Host, f.Port, f.TLS = acct.IMAP.Host, strconv.Itoa(acct.IMAP.Port), string(acct.IMAP.TLS)
		f.Username = acct.IMAP.Username
	}
	f.Preset = "other" // the Edit form shows the server settings themselves
	res, status := a.runFormTest(r, f, &acct)
	if !res.OK {
		a.accountsError(w, r, status, "Nothing was saved for "+acct.Email+". "+res.Message)
		return
	}
	s, _ := f.settings()
	replaced := f.Password != ""
	if replaced {
		if err := secrets.SaveIMAPPassword(a.imap.Secrets, acct.Email, f.Password); err != nil {
			log.Printf("admin: save IMAP password for %s: %v", acct.Email, err)
			a.accountsError(w, r, http.StatusInternalServerError, "Saving the app password in the Keychain failed.")
			return
		}
	}
	if s != acct.IMAP {
		if err := a.store.SetIMAPSettings(r.Context(), acct.ID, s); err != nil {
			writeServerError(w, "set IMAP settings", err)
			return
		}
	}
	if err := a.store.SetAccountState(r.Context(), acct.ID, store.AccountConnected, ""); err != nil {
		writeServerError(w, "set account state", err)
		return
	}
	acct, err := a.store.GetAccount(r.Context(), acct.ID)
	if err != nil {
		writeServerError(w, "get account", err)
		return
	}
	detail := fmt.Sprintf("%s %s:%d", acct.Email, s.Host, s.Port)
	if replaced {
		detail += " password replaced"
	}
	a.audit(r, "admin.account.imap.update", detail)
	a.accountChanged(r.Context(), acct)
	http.Redirect(w, r, fmt.Sprintf("%s/accounts?msg=updated&account=%d", Prefix, acct.ID), http.StatusSeeOther)
}

// checkIMAPAccount tests an IMAP account with its stored password, for the
// Check button: a refused login needs a reconnect with a new app password.
func (a *Admin) checkIMAPAccount(ctx context.Context, acct store.Account) (store.AccountState, string) {
	pw, err := secrets.LoadIMAPPassword(a.imap.Secrets, acct.Email)
	if err != nil {
		if errors.Is(err, secrets.ErrNotFound) {
			return store.AccountNeedsReconnect, "No app password is stored for this account. Enter a new one to reconnect."
		}
		log.Printf("admin: load IMAP password for %s: %v", acct.Email, err)
		return store.AccountError, "Reading the app password from the Keychain failed."
	}
	sec := imapsrc.TLS
	if acct.IMAP.TLS == store.IMAPTLSStartTLS {
		sec = imapsrc.STARTTLS
	}
	ctx, cancel := context.WithTimeout(ctx, 2*a.imap.DialTimeout)
	defer cancel()
	c, err := imapsrc.Dial(ctx, imapsrc.Config{
		Host: acct.IMAP.Host, Port: acct.IMAP.Port, Security: sec, Username: acct.IMAP.Username, Password: pw,
		TLSConfig: a.imap.TLSConfig, DialTimeout: a.imap.DialTimeout,
	})
	if err == nil {
		_, err = c.Mailboxes(ctx)
		c.Close()
	}
	switch {
	case err == nil:
		return store.AccountConnected, ""
	case errors.Is(err, imapsrc.ErrAuth):
		return store.AccountNeedsReconnect, scrub(imapErrorText(err, acct.IMAP), pw)
	default:
		return store.AccountError, scrub(imapErrorText(err, acct.IMAP), pw)
	}
}

// renderIMAPForm shows the Accounts page with a posted Add account form
// (without its password) and its test result or error.
func (a *Admin) renderIMAPForm(w http.ResponseWriter, r *http.Request, status int, f imapForm, res *imapTestResult, errMsg string) {
	f.Password = ""
	v := View{Error: errMsg}
	a.renderAccountsWith(w, r, status, v, &formView{Form: f, Test: res})
}
