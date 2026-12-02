# MailBroker

![MailBroker: mail sorted into groups, with the threads that need a reply raised and tagged](docs/images/readme-hero.png)

A localhost gateway that lets AI agents ask one question of your Gmail: **"Did I get mail from these senders?"** It reports sender, subject, time, unread state and a Gmail link, only for addresses and domains you list. It can't read message bodies, send, delete or change anything.

One server, three surfaces:

| Surface | Where | For |
|---|---|---|
| MCP (streamable HTTP) | `http://127.0.0.1:8025/mcp` | agents that connect over HTTP |
| MCP (stdio) | `mailbroker mcp` | agents that launch the server themselves |
| REST | `GET /api/senders`, `GET /api/messages?since=24h&unread=true&sender=x.com` | scripts |
| Web | `http://127.0.0.1:8025/` | you |

## How access is limited

1. **Google side:** the OAuth token has only the `gmail.metadata` scope. Google refuses message bodies, attachments, sending and changes for this token, whatever code uses it.
2. **MailBroker side:** every request goes through `internal/broker`, which drops anything not from a watched sender. The watch list is in your config file. Agents can read it but can't change it.
3. **Network:** it listens only on loopback, requires a bearer API key on `/api` and `/mcp`, and rejects any Host header that isn't localhost (this blocks DNS-rebinding attacks).

Keep `~/.config/mailbroker/` out of reach of agents that have shell access. An agent that can read `token.json` could call Gmail directly. The token is still metadata-only, but it would get around the watch list.

## 1. Set up Google Cloud (one time)

There's no API key for Gmail. Service accounts and API keys can't reach a personal `@gmail.com` mailbox, so access always goes through OAuth user consent. Full background: [docs/gmail-api-go.md](docs/gmail-api-go.md).

1. Go to <https://console.cloud.google.com/> and create a project, e.g. "MailBroker". No billing account is needed.
2. **APIs & Services → Library**: enable **Gmail API**.
3. **Google Auth Platform → Branding**: set an app name and a support email.
4. **Audience**: choose **External** (the only option for a personal account) and add your Gmail address under **Test users**.
5. **Data Access**: add `https://www.googleapis.com/auth/gmail.metadata`.
6. **Clients → Create client → Desktop app**. Download the JSON and save it as `~/.config/mailbroker/credentials.json`.

At consent you'll see *"Google hasn't verified this app"*. That's expected for a personal app: click **Advanced → Go to MailBroker**.

**The 7-day limit:** while the app's publishing status is *Testing*, Google expires the authorization after 7 days. MailBroker then reports `run mailbroker auth again`. You have two options:

- Stay in Testing and re-run `mailbroker auth` weekly.
- Under **Audience**, click **Publish app** (*In production*, unverified) to get a long-lived refresh token. Google may ask for branding details first. `gmail.metadata` is a restricted scope, so this relies on the personal-use allowance (up to 100 users), not on verification.

To revoke access, go to <https://myaccount.google.com/permissions>. If you change scopes, delete `token.json` and re-authorize.

## 2. Configure

```sh
mkdir -p ~/.config/mailbroker
cp config.example.json ~/.config/mailbroker/config.json
go run ./cmd/mailbroker keygen        # paste into api_key
$EDITOR ~/.config/mailbroker/config.json   # set addresses / domains
```

A domain also matches its subdomains (`mybank.com` matches `alerts.mybank.com`).

## 3. Authorize and run

```sh
go build -o mailbroker ./cmd/mailbroker
./mailbroker auth     # opens a consent URL; saves token.json (0600)
./mailbroker serve    # http://127.0.0.1:8025
```

## 4. Connect an agent

Claude Code over HTTP:

```sh
claude mcp add --transport http mailbroker http://127.0.0.1:8025/mcp \
  --header "Authorization: Bearer $(jq -r .api_key ~/.config/mailbroker/config.json)"
```

Or over stdio. With stdio, no server needs to be running and no API key is used:

```sh
claude mcp add mailbroker -- "$PWD/mailbroker" mcp
```

Tools:

- `list_watched_senders`: the addresses and domains that are watched.
- `check_mail { since_hours?, unread_only?, sender? }`: matching messages, newest first. `sender` must be on the watch list, or the call is refused.

## Run in the background (launchd)

`make install` builds MailBroker (cgo is required for SQLCipher and the Keychain), code-signs it, installs it to `~/Library/Application Support/MailBroker/bin/mailbroker`, and writes and loads a per-user launchd agent, `~/Library/LaunchAgents/com.mailbroker.plist`, which runs `mailbroker serve` at login and restarts it if it crashes. Logs (stdout and stderr) go to `~/Library/Logs/MailBroker/mailbroker.log`. `make uninstall` unloads the agent and removes the plist and the binary. It keeps your logs, your data and the Keychain items.

```sh
make install SIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)"
make uninstall
make plist          # print the plist without installing anything
```

### Two ports

`serve` listens on two loopback ports and prints both URLs:

- the **agent port** (`port`, default 8025): MCP at `/mcp` and REST at `/api/`, for agents with a key;
- the **admin port** (`admin_port`, default 8026): the web admin at `http://localhost:8026/admin/`, for you.

The admin has no login: the agent sandbox is the trust boundary (see `docs/design.md`, "Trust boundary"). Allow agents the agent port only, never the admin port, and deny them MailBroker's data folder and logs. Open the admin as `http://localhost:…`, not `127.0.0.1`: admin writes are accepted only from the `localhost` origin (a `127.0.0.1` page load is redirected there).

### Code signing

The Keychain remembers which program may read MailBroker's items by its code signature. An unsigned or ad-hoc-signed binary gets a new identity whenever its code changes, so after a rebuild macOS asks again, "mailbroker wants to use your confidential information". Sign with a stable identity to avoid that. The install signs with the identifier `com.mailbroker` (`SIGN_ID`) and the hardened runtime, and prints the designated requirement it used.

- **Developer ID** (if you're in the Apple Developer Program): create a "Developer ID Application" certificate in Xcode → Settings → Accounts → Manage Certificates, then pass its name as `SIGN_IDENTITY`. `security find-identity -v -p codesigning` lists the names you can use.
- **Local self-signed certificate** (free): open Keychain Access → Certificate Assistant → Create a Certificate…, name it e.g. `MailBroker Local Signing`, choose Identity Type **Self Signed Root** and Certificate Type **Code Signing**, and create it in the login keychain. Then `make install SIGN_IDENTITY="MailBroker Local Signing"`. If `codesign` reports the identity isn't valid, open the certificate in Keychain Access and set **Trust → Code Signing** to **Always Trust**.
- **Ad-hoc** (the default, `SIGN_IDENTITY=-`): works, but expect a Keychain prompt after each rebuild that changes the binary. Click **Always Allow**.

The designated requirement for a certificate identity names the identifier and the certificate, so it stays the same across rebuilds. For ad-hoc signing it's the binary's hash (`cdhash H"…"`).

### Settings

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

To check on the service: `launchctl print gui/$(id -u)/com.mailbroker`, `curl http://localhost:8025/healthz` (and `:8026` for the admin), and `tail -f ~/Library/Logs/MailBroker/mailbroker.log`.

## Design notes

- **Why no Gmail search?** The metadata scope doesn't allow Gmail's `q` search, so MailBroker lists recent message IDs in `label` and fetches only the `From` and `Subject` headers, at most `max_scan` messages per query, 8 at a time. Headers are cached in memory. Switching to `gmail.readonly` would allow `from:` searches, but the token could then read every message body. Metadata is the safer trade.
- **Quota:** the per-user limit is 6,000 units a minute, and each header fetch costs 5. The cache keeps repeated queries cheap. Rate-limit errors (429, or 403 `rateLimitExceeded`) are retried with exponential backoff.
- **Time window:** defaults to 24h and is capped at 7 days.
- `hide_subject: true` reports only who sent mail and when.

## Layout

```
cmd/mailbroker/        CLI: keygen, auth, serve, mcp
internal/config/       config file loading
internal/broker/       policy: watch-list matching, filtering (tested)
internal/gmailsrc/     OAuth flow + metadata-only Gmail reads
internal/server/       REST, MCP tools, web UI (static/), auth + host guards
```

## Next ideas

- Push instead of poll: poll `users.history.list` from a stored `historyId` (simple for one mailbox), or use `users.watch` with Pub/Sub, then raise a notification when new watched mail arrives.
- Store the refresh token in the macOS Keychain instead of `token.json`.
- A `launchd` plist so `serve` starts at login.
