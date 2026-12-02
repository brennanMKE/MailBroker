# Gmail API Access from Go (Personal Gmail Account)

How to let a Go program read and act on a personal `@gmail.com` mailbox through the Gmail API: requirements, granting access, and what the API can do.

## 1. Requirements

| Requirement | Notes |
|---|---|
| Google account with Gmail | Your personal `@gmail.com` account. |
| Google Cloud project | Free. Create at https://console.cloud.google.com. No billing account needed for Gmail API. |
| Gmail API enabled | APIs & Services > Library > "Gmail API" > Enable. |
| OAuth consent screen (Google Auth Platform) | Required before you can create a client. |
| OAuth client ID of type **Desktop app** | Downloaded as `credentials.json`. |
| Go toolchain | Current stable Go. |
| Go modules | `google.golang.org/api/gmail/v1`, `golang.org/x/oauth2`, `golang.org/x/oauth2/google`, `google.golang.org/api/option` |

```sh
go get google.golang.org/api/gmail/v1 golang.org/x/oauth2 golang.org/x/oauth2/google google.golang.org/api/option
```

### What does not work for a personal account

- **Service accounts.** A service account cannot access a consumer Gmail mailbox. Domain-wide delegation only exists for Google Workspace domains. For `@gmail.com` you must use OAuth 2.0 user consent.
- **API keys.** Gmail data is private user data; API keys are not accepted.
- **App passwords / IMAP** are a separate path (IMAP/SMTP), not the Gmail API.

## 2. Granting a program access (one-time setup)

### 2.1 Google Cloud Console steps

1. **Create a project** (e.g. `gmail-tools`).
2. **Enable the Gmail API** for that project.
3. **Google Auth Platform > Branding**: set app name and support email.
4. **Audience**:
   - User type: **External** (the only option for a personal Gmail account; **Internal** is only for Workspace orgs).
   - Publishing status: leave as **Testing**.
   - **Test users**: add your own Gmail address. While in Testing, only listed test users (max 100) can authorize.
5. **Data Access**: add the scopes you plan to request (see section 3). Optional for Testing, but keeps the consent screen accurate.
6. **Clients > Create Client**: type **Desktop app**. Download the JSON and save as `credentials.json` next to your program (do not commit it).

### 2.2 The consent flow

1. Program builds an authorization URL with the scopes it needs and `access_type=offline` (so a refresh token is returned).
2. You open it in a browser, sign in, and see an "Google hasn't verified this app" warning. Click **Advanced > Go to (app name)**. This is expected for an unverified personal app.
3. You approve the scopes. Google redirects to a loopback address (`http://127.0.0.1:<port>`) the program is listening on, carrying an authorization code. (The old copy-paste "out of band" flow is deprecated; use loopback.)
4. Program exchanges the code for an **access token** (about 1 hour) and a **refresh token**, and stores them (e.g. `token.json`, mode `0600`).
5. Later runs load `token.json`; the `oauth2` library refreshes access tokens automatically.

If you change scopes, delete `token.json` and re-authorize.

### 2.3 The 7-day refresh token limit (important)

For an **External** app in **Testing** status, authorizations expire **7 days** after consent, and the refresh token stops working (`invalid_grant`). Your options:

| Option | Effect | Cost |
|---|---|---|
| Stay in Testing, re-consent weekly | Simplest. Detect `invalid_grant`, delete `token.json`, rerun the browser flow. | Manual step every 7 days. |
| Switch publishing status to **In production** without verification | Refresh tokens become long-lived. Unverified-app warning still shows; capped at 100 users for sensitive/restricted scopes. Google may require branding info (homepage, privacy policy URLs) before allowing publish. | Some console friction; Gmail read scopes are **restricted**, so you are relying on the personal-use allowance, not verification. |
| Full verification | Required only for public apps using sensitive/restricted scopes; restricted scopes also require a third-party security assessment. | Not worth it for personal use. |

For a personal tool, the practical choice is Testing with weekly re-consent, or In production unverified if Google lets you publish with minimal branding.

### 2.4 Revoking access

https://myaccount.google.com/permissions lists the app; remove it there. Or revoke the token programmatically at `https://oauth2.googleapis.com/revoke`.

## 3. Scopes (choose the narrowest)

| Scope | Allows | Classification |
|---|---|---|
| `gmail.labels` | View and modify labels | Non-sensitive |
| `gmail.send` | Send mail only (no reading) | Sensitive |
| `gmail.metadata` | Labels and headers, **no bodies**; no `q` search | Restricted |
| `gmail.readonly` | Read messages, threads, settings | Restricted |
| `gmail.compose` | Create and send drafts and messages | Restricted |
| `gmail.insert` | Insert messages into mailbox | Restricted |
| `gmail.modify` | Read, compose, send, label, trash. No permanent delete | Restricted |
| `gmail.settings.basic` | Filters, vacation, forwarding, send-as, IMAP/POP settings | Restricted |
| `gmail.settings.sharing` | Delegation and sensitive sharing settings | Restricted (Workspace admin use) |
| `https://mail.google.com/` | Everything, including permanent delete bypassing Trash | Restricted |

Prefix the short names with `https://www.googleapis.com/auth/`. The Go package exposes constants: `gmail.GmailReadonlyScope`, `gmail.GmailModifyScope`, `gmail.GmailSendScope`, `gmail.GmailLabelsScope`, `gmail.GmailMetadataScope`, `gmail.GmailComposeScope`, `gmail.GmailInsertScope`, `gmail.GmailSettingsBasicScope`, `gmail.MailGoogleComScope`.

Typical picks: read-only tooling uses `gmail.readonly`; triage/labeling bots use `gmail.modify`; notifier scripts use `gmail.send`.

## 4. Supported actions

All calls are under `users/{userId}`; use `"me"` for the authenticated account.

### Messages (`srv.Users.Messages`)
- `List` with Gmail search syntax via `q` (e.g. `from:foo newer_than:7d has:attachment`), `labelIds`, paging.
- `Get` with `format`: `minimal`, `metadata`, `full`, `raw` (RFC 2822, base64url).
- `Send` (raw RFC 2822 message), `Insert` (add without sending), `Import` (add with spam/inbox classification as if received).
- `Modify` (add/remove labels on one message), `BatchModify` (up to 1000 IDs).
- `Trash`, `Untrash`.
- `Delete`, `BatchDelete` (permanent; requires `https://mail.google.com/`).
- `Attachments.Get` (attachment bodies by ID).

### Threads (`srv.Users.Threads`)
- `List`, `Get`, `Modify`, `Trash`, `Untrash`, `Delete`.

### Labels (`srv.Users.Labels`)
- `List`, `Get`, `Create`, `Update`, `Patch`, `Delete`. System labels include `INBOX`, `UNREAD`, `STARRED`, `IMPORTANT`, `SPAM`, `TRASH`, `SENT`, `DRAFT`, `CATEGORY_*`.

### Drafts (`srv.Users.Drafts`)
- `List`, `Get`, `Create`, `Update`, `Delete`, `Send`.

### Sync and notifications
- `srv.Users.GetProfile`: email address, message/thread counts, current `historyId`.
- `srv.Users.History.List`: changes since a `historyId` (messages added/deleted, labels changed). The efficient way to do incremental sync instead of re-listing.
- `srv.Users.Watch` / `srv.Users.Stop`: push notifications to a **Cloud Pub/Sub** topic when the mailbox changes. Requires a Pub/Sub topic that grants publish rights to `gmail-api-push@system.gserviceaccount.com`. Watches expire and must be renewed at least every 7 days (daily is recommended). Pub/Sub may incur cost at high volume; polling `History.List` is a fine alternative for one mailbox.

### Settings (`srv.Users.Settings`, needs `gmail.settings.basic`)
- Filters (`Filters.List/Get/Create/Delete`), forwarding addresses, auto-forwarding, IMAP and POP settings, language, vacation responder, send-as aliases and signatures, delegates (Workspace only).

### Not supported
- Creating Gmail accounts, changing passwords, or managing Google account security.
- Server-side full-text search beyond Gmail's own `q` syntax.
- Delegation and S/MIME/client-side encryption features are effectively Workspace-only.

## 5. Quotas

- Per project: 1,200,000 quota units per minute.
- Per user: 6,000 quota units per minute.
- Exceeding either returns `403 User rate limit exceeded` (or `429`). Retry with exponential backoff.
- Each method has a unit cost (sends and batch operations cost more than reads). See the per-method table: https://developers.google.com/workspace/gmail/api/reference/quota

## 6. Go example: authorize with loopback and list recent messages

```go
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

const tokenFile = "token.json"

func main() {
	ctx := context.Background()

	b, err := os.ReadFile("credentials.json")
	if err != nil {
		log.Fatalf("read credentials: %v", err)
	}
	cfg, err := google.ConfigFromJSON(b, gmail.GmailReadonlyScope)
	if err != nil {
		log.Fatalf("parse credentials: %v", err)
	}

	tok, err := loadToken(tokenFile)
	if err != nil {
		tok, err = authorize(ctx, cfg)
		if err != nil {
			log.Fatalf("authorize: %v", err)
		}
		if err := saveToken(tokenFile, tok); err != nil {
			log.Fatalf("save token: %v", err)
		}
	}

	// Wrap the token source so refreshed tokens are persisted.
	ts := &savingTokenSource{base: cfg.TokenSource(ctx, tok), last: tok}
	srv, err := gmail.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		log.Fatalf("gmail service: %v", err)
	}

	res, err := srv.Users.Messages.List("me").Q("newer_than:2d").MaxResults(10).Do()
	if err != nil {
		// invalid_grant here usually means the 7-day Testing expiry: delete token.json and rerun.
		log.Fatalf("list: %v", err)
	}
	for _, m := range res.Messages {
		msg, err := srv.Users.Messages.Get("me", m.Id).
			Format("metadata").MetadataHeaders("From", "Subject").Do()
		if err != nil {
			log.Printf("get %s: %v", m.Id, err)
			continue
		}
		var from, subj string
		for _, h := range msg.Payload.Headers {
			switch h.Name {
			case "From":
				from = h.Value
			case "Subject":
				subj = h.Value
			}
		}
		fmt.Printf("%s | %s | %s\n", m.Id, from, subj)
	}
}

// authorize runs the installed-app loopback flow with PKCE.
func authorize(ctx context.Context, cfg *oauth2.Config) (*oauth2.Token, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	cfg.RedirectURL = fmt.Sprintf("http://%s/", ln.Addr().String())

	verifier := oauth2.GenerateVerifier()
	state := oauth2.GenerateVerifier() // random string
	url := cfg.AuthCodeURL(state,
		oauth2.AccessTypeOffline,
		oauth2.ApprovalForce, // ensures a refresh token is issued
		oauth2.S256ChallengeOption(verifier),
	)
	fmt.Println("Open this URL in your browser:\n", url)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state {
			errCh <- errors.New("state mismatch")
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		}
		if e := q.Get("error"); e != "" {
			errCh <- errors.New(e)
			fmt.Fprintln(w, "Authorization failed. You can close this tab.")
			return
		}
		codeCh <- q.Get("code")
		fmt.Fprintln(w, "Authorized. You can close this tab.")
	})}
	go srv.Serve(ln)
	defer srv.Shutdown(ctx)

	select {
	case code := <-codeCh:
		return cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	case err := <-errCh:
		return nil, err
	}
}

type savingTokenSource struct {
	base oauth2.TokenSource
	last *oauth2.Token
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	t, err := s.base.Token()
	if err != nil {
		return nil, err
	}
	if t.AccessToken != s.last.AccessToken {
		_ = saveToken(tokenFile, t)
		s.last = t
	}
	return t, nil
}

func loadToken(path string) (*oauth2.Token, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	t := &oauth2.Token{}
	return t, json.NewDecoder(f).Decode(t)
}

func saveToken(path string, t *oauth2.Token) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(t)
}
```

### Sending a message

```go
import "encoding/base64"

raw := "From: me@gmail.com\r\n" +
	"To: someone@example.com\r\n" +
	"Subject: Hello from Go\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n\r\n" +
	"Body text here."
msg := &gmail.Message{Raw: base64.URLEncoding.EncodeToString([]byte(raw))}
_, err := srv.Users.Messages.Send("me", msg).Do() // needs gmail.send, compose, modify, or mail.google.com
```

For attachments or HTML, build a MIME multipart message (e.g. with `mime/multipart` or a library such as `github.com/emersion/go-message`) and base64url-encode the result.

### Labeling / archiving

```go
// Archive = remove INBOX; mark read = remove UNREAD. Needs gmail.modify.
_, err := srv.Users.Messages.Modify("me", id, &gmail.ModifyMessageRequest{
	RemoveLabelIds: []string{"INBOX", "UNREAD"},
	AddLabelIds:    []string{labelID},
}).Do()
```

## 7. Security notes

- Treat `credentials.json` and `token.json` as secrets. Add both to `.gitignore`. On macOS, consider storing the refresh token in the Keychain instead of a file.
- A refresh token with `gmail.modify` or `mail.google.com` is full control of your mailbox. Request the narrowest scope that works.
- Google limits outstanding refresh tokens per account per client (currently 100); older ones are silently invalidated. Reuse one stored token rather than re-authorizing repeatedly.
- For headless machines (e.g. a Mac mini over SSH), run the consent flow once on a machine with a browser, then copy `token.json`, or SSH port-forward the loopback port.

## 8. References

- Go quickstart: https://developers.google.com/workspace/gmail/api/quickstart/go
- Scopes: https://developers.google.com/workspace/gmail/api/auth/scopes
- API reference: https://developers.google.com/workspace/gmail/api/reference/rest
- Quotas: https://developers.google.com/workspace/gmail/api/reference/quota
- Push notifications: https://developers.google.com/workspace/gmail/api/guides/push
- Sync with history: https://developers.google.com/workspace/gmail/api/guides/sync
- OAuth for installed apps: https://developers.google.com/identity/protocols/oauth2/native-app
- Production readiness / publishing status: https://developers.google.com/identity/protocols/oauth2/production-readiness/overview
- Go package docs: https://pkg.go.dev/google.golang.org/api/gmail/v1
