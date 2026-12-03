// Package mailsrc is the provider-neutral seam between sync and a mail
// provider. internal/sync reads every account through a Source; each
// provider implements it. IMAP (internal/imapsrc) is the only one; the
// Gmail API source was removed in issue 0038. Tests use fakes.
//
// IDs are opaque strings chosen by the source and stable within one account:
// message IDs, thread IDs and the change cursor. Sync stores them as they
// are (threads.source_id, messages.source_id, sync_state.cursor) and never
// parses them.
//
// The package has no dependencies on any provider, cgo or the network, so
// fakes of Source can be built anywhere.
package mailsrc

import (
	"context"
	"errors"
	"time"
)

// Provider names how an account reads mail. It is stored per account
// (accounts.provider).
type Provider string

const (
	// ProviderGmailAPI marks an account an older version read with the
	// Gmail REST API. That source was removed (issue 0038): such an account
	// no longer syncs, and the Accounts page switches it to IMAP in place.
	ProviderGmailAPI Provider = "gmail_api"
	// ProviderIMAP reads mail over IMAP with a username and app password.
	ProviderIMAP Provider = "imap"
)

// Errors a Source returns, possibly wrapped together with the provider's
// own error (test with errors.Is).
var (
	// ErrNotFound: the message or thread no longer exists, e.g. it was
	// deleted after it was listed. Sync skips it.
	ErrNotFound = errors.New("mail source: not found")
	// ErrCursorExpired: the stored cursor is too old for Changes. Sync
	// falls back to a full backfill and stores the cursor from Profile.
	ErrCursorExpired = errors.New("mail source: change cursor expired")
	// ErrReauth: the stored credentials no longer work. Sync marks the
	// account "needs reconnect" and stops syncing it until it is
	// reconnected.
	ErrReauth = errors.New("mail source: credentials expired or were revoked")
	// ErrPermissionDenied: the provider refused a call for lack of
	// permission (e.g. Aliases with a token whose scopes don't cover it).
	// For Aliases, sync falls back to the primary address only.
	ErrPermissionDenied = errors.New("mail source: permission denied")
	// ErrUnsupported: the source cannot do this at all (e.g. Aliases on
	// IMAP, which has no way to list send-as addresses). For Aliases, sync
	// keeps the stored aliases as they are.
	ErrUnsupported = errors.New("mail source: not supported")
)

// Source is one mail account as sync sees it. Implementations retry rate
// limits and transient failures themselves; an error that reaches sync ends
// the pass (and is retried by the next one).
type Source interface {
	// Profile identifies the account and returns the cursor for "now":
	// passing it to Changes later reports everything that changed after
	// this call. Sync reads it before a backfill, so mail that arrives
	// during the backfill is picked up by the next Changes.
	Profile(ctx context.Context) (Profile, error)

	// Aliases returns the other addresses that count as the account owner
	// (e.g. Gmail's verified send-as addresses), without the primary
	// address. It returns ErrPermissionDenied or ErrUnsupported (wrapped)
	// when the source can't list them.
	Aliases(ctx context.Context) ([]string, error)

	// Search returns the messages from, to or cc any of the query's
	// addresses or domains, dated on or after q.Since, without duplicates.
	// It is only a coarse prefilter: sync decides group membership locally
	// (model.Group.Match), so extra hits are fine and missing hits are not.
	Search(ctx context.Context, q Query) ([]Ref, error)

	// Thread returns the messages of a thread the source reported (a Ref's
	// or Message's ThreadID), oldest first, with headers and flags but
	// without Text or Attachments. It returns ErrNotFound when the thread
	// is gone.
	Thread(ctx context.Context, threadID string) ([]Message, error)

	// Message returns one message in full: headers, flags, the trimmed
	// plain-text body and attachment metadata. It returns ErrNotFound when
	// the message is gone.
	Message(ctx context.Context, id string) (Message, error)

	// Changes lists what changed since cursor (a value from Profile or an
	// earlier Changes) and the cursor to store for the next call. It
	// returns ErrCursorExpired when cursor is too old.
	Changes(ctx context.Context, cursor string) (Changes, error)
}

// ThreadMerger is implemented by sources that build threads themselves from
// Message-ID, In-Reply-To and References (IMAP without Gmail's X-GM-THRID).
// A new message can link two threads that were stored separately, so after
// each Search or Changes call sync takes the merges and moves every stored
// thread From into Into before it uses the thread IDs the call returned
// (those already name Into).
type ThreadMerger interface {
	// TakeMerges returns the merges found since the last call and forgets
	// them.
	TakeMerges() []ThreadMerge
}

// ThreadMerge says the thread From is now part of the thread Into. Both
// are thread IDs the source returned earlier.
type ThreadMerge struct {
	From, Into string
}

// Profile identifies an account.
type Profile struct {
	// Address is the account's primary email address.
	Address string
	// Cursor is the opaque change position for "now" (IMAP: each
	// mailbox's UIDVALIDITY, UIDNEXT and HIGHESTMODSEQ).
	Cursor string
}

// Query is a backfill search: mail from, to or cc any member since a time.
type Query struct {
	// Addresses are full member addresses, e.g. "amy@example.com".
	Addresses []string
	// Domains are member domains, e.g. "example.com". A domain also
	// matches its subdomains when the provider can express that; sync
	// matches subdomains locally either way.
	Domains []string
	// Since is the earliest arrival time to include. Zero means no limit.
	Since time.Time
}

// Empty reports whether the query has no members, so it must not be run
// (it would match the whole mailbox).
func (q Query) Empty() bool { return len(q.Addresses) == 0 && len(q.Domains) == 0 }

// Ref points at a message found by Search.
type Ref struct {
	// ID is the message ID. It may be empty when the source can only say
	// which threads matched.
	ID string
	// ThreadID is the source's thread ID. Sync requires it for now; see
	// Message.ThreadID.
	ThreadID string
}

// Message is a message as the source reports it.
type Message struct {
	// ID is the source's message ID, unique and stable within the account.
	ID string
	// ThreadID is the source's thread ID. Sources with native threads
	// (Gmail's X-GM-THRID over IMAP) use theirs; the IMAP source
	// builds the rest from Message-ID, In-Reply-To and References
	// (model.AssignThreads). Sync skips a message without one.
	ThreadID string
	// Date is when the message arrived in the mailbox (IMAP's
	// INTERNALDATE). Status deadlines count from it.
	Date time.Time

	// FromMe is true when the account owner sent the message (IMAP: found
	// in the Sent mailbox). It covers send-as
	// aliases, which the From header alone may not.
	FromMe bool
	// Draft is true for an unsent draft. Sync ignores drafts when matching
	// groups and computing status.
	Draft bool
	// Labels are the provider's own labels or flags (IMAP
	// flags), stored for display only. Nothing in sync or status depends on
	// their values.
	Labels []string

	// Headers. Address headers are raw values, e.g. `"Amy" <amy@x.com>, b@y.com`.
	From, To, Cc    string
	Subject         string
	DateHeader      string // the raw Date header
	MessageID       string // Message-ID, with angle brackets as sent
	InReplyTo       string
	References      string
	ListUnsubscribe string
	AutoSubmitted   string

	// Text is the plain-text body with quoted replies trimmed
	// (internal/mimetext). Set only by Source.Message.
	Text string
	// Attachments are metadata only; content is never fetched. Set only by
	// Source.Message.
	Attachments []Attachment

	// Locations are the copies of the message an IMAP source found (e.g.
	// one in All Mail and one in Sent). Sync stores them with the message,
	// and the source uses them to map a later flag change or expunge back
	// to it. Nil for sources without them.
	Locations []Location
}

// Location is one copy of a message on an IMAP server.
type Location struct {
	Mailbox     string
	UIDValidity uint32
	UID         uint32
}

// Attachment is an attachment's metadata.
type Attachment struct {
	Name     string
	MIMEType string
	Size     int64
}

// Changes are the message IDs touched since a cursor, each listed once. A
// deleted message appears only in Deleted.
type Changes struct {
	// Added are new messages, including ones you sent.
	Added []string
	// Deleted are messages removed from the mailbox. For IMAP: gone from
	// every mailbox the source reads, not only from one of them.
	Deleted []string
	// Changed are messages whose flags or labels changed (e.g. a draft
	// that was sent, or a message moved to Trash). Sync refreshes FromMe,
	// Draft, Labels and Locations for the stored ones.
	Changed []string
	// Cursor is the position to pass to the next Changes call.
	Cursor string
}
