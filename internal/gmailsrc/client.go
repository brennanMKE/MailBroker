package gmailsrc

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
)

// ErrHistoryExpired means the stored history ID is too old for Gmail to
// list changes from (Gmail answers 404). The caller must fall back to a
// backfill and store the new history ID from Profile.
var ErrHistoryExpired = errors.New("Gmail history ID has expired")

// Client is what sync needs from Gmail. Every call is retried with
// exponential backoff on rate limits, and returns ErrReauth (wrapped) when
// the refresh token is no longer valid.
type Client interface {
	// Search returns the IDs of all messages matching q, across all pages.
	Search(ctx context.Context, q string) ([]string, error)
	// SearchThreads returns the IDs of all threads with a message matching
	// q, across all pages.
	SearchThreads(ctx context.Context, q string) ([]string, error)
	// GetThreadMetadata fetches a thread in "metadata" format: every
	// message's ID, labels, internal date and the ThreadHeaders, without
	// bodies.
	GetThreadMetadata(ctx context.Context, id string) (*gmail.Thread, error)
	// GetFull fetches a message in "full" format: headers, labels and the
	// parsed MIME payload with body parts.
	GetFull(ctx context.Context, id string) (*gmail.Message, error)
	// History lists the changes since startHistoryID and returns the
	// mailbox's current history ID to store for the next call. It returns
	// ErrHistoryExpired (wrapped) when startHistoryID is too old.
	History(ctx context.Context, startHistoryID uint64) (*HistoryChanges, uint64, error)
	// Profile returns the account's email address and current history ID.
	Profile(ctx context.Context) (*gmail.Profile, error)
	// ListSendAs returns the account's send-as addresses
	// (users.settings.sendAs.list), including the primary one. The call
	// accepts the gmail.readonly scope.
	ListSendAs(ctx context.Context) ([]*gmail.SendAs, error)
}

// HistoryChanges are the message IDs touched since a history ID, each
// listed once. A message that was deleted appears only in Deleted.
type HistoryChanges struct {
	Added         []string // new messages, including ones you sent
	Deleted       []string // permanently deleted messages
	LabelsChanged []string // messages whose labels changed (e.g. SENT, TRASH)
}

// NewClient wraps a Gmail service. Use NewAccountClient to build one from a
// TokenStore.
func NewClient(svc *gmail.Service) Client {
	return &client{svc: svc}
}

type client struct {
	svc *gmail.Service
}

// searchPageSize is the largest page messages.list allows.
const searchPageSize = 500

func (c *client) Search(ctx context.Context, q string) ([]string, error) {
	var ids []string
	pageToken := ""
	for {
		req := c.svc.Users.Messages.List("me").Q(q).MaxResults(searchPageSize).
			Fields("messages/id,nextPageToken").Context(ctx)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		var resp *gmail.ListMessagesResponse
		if err := call(ctx, func() (err error) { resp, err = req.Do(); return err }); err != nil {
			return nil, err
		}
		for _, m := range resp.Messages {
			ids = append(ids, m.Id)
		}
		if resp.NextPageToken == "" {
			return ids, nil
		}
		pageToken = resp.NextPageToken
	}
}

// ThreadHeaders are the headers GetThreadMetadata asks Gmail for: what
// group matching, the status classifier and header threading need.
var ThreadHeaders = []string{"From", "To", "Cc", "Subject", "Date",
	"Message-ID", "In-Reply-To", "References", "List-Unsubscribe", "Auto-Submitted"}

func (c *client) SearchThreads(ctx context.Context, q string) ([]string, error) {
	var ids []string
	pageToken := ""
	for {
		req := c.svc.Users.Threads.List("me").Q(q).MaxResults(searchPageSize).
			Fields("threads/id,nextPageToken").Context(ctx)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		var resp *gmail.ListThreadsResponse
		if err := call(ctx, func() (err error) { resp, err = req.Do(); return err }); err != nil {
			return nil, err
		}
		for _, t := range resp.Threads {
			ids = append(ids, t.Id)
		}
		if resp.NextPageToken == "" {
			return ids, nil
		}
		pageToken = resp.NextPageToken
	}
}

func (c *client) GetThreadMetadata(ctx context.Context, id string) (*gmail.Thread, error) {
	var t *gmail.Thread
	err := call(ctx, func() (err error) {
		t, err = c.svc.Users.Threads.Get("me", id).Format("metadata").
			MetadataHeaders(ThreadHeaders...).Context(ctx).Do()
		return err
	})
	return t, err
}

// IsNotFound reports whether err is Gmail's 404, e.g. for a message or
// thread deleted since it was listed.
func IsNotFound(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusNotFound
}

func (c *client) GetFull(ctx context.Context, id string) (*gmail.Message, error) {
	var m *gmail.Message
	err := call(ctx, func() (err error) {
		m, err = c.svc.Users.Messages.Get("me", id).Format("full").Context(ctx).Do()
		return err
	})
	return m, err
}

func (c *client) History(ctx context.Context, startHistoryID uint64) (*HistoryChanges, uint64, error) {
	var added, deleted, labels []string
	var newID uint64
	pageToken := ""
	for {
		req := c.svc.Users.History.List("me").StartHistoryId(startHistoryID).
			MaxResults(searchPageSize).Context(ctx)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		var resp *gmail.ListHistoryResponse
		err := call(ctx, func() (err error) { resp, err = req.Do(); return err })
		if err != nil {
			var ge *googleapi.Error
			if errors.As(err, &ge) && ge.Code == http.StatusNotFound {
				return nil, 0, fmt.Errorf("%w (start %d): %v", ErrHistoryExpired, startHistoryID, err)
			}
			return nil, 0, err
		}
		for _, h := range resp.History {
			for _, m := range h.MessagesAdded {
				if m.Message != nil {
					added = append(added, m.Message.Id)
				}
			}
			for _, m := range h.MessagesDeleted {
				if m.Message != nil {
					deleted = append(deleted, m.Message.Id)
				}
			}
			for _, m := range h.LabelsAdded {
				if m.Message != nil {
					labels = append(labels, m.Message.Id)
				}
			}
			for _, m := range h.LabelsRemoved {
				if m.Message != nil {
					labels = append(labels, m.Message.Id)
				}
			}
		}
		if resp.HistoryId > newID {
			newID = resp.HistoryId
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	if newID == 0 {
		newID = startHistoryID
	}
	gone := map[string]bool{}
	for _, id := range deleted {
		gone[id] = true
	}
	return &HistoryChanges{
		Added:         uniqueExcept(added, gone),
		Deleted:       uniqueExcept(deleted, nil),
		LabelsChanged: uniqueExcept(labels, gone),
	}, newID, nil
}

func (c *client) Profile(ctx context.Context) (*gmail.Profile, error) {
	var p *gmail.Profile
	err := call(ctx, func() (err error) {
		p, err = c.svc.Users.GetProfile("me").Context(ctx).Do()
		return err
	})
	return p, err
}

func (c *client) ListSendAs(ctx context.Context) ([]*gmail.SendAs, error) {
	var resp *gmail.ListSendAsResponse
	err := call(ctx, func() (err error) {
		resp, err = c.svc.Users.Settings.SendAs.List("me").
			Fields("sendAs(sendAsEmail,isPrimary,verificationStatus)").Context(ctx).Do()
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp.SendAs, nil
}

// IsPermissionDenied reports whether err is Gmail refusing the call for
// lack of permission (401, or a 403 that is not a rate limit), e.g. a token
// whose scopes don't cover it.
func IsPermissionDenied(err error) bool {
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return false
	}
	return ge.Code == http.StatusUnauthorized || (ge.Code == http.StatusForbidden && !rateLimited(err))
}

// uniqueExcept returns ids in first-seen order without duplicates or any id
// in skip.
func uniqueExcept(ids []string, skip map[string]bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id == "" || seen[id] || skip[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
