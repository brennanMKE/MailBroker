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
