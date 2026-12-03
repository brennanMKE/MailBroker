# MailBroker

![MailBroker: mail sorted into groups, with the threads that need a reply raised and tagged](docs/images/readme-hero.png)

MailBroker keeps your AI agents (Claude Code, Codex, OpenCode or any MCP client) on top of email from **groups** of people you define, such as everyone on a client project, without giving them your mail account.

It's a localhost server for macOS. It syncs the mail from your groups out of your mailbox (Gmail, iCloud, Fastmail, Yahoo or any other IMAP provider) into an encrypted local store, works out which threads need your reply and how overdue they are, and lets agents query that store with keys scoped to particular groups. Only the server talks to your mail provider. Agents never see your app password, any mail outside their groups, or a way to send.

The full design is in [docs/design.md](docs/design.md). Connecting each agent is covered in [docs/agents.md](docs/agents.md).

## What agents can do

Every agent call uses an agent key. A key is scoped to some groups, and an agent can't tell that other groups exist.

| Tool | REST | Purpose |
|---|---|---|
| `list_groups` | `GET /api/groups` | The groups this key can see, with their deadline and counts by status |
| `list_threads` | `GET /api/threads` | Thread summaries: subject, participants, last message, status, `due_at`, overdue |
| `get_thread` | `GET /api/threads/{thread_id}` | Messages with headers and trimmed plain text |
| `search` | `GET /api/search` | Full-text search over stored subjects and bodies |
| `overdue` | `GET /api/overdue` | Threads that need your reply, most overdue first |
| `mark_no_reply_needed` | `POST /api/threads/{thread_id}/no-reply-needed` | The only write. It's audited and can be undone in the web admin |

A thread **needs a reply** when a group member wrote to you (in To or Cc), the sender isn't automated, and nobody has replied since. Its deadline is set per group in **business days** (Monday to Friday in your time zone, minus the holidays you list). A thread is **waiting on them** when you wrote last. Every agent call is written to the audit log.

MailBroker sends no alerts itself. Run an agent on your own schedule and have it call `overdue` (see the example prompt in [docs/agents.md](docs/agents.md#scheduled-check-what-am-i-behind-on)).

## Security model

- **Read-only:** an IMAP app password is **not** limited: it can read, change, delete and send mail. The read-only guarantee comes from MailBroker itself. Its IMAP client opens mailboxes with `EXAMINE` (never `SELECT`), fetches with `BODY.PEEK[]` so mail is never marked read, and has no way to send `STORE`, `COPY`, `MOVE`, `EXPUNGE`, `APPEND`, `DELETE` or any other command that changes the mailbox. The agent API never talks to the mail server: agents read MailBroker's local copy, and `mark_no_reply_needed` changes only MailBroker's own reply status. Tests enforce both (see [docs/design.md](docs/design.md#read-only-mailbox-access-decided-2026-12-02-issue-0036)). Treat the app password like your account password, and revoke it at your provider when you stop using MailBroker. The app password opens the whole mailbox, so MailBroker does the group filtering, and only mail that matches a group is stored.
- **Secrets:** IMAP app passwords and the database key are kept in the macOS login Keychain, not in files. An app password is never written to the database, the logs or the audit log, and the web admin never shows it again after you save it. The database is SQLite encrypted as a whole with SQLCipher, including its full-text index.
- **Network:** MailBroker listens only on loopback and rejects any `Host` header that isn't localhost. It uses two ports:
  - the **agent port** (default 8025) serves MCP at `/mcp` and REST at `/api/`, and requires an agent key (`Authorization: Bearer mb_…`);
  - the **admin port** (default 8026) serves the web admin at `/admin/`, and serves no agent endpoints.

### Trust model: Touch ID on the admin, a sandbox around agents

The web admin asks for **Touch ID, or your Mac password**, before it shows anything. Any program on your Mac can reach `localhost`, including an agent's shell inside a sandbox, so being able to reach the admin port isn't enough to use it.

- **Logging in:** open the admin and you get the login page. It shows a short code, e.g. `K7MPQ2`, and an **Unlock with Touch ID** button. Click it and macOS asks: *"mailbroker" is trying to open the MailBroker admin. Only approve if you just clicked Unlock in your browser and this code matches: K7MPQ2*. Approve with Touch ID or your password, and you're back on the page you asked for.
- **Only approve a prompt you just asked for,** with the code your browser shows. If a MailBroker prompt appears when you didn't click Unlock, something on your Mac is trying to get in: cancel it, and check the **Audit log**, which records every login attempt (`admin.login`).
- A code works once, within 2 minutes. After 3 failed or cancelled prompts, logins pause for a minute (longer if it keeps happening). A login lasts 8 hours, until you click **Log out**, or until MailBroker restarts.
- The admin needs your logged-in Mac session to show the prompt; `make install` sets that up (`LimitLoadToSessionType Aqua`). If the prompt can't be shown, the login page says why.
- **Still run agents in a sandbox,** and allow them the **agent port only**. Deny them reads of MailBroker's data and logs: `~/Library/Application Support/MailBroker/` and `~/Library/Logs/MailBroker/`.
- The admin still defends against websites: every admin request must have a localhost `Host`, and every write a same-origin `Origin` (or `Sec-Fetch-Site: same-origin`) and a CSRF token.
- **Not covered:** an agent that controls your Mac's screen and keyboard (a computer-use agent) could click Unlock and type your password. Don't give such an agent your Mac while MailBroker is running.

[docs/agents.md](docs/agents.md) has the sandbox settings for Claude Code, Codex and OpenCode.

## 1. Make an app password (one time)

MailBroker reads mail over IMAP with an **app password**: a separate password you make for MailBroker at your provider. Your normal password won't work, and most providers offer app passwords only once **two-step verification is on**. The web admin's Accounts page has these links and fills in the server settings for you.

| Provider | IMAP server | Make an app password |
|---|---|---|
| Gmail | `imap.gmail.com:993` | Turn on [2-Step Verification](https://myaccount.google.com/signinoptions/twosv), then [App passwords](https://myaccount.google.com/apppasswords) ([help](https://support.google.com/accounts/answer/185833)) |
| iCloud | `imap.mail.me.com:993` | Two-factor authentication on, then [Apple Account](https://account.apple.com/account/manage) → Sign-In and Security → App-Specific Passwords ([help](https://support.apple.com/en-us/102654)) |
| Fastmail | `imap.fastmail.com:993` | Two-step verification on, then Settings → Privacy & Security → app passwords, with Mail (IMAP) access ([help](https://www.fastmail.help/hc/en-us/articles/360058752854-App-passwords)) |
| Yahoo | `imap.mail.yahoo.com:993` | Two-step verification on, then [Account security](https://login.yahoo.com/account/security) → Generate app password ([help](https://help.yahoo.com/kb/SLN15241.html)) |
| Other | your provider's | Choose **Other** and enter the server, port (993 with TLS or 143 with STARTTLS) and username |

**Outlook.com, Hotmail and Microsoft 365 aren't supported yet.** Microsoft no longer accepts app passwords for IMAP: it requires an OAuth sign-in, which MailBroker doesn't do yet.

An app password is **not limited**: it can read, change, delete and send mail. MailBroker's own code keeps it read-only (see [Security model](#security-model)). Revoke the app password at your provider when you stop using MailBroker.

### Switching from the Gmail API

Earlier versions read Gmail through the Gmail API, with an OAuth client from your own Google Cloud project. That connection is gone. An account connected that way stops syncing (its stored mail stays readable to agents), and the Accounts page shows it with a **Switch to IMAP** form:

1. Make a Gmail app password ([App passwords](https://myaccount.google.com/apppasswords); 2-Step Verification must be on).
2. On the Accounts page, paste it into the account's **Switch to IMAP** form. The server is already set to `imap.gmail.com`, port 993, TLS.
3. Click **Test connection**, then **Switch to IMAP**.

The switch keeps the same account, so thread status, dismissals ("no reply needed"), groups, aliases and agent keys all stay. MailBroker then reads the mail again over IMAP from each group's start date, and matches it to what it already stored by `Message-ID`. Then you can remove MailBroker's access at <https://myaccount.google.com/permissions>, delete the Google Cloud project you made for it, and delete `~/Library/Application Support/MailBroker/credentials.json`. MailBroker has already removed the OAuth token from the Keychain.

## 2. Install

MailBroker needs macOS, Go, and cgo (for SQLCipher and the Keychain).

```sh
make install                # build, sign, install, and start at login
make install SIGN_IDENTITY="MailBroker Local Signing"   # with a stable signing identity (see below)
make uninstall              # stop it and remove the plist and binary
make plist                  # print the launchd plist without installing anything
```

`make install` builds MailBroker, code-signs it, installs it to `~/Library/Application Support/MailBroker/bin/mailbroker`, and writes and loads a per-user launchd agent, `~/Library/LaunchAgents/com.mailbroker.plist`. That runs `mailbroker serve` at login and restarts it if it crashes. Logs (stdout and stderr) go to `~/Library/Logs/MailBroker/mailbroker.log`. After loading, the install checks `/healthz` on both ports. `make uninstall` keeps your logs, your data and the Keychain items.

To run it by hand instead: `make` (or `CGO_ENABLED=1 go build -o mailbroker ./cmd/mailbroker`), then `./mailbroker serve`.

### Code signing

The Keychain remembers which program may read MailBroker's items by its code signature. An unsigned or ad-hoc-signed binary gets a new identity whenever its code changes, so after a rebuild macOS asks again, "mailbroker wants to use your confidential information". A stable signing identity is meant to avoid that. The install signs with the identifier `com.mailbroker` (`SIGN_ID`) and the hardened runtime, and prints the designated requirement it used.

- **Developer ID** (if you're in the Apple Developer Program): create a "Developer ID Application" certificate in Xcode → Settings → Accounts → Manage Certificates, then pass its name as `SIGN_IDENTITY`. `security find-identity -v -p codesigning` lists the names you can use.
- **Local self-signed certificate** (free): open Keychain Access → Certificate Assistant → Create a Certificate…, name it e.g. `MailBroker Local Signing`, choose Identity Type **Self Signed Root** and Certificate Type **Code Signing**, and create it in the login keychain. Then `make install SIGN_IDENTITY="MailBroker Local Signing"`. If `codesign` reports the identity isn't valid, open the certificate in Keychain Access and set **Trust → Code Signing** to **Always Trust**.
- **Ad-hoc** (the default, `SIGN_IDENTITY=-`): works, but expect a Keychain prompt after each rebuild that changes the binary. Click **Always Allow**.

For a certificate identity, the designated requirement names the identifier and the certificate, so it stays the same across rebuilds. For ad-hoc signing it's the binary's hash (`cdhash H"…"`).

> **Not yet verified (issue 0022 is still open):** that a rebuild plus `make install` with a stable identity really brings up no Keychain prompt has not been tested on a real install. The install, launchd service, restart on crash and uninstall have been tested, with ad-hoc signing only. If you see a prompt after a signed rebuild, please add a note to issue 0022.

### Install settings

All optional, given as `make` variables or environment variables:

| Variable | Default | |
|---|---|---|
| `SIGN_IDENTITY` | `-` (ad-hoc) | codesign identity name or SHA-1 |
| `SIGN_ID` | `com.mailbroker` | code-signing identifier; keep it stable |
| `LABEL` | `com.mailbroker` | launchd label and plist name |
| `PREFIX` | `~/Library/Application Support/MailBroker` | the binary goes in `$PREFIX/bin` |
| `LOG_DIR` | `~/Library/Logs/MailBroker` | |
| `AGENTS_DIR` | `~/Library/LaunchAgents` | |
| `PORT` | (the config's `port`, 8025) | when set, the service runs `serve -port PORT` |
| `ADMIN_PORT` | (the config's `admin_port`, 8026) | when set, the service runs `serve -admin-port ADMIN_PORT` |
| `HEALTH_URL` | `http://localhost:${PORT:-8025}/healthz` | agent port, checked after loading; `none` skips both checks |
| `ADMIN_HEALTH_URL` | `http://localhost:${ADMIN_PORT:-8026}/healthz` | admin port, checked after loading |
| `SERVICE_ENV` | | extra `NAME=value` pairs for the service, space-separated |

`PORT` and `ADMIN_PORT` must be numbers and must differ. They're written into the plist only when set, so otherwise the config file decides.

To check on the service: `launchctl print gui/$(id -u)/com.mailbroker`, `curl http://localhost:8025/healthz` (and `:8026` for the admin), and `tail -f ~/Library/Logs/MailBroker/mailbroker.log`.

## 3. Configure (optional)

Everything you manage day to day (accounts, groups, keys, time zone, holidays) lives in the encrypted database and is set in the web admin. The config file only covers ports and paths, and it's optional: with no file, every setting takes its default.

MailBroker looks for it in this order: the `-config` flag, then `$MAILBROKER_CONFIG`, then `~/Library/Application Support/MailBroker/config.json`.

```json
{
  "port": 8025,
  "admin_port": 8026,
  "database": "~/Library/Application Support/MailBroker/mailbroker.db",
  "sync_interval": "5m"
}
```

| Key | Default | |
|---|---|---|
| `port` | `8025` | the agent port (MCP and REST) |
| `admin_port` | `8026` | the admin port (web admin); must differ from `port` |
| `database` | `mailbroker.db` in the data folder | the SQLCipher database |
| `sync_interval` | `5m` | how often each account is checked for new mail, as a Go duration; at least `30s` |

Paths may start with `~/`. Relative paths are resolved against the config file's folder. Unknown keys are an error (the prototype's `listen`, `api_key`, `token_file`, `addresses` and `domains` are gone). `credentials_file`, from the removed Gmail API connection, is still accepted and ignored.

### Commands

```
mailbroker [-config path] serve [-port N] [-admin-port N]
mailbroker [-config path] mcp [-port N]
mailbroker version
```

- `serve` runs MCP and REST on the agent port and the web admin on the admin port, and prints both URLs. `-port` and `-admin-port` override the config.
- `mcp` is MCP over stdio for agents that launch their server as a command. It's a thin client: it forwards to the running server's agent port, using the key in `$MAILBROKER_KEY`. It never opens the database, the Keychain or the rest of the config, so **`serve` must be running**. It finds the agent port from `-port`, then `$MAILBROKER_PORT`, then the config file's `port`, then 8025.
- `version` prints the version.

## 4. First run

1. Open **<http://localhost:8026/>** (it redirects to `/admin/`). Use `localhost`, not `127.0.0.1`: admin writes are accepted only from the `localhost` origin. Log in with Touch ID or your Mac password (see [Trust model](#trust-model-touch-id-on-the-admin-a-sandbox-around-agents)). Until setup is done, the home page is a checklist of the steps below, each marked done or to do; after that it shows a short status summary.
2. **Accounts:** choose your provider, enter your email address and the app password from step 1, and click **Test connection**. MailBroker signs in and reports the mailboxes it found (inbox, Sent and, on Gmail, All Mail) without saving anything; errors say what to fix (wrong password, two-step verification, IMAP turned off, server unreachable). Then click **Save account**: the password goes to the Keychain and the account starts syncing. If the provider later refuses the password, the account shows **Needs reconnect** with a field for a new app password. **Edit** changes the server settings or replaces the password; the saved one is never shown.
3. **Groups:** create a group, e.g. "Boat Project". Add its members as email addresses or domains (a domain also matches its subdomains), a start date (how far back to sync, 90 days by default) and a reply deadline in business days. MailBroker backfills the group's mail, and keeps it current every `sync_interval`.
4. **Settings:** set your time zone and holidays, which the business-day deadlines use.
5. **Agent keys:** create a key, name it after the agent, and choose the groups it may see. The key (`mb_…`) is **shown once**, with ready-to-paste setup for Claude Code, Codex and OpenCode over HTTP and stdio, the sandbox rules, and an example scheduled prompt. Reloading that page doesn't make a second key. You can change its groups or revoke it later.
6. **Threads** lists threads by group and status, where you can dismiss one (no reply needed) or undo a dismissal. **Audit log** shows every agent call and admin change.

## 5. Connect an agent

Over HTTP, point the agent at `http://localhost:8025/mcp` with the header `Authorization: Bearer mb_…`. For Claude Code:

```sh
claude mcp add --transport http mailbroker http://localhost:8025/mcp \
  --header "Authorization: Bearer mb_…"
```

Over stdio, the agent runs `mailbroker mcp` with the key in `MAILBROKER_KEY`. `serve` must be running:

```sh
claude mcp add mailbroker --env MAILBROKER_KEY=mb_… -- \
  "$HOME/Library/Application Support/MailBroker/bin/mailbroker" mcp
```

If the agent port isn't 8025, add `-port N` after `mcp`, or `--env MAILBROKER_PORT=N`. Pass the port that way inside a sandbox too, so `mcp` doesn't try to read `config.json` from the data folder the sandbox denies.

[docs/agents.md](docs/agents.md) covers Claude Code, Codex and OpenCode over both transports, each tool's sandbox settings, and an example scheduled prompt.

## Layout

```
cmd/mailbroker/        serve, mcp (stdio), version; config file
internal/app/          assembles store, sync, admin and agent API on two loopback ports
internal/store/        SQLCipher database, migrations, queries
internal/secrets/      Keychain access
internal/mailsrc/      the provider-neutral mail source interface
internal/imapsrc/      read-only IMAP client and mail source
internal/mimetext/     MIME → plain text, quote trimming, attachments
internal/model/        groups, matching, thread status classifier
internal/bizdays/      business-day math
internal/sync/         backfill, incremental sync, re-match
internal/admin/        web admin (admin port)
internal/agentapi/     key auth, MCP tools, REST (agent port)
internal/mcpproxy/     the stdio client behind `mailbroker mcp`
internal/e2e/          end-to-end tests against an in-process IMAP server
scripts/               launchd install and uninstall
```

Development: `make test` runs `gofmt -l .`, `go vet ./...` and `go test ./...`. Tests never reach a real mail server.
