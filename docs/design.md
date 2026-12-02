# MailBroker design

MailBroker lets AI agents (Claude Code, Codex, OpenCode or any MCP client) keep you on top of email from defined **groups** of people, such as everyone on a client project, without ever giving them access to your Gmail account. Agents read a filtered local copy. Only the MailBroker server talks to Gmail.

Decided 2026-12-01. Gmail API background: [gmail-api-go.md](gmail-api-go.md).

## Goals

- Group related senders: a **group** (e.g. "Boat Project") is a set of email addresses and domains. A domain also matches its subdomains. An address may belong to several groups.
- Answer questions about group mail, including message content.
- Track replies: tell you when you owe a reply and how overdue it is, and when you're waiting on them.
- Agents never touch Gmail, the token, or mail outside the groups their key allows.

## Roles and boundaries

| Actor | Can | Cannot |
|---|---|---|
| You, in the web UI (admin port, unsandboxed) | Add mail accounts (IMAP with an app password, or the older Gmail API); manage groups, agent keys, time zone and holidays; dismiss and undo; view the audit log | — |
| Agent (API key, MCP or REST) | Read threads and messages in the groups its key allows; mark a thread "no reply needed" | Change groups, keys or settings; see other groups; reach Gmail; send |
| MailBroker server | Sync from Gmail with the `gmail.readonly` scope | Send, modify or delete mail (no such scope) |

The `gmail.readonly` scope covers the whole mailbox on Google's side. Group filtering is enforced by MailBroker, and the token is kept from agents by the Keychain.

### Trust boundary: the agent sandbox (decided 2026-12-01)
Agents run under sandbox restrictions, and MailBroker doesn't. **The sandbox, not a MailBroker login, separates you from your agents.** Anything unsandboxed (you, your shell, your browser) is trusted, exactly as it is for the rest of your account. So:

- The admin UI has **no login**: no passkeys, sessions or setup code. It listens on its own **admin port**, which agent sandboxes must not allow.
- Agents reach MailBroker only through the **agent port** (MCP and REST, with a group-scoped key) or through stdio `mailbroker mcp`. Stdio is a thin client that forwards to the agent port, so it never opens the database or Keychain, even if it runs inside a sandbox.
- Agent sandboxes must also deny reads of MailBroker's data directory and logs.
- Browser-level attacks still apply (any website can send requests to `localhost`), so every admin request is checked for a localhost `Host`, and every admin write for a matching `Origin` (or `Sec-Fetch-Site: same-origin`).
- Not covered: agents that drive your real, unsandboxed browser (e.g. browser-extension or computer-use agents) could use the admin page. If you start using those, add a Touch ID prompt (LocalAuthentication) on admin writes.

## Decisions

### Mail access (provider-neutral, decided 2026-12-02)
- Sync reads every account through one provider-neutral interface, `mailsrc.Source` (`internal/mailsrc`): identify the account and its change cursor (`Profile`), list its other addresses (`Aliases`), search for mail from, to or cc a set of addresses and domains since a date (`Search`), fetch a thread's headers (`Thread`) or one full message (`Message`), and list what changed since an opaque per-account cursor (`Changes`). Each message says whether you sent it (`FromMe`) and whether it is a draft.
- Each account has a `provider`: `gmail_api` (the Gmail REST API, below) or `imap` (standard IMAP with an app password; host, port, username and TLS mode are stored per account, the password in the Keychain). IMAP is being added in M6; the Gmail API stays as one implementation until it is retired.
- IDs, cursors and labels are the source's own and opaque to sync: Gmail message and thread IDs, the history ID as the cursor, label IDs for display only.

### Gmail API access
- Scope: `gmail.readonly`, requested only by the server. OAuth uses a Desktop-app client with a loopback redirect and PKCE.
- You connect an account from the web UI. Start with one account; the data model is multi-account from the start (every row carries `account_id`).
- Refresh tokens are stored in the macOS Keychain, not in files. Handle `invalid_grant` (the 7-day expiry while the OAuth app is in Testing) by showing "reconnect" in the web UI and in the agent tools' status.

### Storage
- SQLite encrypted as a whole file with SQLCipher (cgo), so the FTS index is encrypted too. The database key is generated on first run and stored in the Keychain.
- Stored per message: the headers (From, To, Cc, Subject, Date, Message-ID, List-Unsubscribe and Auto-Submitted), the source's message and thread IDs (`source_id`), `from_me` and `draft` as the source reported them at sync time, the provider's labels or flags (display only), and the plain-text body with quoted replies trimmed. Attachments are recorded by name, MIME type and size only, never downloaded.
- Only mail that matches some group is stored.

### Sync
- **Backfill:** when a group is created, or members are added, search the source for mail from, to or cc any member since the group's start date (set per group, default 90 days back). For the Gmail API that is `from:`/`to:`/`cc:` with `after:`.
- **Incremental:** every few minutes, ask the source for changes since the stored cursor (Gmail API: `users.history.list` from the `historyId`). If the cursor has expired (`mailsrc.ErrCursorExpired`; Gmail answers 404), fall back to a backfill from the group start dates.
- **Membership changes:** when a group's members change, re-match the stored messages and backfill the new members.
- Rate limits are retried with exponential backoff inside each source (Gmail API: `internal/gmailsrc/retry.go`; IMAP: throttling and dropped connections in `imapsrc.Source`). A source whose credentials stop working returns `mailsrc.ErrReauth`, and the account is marked "reconnect".
- Threads come from the source's native thread IDs when it has them (Gmail's `threadId`, or `X-GM-THRID` over IMAP). Otherwise the IMAP source builds them with `model.AssignThreads` from `Message-ID`, `In-Reply-To` and `References`, over the new mail and the account's stored messages, so new mail joins the thread it was stored under. When a new message links two stored threads, the source reports the merge (`mailsrc.ThreadMerger`) and sync moves the messages and group status of one into the other (`store.MergeThreads`).

#### IMAP sync (issue 0033)
- `imapsrc.Source` reads the `\All` mailbox (Gmail's All Mail) when the server has one, otherwise the inbox, plus the Sent mailbox. A message in Sent is `from_me`; `\Draft` marks a draft. A message's ID is its `Message-ID` (`mid:<id>`), so the copy in All Mail and the copy in Sent are stored once, and a rebuilt mailbox doesn't duplicate mail. A message with no `Message-ID` falls back to `uid:<mailbox>/<uidvalidity>/<uid>`.
- **Backfill:** `UID SEARCH SINCE` (the day before the start date, since IMAP compares dates only) with `FROM`/`TO`/`CC` per member, then the exact arrival time and membership are checked locally.
- **Incremental:** the cursor holds each mailbox's `UIDVALIDITY`, `UIDNEXT`, `HIGHESTMODSEQ`, message count and when its stored mail was last checked. Each pass fetches every UID at or above the stored `UIDNEXT` (group mail or not, like the Gmail history). A changed `UIDVALIDITY`, or a different set of mailboxes, is `mailsrc.ErrCursorExpired`, so the account is backfilled again.
- **Deletes and flag changes (issue 0042):** every stored message keeps its copies' mailbox, `UIDVALIDITY` and UID (`message_locations`, migration 2000). With CONDSTORE, a mailbox whose `HIGHESTMODSEQ` grew gets `UID FETCH <stored UIDs> (UID FLAGS) (CHANGEDSINCE <old modseq>)`. A mailbox whose message count dropped below what the new mail explains, or that wasn't checked for 30 minutes, gets the same fetch without `CHANGEDSINCE`, and a stored UID missing from the reply was expunged. That periodic check is the only way to see flag changes on a server without CONDSTORE. QRESYNC's `VANISHED` is not used, because go-imap v2 can't parse it. Changed flags (labels, draft) are reported in `Changes.Changed`. A message is reported in `Changes.Deleted`, and removed, only when it is gone from every mailbox read: a reply deleted from Sent but still in All Mail is kept and stays `from_me`. Version 1 cursors, from before stored locations, are expired, so the first pass after the upgrade backfills once.
- Each source call connects, works and logs out, so no IMAP connection outlives a pass.
- Not yet: a thread's older messages are fetched only if a search or a pass finds them.

### Thread status (per thread, per group)
A thread's state is computed from its messages in time order:

- **`needs_reply`:** the latest message from a group member is newer than your latest reply, and:
  - you are in its To or Cc,
  - the sender is not automated (no `noreply`/`no-reply` local part, no `List-Unsubscribe`, no `Auto-Submitted` other than `no`), and
  - nobody else replied after it.
- **`waiting_on_them`:** your latest message is newer than the last message from a group member, it was sent to at least one member, and no member has answered it since.
- **`done`:** anything else.
- **`dismissed`:** the thread is marked "no reply needed", either by you in the web UI or by an agent. A new incoming message that would make it `needs_reply` clears the dismissal.

"Your reply" means any message the source marked `from_me` (Gmail's `SENT` label; for IMAP, the Sent mailbox), which covers send-as aliases. "You" as a recipient means the account's address or any of its stored aliases, for every provider. Each alias has an origin: `provider` (listed by the source, like Gmail's send-as addresses, and replaced on every alias refresh) or `manual` (added or confirmed by you on the account's Addresses page, and kept across refreshes). IMAP can't list aliases (`Aliases` returns `ErrUnsupported`), so an IMAP account's aliases are all manual.

### Deadlines
- Set per group, in **business days** (e.g. 1).
- Business days are Monday to Friday in the configured time zone, minus the holiday dates listed in settings.
- `due_at` = the arrival time of the message awaiting your reply, plus N business days. A message that arrives on a non-business day starts counting from the next business day's start.
- `overdue_business_days` = whole business days past `due_at`, which is 0 when not yet overdue. Agents also get `due_at` and `overdue` (a boolean).

### Agent API
The same capability is offered on the agent port over MCP (streamable HTTP at `/mcp`) and REST (`/api/...`), and over stdio via `mailbroker mcp`, which forwards to the agent port. Every call carries an agent API key. Keys are stored hashed and are scoped to a list of groups; an agent can't tell that groups outside its scope exist.

| Tool | Purpose |
|---|---|
| `list_groups` | The groups this key can see, with their deadline and counts by status |
| `list_threads(group?, status?, since?)` | Thread summaries: subject, participants, last message, status, `due_at`, overdue |
| `get_thread(thread_id)` | Messages with headers and trimmed text |
| `search(text, group?)` | Full-text search over the stored subjects and bodies |
| `overdue(group?)` | Threads that need a reply, sorted by how overdue they are |
| `mark_no_reply_needed(thread_id, note?)` | The only write. Recorded in the audit log, and can be undone in the web UI |

Every agent call is written to the audit log (key, tool, arguments, time).

There are no server-side alerts. An agent run by your own scheduler calls `overdue` and tells you what's late.

### Web UI
- Served only on the admin port, with no login (see Trust boundary). Writes require a same-origin `Origin`.
- Pages:
  - Home: a getting-started checklist computed from the store until setup is done, then a status summary.
  - Accounts: add an IMAP account with an email address and an app password (provider presets for Gmail, iCloud, Fastmail and Yahoo, or Other with host, port, TLS mode and username). "Test connection" signs in and lists the mailboxes before anything is saved. The password goes only to the Keychain; Edit can replace it but never shows it, and an account whose login fails shows "reconnect" with a field for a new one. Outlook.com and Microsoft 365 are not supported (Microsoft requires OAuth for IMAP). The older Gmail API connection stays available under "Gmail API (older setup)". The page also says where read-only comes from (below).
  - Addresses (one per account, linked from its Accounts row): the account's other addresses (aliases), which count as you for thread status. You add and remove addresses by hand; Gmail API accounts also list Gmail's send-as addresses, which sync refreshes and you can't remove here. The page suggests the From addresses of stored mail you sent (`from_me`) that aren't yours yet; a suggestion counts only after you click Confirm, never automatically. Every change is audited and recomputes thread status.
  - Groups: members, start date, deadline.
  - Agent keys: create, scope to groups, revoke. A key is shown once.
  - Settings: time zone and holidays.
  - Threads: by group and status, with dismiss and undo.
  - Audit log.
- The admin port serves no agent endpoints, and the agent port serves no admin endpoints.

### Network and process
- Listens only on loopback, and rejects any Host header that isn't localhost (`internal/app`). Two listeners: the agent port (default 8025) and the admin port (default 8026).
- Runs as your macOS user under `launchd`. The binary is code-signed with a stable identity so Keychain access isn't prompted again after every rebuild.

### Read-only mailbox access (decided 2026-12-02, issue 0036)
MailBroker never changes, deletes or sends mail. Where that guarantee comes from depends on the source:

- **Gmail API:** Google enforces it. The token has only the `gmail.readonly` scope.
- **IMAP:** MailBroker enforces it. An app password is **not limited**: it can read, change, delete and send mail, so a leaked app password is as strong as the account password for mail. The guarantee comes from MailBroker's code:
  - `internal/imapsrc` exposes only `Dial`, `Mailboxes`, `Examine`, `Search`, `Fetch`, `Close`, capability queries and the `Source` adapter built on them, and never hands out the underlying connection. The only commands it sends are `CAPABILITY`, `STARTTLS`, `AUTHENTICATE`/`LOGIN`, `LIST`, `EXAMINE` (never `SELECT`), `UID SEARCH`, `UID FETCH` with `BODY.PEEK[]` (never `BODY[]` or `RFC822`, so `\Seen` never changes), `UID FETCH` of `FLAGS` only (with `CHANGEDSINCE` under CONDSTORE) and `LOGOUT`. `STORE`, `COPY`, `MOVE`, `EXPUNGE`, `APPEND`, `DELETE`, `CREATE` and `RENAME` are not reachable.
  - The agent API holds only the store. It imports no mail source, credentials or SMTP, so no tool or REST route reaches the mail server. `mark_no_reply_needed` changes only MailBroker's own thread status.
  - The web admin's Accounts page says this where you add an account: read-only comes from MailBroker, and the app password itself is not limited (issue 0034). The admin's connection test uses only `Dial` and `Mailboxes`.
- **Tests that hold the line:** `imapsrc` `TestAPIExposesOnlyReadOperations` (the exported API is a reviewed list), `TestReadOnlyCommands` (every command a whole sync sends, plain and Gmail-style, against an in-process server), `TestSyncLeavesFlagsUnchanged` and `TestFetchDoesNotSetSeen` (flags on the server before and after); `agentapi` `TestToolsHaveNoMailboxWrite`, `TestAgentAPIHasNoMailboxAccess` and `TestMarkNoReplyNeededChangesOnlyMailBrokerState`.
- Sending approved drafts (M7) will be a separate, admin-approved path, not an agent tool.

## Package layout

```
cmd/mailbroker/          serve, mcp (stdio), version; the optional config file
internal/app/            assembles store, sync, admin and agent API on two loopback ports
internal/store/          SQLCipher database, migrations, queries
internal/secrets/        Keychain access
internal/mailsrc/        provider-neutral mail source interface that sync reads accounts through
internal/gmailsrc/       OAuth, Gmail client, query builder, history; the Gmail API mailsrc.Source
internal/imapsrc/        read-only IMAP client; the IMAP mailsrc.Source (header threading, UIDNEXT cursor)
internal/mimetext/       MIME → plain text, quote trimming, attachments
internal/model/          groups, matching, thread status classifier
internal/bizdays/        business-day math
internal/sync/           backfill, incremental sync, re-match
internal/admin/          admin handlers, web UI (admin port)
internal/agentapi/       key auth, MCP tools, REST (agent port)
internal/mcpproxy/       stdio client for `mailbroker mcp`: forwards to the agent port, holds no data
internal/e2e/            end-to-end test: the assembled server against a fake Gmail
scripts/                 launchd install and uninstall (`make install`, `make uninstall`)
```

The prototype's `internal/broker`, `internal/config` and `internal/server` (a watch list in `config.json`) were removed in issue 0021. Setup and agent configuration are in the [README](../README.md) and [agents.md](agents.md).
