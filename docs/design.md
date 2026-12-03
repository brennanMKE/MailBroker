# MailBroker design

MailBroker lets AI agents (Claude Code, Codex, OpenCode or any MCP client) keep you on top of email from defined **groups** of people, such as everyone on a client project, without ever giving them access to your mail account. Agents read a filtered local copy. Only the MailBroker server talks to your mail provider, over IMAP.

Decided 2026-12-01. The Gmail API source was replaced by IMAP on 2026-12-02 (issue 0038).

## Goals

- Group related senders: a **group** (e.g. "Boat Project") is a set of email addresses and domains. A domain also matches its subdomains. An address may belong to several groups.
- Answer questions about group mail, including message content.
- Track replies: tell you when you owe a reply and how overdue it is, and when you're waiting on them.
- Agents never touch the mailbox, the app password, or mail outside the groups their key allows.

## Roles and boundaries

| Actor | Can | Cannot |
|---|---|---|
| You, in the web UI (admin port, after Touch ID) | Add mail accounts (IMAP with an app password); switch an account from the old Gmail API to IMAP; manage groups, agent keys, time zone and holidays; dismiss and undo; view the audit log | — |
| Agent (API key, MCP or REST) | Read threads and messages in the groups its key allows; mark a thread "no reply needed" | Change groups, keys or settings; see other groups; reach the mail server; send |
| MailBroker server | Read mail over IMAP with an app password | Send, modify or delete mail (MailBroker's IMAP client can't; see Read-only mailbox access) |

An app password opens the whole mailbox. Group filtering is enforced by MailBroker, and the password is kept from agents by the Keychain.

### Trust boundary: Touch ID on the admin, the sandbox around agents (issue 0049)
Decided 2026-12-01 (no admin login; the sandbox was the only boundary), changed 2026-12-02: the admin now needs Touch ID or the Mac password, because a sandboxed agent with a shell can still reach localhost.

**The threat is a local agent.** Agent sandboxes (Agora's Seatbelt profile, for one) keep loopback open, and an agent with a shell can `curl` any localhost port. One successful prompt injection in an email could then read every thread and mint an agent key for every group, if the admin answered anyone who reached its port. So reaching the admin port is not enough:

- **Every admin route needs a session** except `/healthz`, the login page (`GET`/`POST /admin/login`) and the static assets under `/admin/static/` (the same embedded CSS, JS and icons for everyone). Without a session, a browser page load is redirected to `/admin/login?next=<page>`; fetch calls (`Accept: application/json`, a non-navigate `Sec-Fetch-Mode` or an `X-CSRF-Token`) and every write get `401`. A test walks every registered route without a session (`admin.TestEveryRouteNeedsSession`).
- **Login is Touch ID, with the Mac password as fallback.** The login page shows a short random code (6 characters, no look-alikes) and an **Unlock with Touch ID** button. The server, not the browser, calls macOS LocalAuthentication (`LAPolicyDeviceOwnerAuthentication`, `internal/localauth`, darwin-only cgo). The system prompt reads: *"mailbroker" is trying to open the MailBroker admin. Only approve if you just clicked Unlock in your browser and this code matches: K7MPQ2*. Any local process can load the login page and trigger a prompt; it can't make you approve one whose code your browser isn't showing.
- **A code is single-use and expires after 2 minutes.** Only one prompt is shown at a time; a second login while one is pending is refused. After 3 failed or cancelled prompts, logins are refused for a minute without a prompt, doubling with each lockout in a row (up to 15 minutes); a success resets it. A prompt is dismissed after 60 seconds.
- **Sessions:** a 32-byte random token in the `mb_admin` cookie (HttpOnly, SameSite=Strict, Path=/admin, no Secure flag because the admin is plain HTTP on localhost), compared in constant time. Sessions live in memory for 8 hours; a restart logs everyone out. **Log out** (a POST in the header) ends the session. After login the browser returns to the page it asked for, only ever a path under `/admin` (no open redirect).
- **Every attempt is audited** as `admin.login` with outcome `ok`, `denied` or `cancelled` and the code; logouts as `admin.logout`.
- **Prompts need the GUI session.** The server runs as a per-user LaunchAgent with `LimitLoadToSessionType Aqua`, so LocalAuthentication can show its prompt. If it can't (`LAErrorNotInteractive`), or the Mac has no password, or the build isn't macOS, the login page and the log say so (`localauth.ErrNoUI`, `ErrUnavailable`, `ErrUnsupported`), and those don't count toward the rate limit. With no authenticator configured, every login is refused.
- **Browser attacks are still checked** on top of the session, since any website can send requests to `localhost`: every admin request needs a localhost `Host` (no DNS rebinding), and every write a same-origin `Origin` (or `Sec-Fetch-Site: same-origin`) and the per-process CSRF token. Admin routes refuse agent API keys.
- **The sandbox still matters.** Agents reach MailBroker only through the **agent port** (MCP and REST, with a group-scoped key) or through stdio `mailbroker mcp`, a thin client that forwards to the agent port and never opens the database or Keychain. Agent sandboxes should still deny the admin port and reads of MailBroker's data directory and logs.
- Not covered: an agent that controls your unlocked Mac's screen and input (computer use) could click Unlock and approve the prompt with your password. Don't give such an agent your Mac while MailBroker is running.

## Decisions

### Mail access (provider-neutral, decided 2026-12-02)
- Sync reads every account through one provider-neutral interface, `mailsrc.Source` (`internal/mailsrc`): identify the account and its change cursor (`Profile`), list its other addresses (`Aliases`), search for mail from, to or cc a set of addresses and domains since a date (`Search`), fetch a thread's headers (`Thread`) or one full message (`Message`), and list what changed since an opaque per-account cursor (`Changes`). Each message says whether you sent it (`FromMe`) and whether it is a draft.
- **IMAP is the only source** (`internal/imapsrc`, provider `imap`): standard IMAP with an app password. Host, port, username and TLS mode are stored per account, the password in the macOS Keychain. You add an account from the web UI; the data model is multi-account (every row carries `account_id`).
- IDs, cursors and flags are the source's own and opaque to sync: `mid:<Message-ID>` message IDs, `native:<X-GM-THRID>` or header-built thread IDs, a per-mailbox cursor, IMAP flags for display only.

### Retired: the Gmail API source (issue 0038)
MailBroker first read Gmail through the Gmail REST API with a `gmail.readonly` OAuth token from your own Google Cloud project. That source, its OAuth flow and the Google API packages were removed once IMAP covered Gmail, to keep one setup and one code path.

- An account connected that way has provider `gmail_api` (`mailsrc.ProviderGmailAPI` stays only to recognise these rows). It no longer syncs: its first pass fails with `mailsrc.ErrReauth` (`app.ErrGmailAPIRemoved`), so it is marked "reconnect" and its loop stops. Its stored mail stays readable to agents, and the server starts normally.
- The Accounts page shows such an account with a **Switch to IMAP** form: a Gmail app password and Gmail's IMAP server (`imap.gmail.com:993`, TLS, editable under Server settings), with Test connection and Switch buttons. Switching tests the login first and changes nothing if it fails. Then it saves the app password in the Keychain, converts **the same account row** in place (`store.SwitchToIMAP`), deletes the old OAuth token (`gmail-token/<email>`), audits it (`admin.account.imap.switch`) and starts the sync. The flash says you can remove MailBroker's access in your Google Account, delete the Google Cloud project and delete `credentials.json`.
- **Why in place:** thread status, dismissals and group membership hang off the internal thread ID, and agent keys off groups. Keeping the rows keeps all of them. `store.SwitchToIMAP` only re-keys source IDs to what the IMAP source gives the same mail: each message's `source_id` becomes `mid:<Message-ID>` (`imapsrc.MessageSourceID`), and each thread's becomes `native:<X-GM-THRID in decimal>` (the Gmail API's thread ID is X-GM-THRID in hex; `imapsrc.GmailAPIThreadSourceID`). The IMAP backfill then finds every stored message and thread instead of storing them again, and new mail joins its thread through X-GM-THRID. Two rows with one Message-ID (e.g. mail you sent yourself) are merged, since IMAP sees one message. A message without a Message-ID keeps its Gmail ID. Gmail labels become IMAP flags (`\Seen` unless it was `UNREAD`) until the sync refreshes them. The sync cursor and backfill progress are cleared, so the first IMAP pass backfills every group. Gmail send-as aliases become `manual` aliases, since IMAP can't list them.
- No migration was needed: the `imap` provider and its columns exist since migration 1500. A config file that still sets `credentials_file` loads, and the setting is ignored.

### Storage
- SQLite encrypted as a whole file with SQLCipher (cgo), so the FTS index is encrypted too. The database key is generated on first run and stored in the Keychain.
- Stored per message: the headers (From, To, Cc, Subject, Date, Message-ID, List-Unsubscribe and Auto-Submitted), the source's message and thread IDs (`source_id`), `from_me` and `draft` as the source reported them at sync time, the provider's labels or flags (display only), and the plain-text body with quoted replies trimmed. Attachments are recorded by name, MIME type and size only, never downloaded.
- Only mail that matches some group is stored.

### Sync
- **Backfill:** when a group is created, or members are added, search the source for mail from, to or cc any member since the group's start date (set per group, default 90 days back).
- **Incremental:** every few minutes, ask the source for changes since the stored cursor. If the cursor has expired (`mailsrc.ErrCursorExpired`), fall back to a backfill from the group start dates.
- **Membership changes:** when a group's members change, re-match the stored messages and backfill the new members.
- Throttling and dropped connections are retried with backoff inside the source (`imapsrc.Source`). A source whose credentials stop working returns `mailsrc.ErrReauth`, and the account is marked "reconnect".
- Threads come from the source's native thread IDs when it has them (Gmail's `X-GM-THRID` over IMAP). Otherwise the IMAP source builds them with `model.AssignThreads` from `Message-ID`, `In-Reply-To` and `References`, over the new mail and the account's stored messages, so new mail joins the thread it was stored under. When a new message links two stored threads, the source reports the merge (`mailsrc.ThreadMerger`) and sync moves the messages and group status of one into the other (`store.MergeThreads`).

#### IMAP sync (issue 0033)
- `imapsrc.Source` reads the `\All` mailbox (Gmail's All Mail) when the server has one, otherwise the inbox, plus the Sent mailbox. A message in Sent is `from_me`; `\Draft` marks a draft. A message's ID is its `Message-ID` (`mid:<id>`), so the copy in All Mail and the copy in Sent are stored once, and a rebuilt mailbox doesn't duplicate mail. A message with no `Message-ID` falls back to `uid:<mailbox>/<uidvalidity>/<uid>`.
- **Backfill:** `UID SEARCH SINCE` (the day before the start date, since IMAP compares dates only) with `FROM`/`TO`/`CC` per member, then the exact arrival time and membership are checked locally.
- **Incremental:** the cursor holds each mailbox's `UIDVALIDITY`, `UIDNEXT`, `HIGHESTMODSEQ`, message count and when its stored mail was last checked. Each pass fetches every UID at or above the stored `UIDNEXT` (group mail or not). A changed `UIDVALIDITY`, or a different set of mailboxes, is `mailsrc.ErrCursorExpired`, so the account is backfilled again.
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

"Your reply" means any message the source marked `from_me` (found in the Sent mailbox), which covers send-as aliases. "You" as a recipient means the account's address or any of its stored aliases, for every provider. Each alias has an origin: `provider` (listed by the source and replaced on every alias refresh; only the retired Gmail API source listed any) or `manual` (added or confirmed by you on the account's Addresses page, and kept across refreshes). IMAP can't list aliases (`Aliases` returns `ErrUnsupported`), so an IMAP account's aliases are all manual; switching from the Gmail API makes its send-as aliases manual.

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
- Served only on the admin port. Every page needs a Touch ID login (see Trust boundary). Writes also require a same-origin `Origin` and the CSRF token.
- Pages:
  - Home: a getting-started checklist computed from the store until setup is done, then a status summary.
  - Accounts: add an IMAP account with an email address and an app password (provider presets for Gmail, iCloud, Fastmail and Yahoo, or Other with host, port, TLS mode and username). "Test connection" signs in and lists the mailboxes before anything is saved. The password goes only to the Keychain; Edit can replace it but never shows it, and an account whose login fails shows "reconnect" with a field for a new one. Outlook.com and Microsoft 365 are not supported (Microsoft requires OAuth for IMAP). An account from the retired Gmail API source shows the Switch to IMAP form instead (above). The page also says where read-only comes from (below).
  - Addresses (one per account, linked from its Accounts row): the account's other addresses (aliases), which count as you for thread status. You add and remove addresses by hand. The page suggests the From addresses of stored mail you sent (`from_me`) that aren't yours yet; a suggestion counts only after you click Confirm, never automatically. Every change is audited and recomputes thread status.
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
MailBroker never changes, deletes or sends mail.

- **IMAP:** MailBroker enforces it (the retired Gmail API source had Google enforce it with the `gmail.readonly` scope). An app password is **not limited**: it can read, change, delete and send mail, so a leaked app password is as strong as the account password for mail. The guarantee comes from MailBroker's code:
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
internal/imapsrc/        read-only IMAP client; the IMAP mailsrc.Source (header threading, UIDNEXT cursor), the only source
internal/mimetext/       MIME → plain text, quote trimming, attachments
internal/model/          groups, matching, thread status classifier
internal/bizdays/        business-day math
internal/sync/           backfill, incremental sync, re-match
internal/admin/          admin handlers, web UI (admin port)
internal/agentapi/       key auth, MCP tools, REST (agent port)
internal/mcpproxy/       stdio client for `mailbroker mcp`: forwards to the agent port, holds no data
internal/e2e/            end-to-end tests: the assembled server against an in-process IMAP server, and the switch from the Gmail API
scripts/                 launchd install and uninstall (`make install`, `make uninstall`)
```

The prototype's `internal/broker`, `internal/config` and `internal/server` (a watch list in `config.json`) were removed in issue 0021. Setup and agent configuration are in the [README](../README.md) and [agents.md](agents.md).
