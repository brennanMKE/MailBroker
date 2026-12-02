package gmailsrc

// The Gmail API as a mailsrc.Source: what internal/sync reads accounts
// through. It maps Gmail's IDs, history IDs and labels onto the neutral
// types, and Gmail's errors onto the mailsrc sentinels (keeping the original
// error in the chain, so errors.Is(err, ErrReauth) still works too).

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	gmail "google.golang.org/api/gmail/v1"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/mimetext"
	"github.com/brennanMKE/mailbroker/internal/model"
)

// Gmail system labels that map onto mailsrc.Message flags.
const (
	LabelSent  = "SENT"
	LabelDraft = "DRAFT"
)

// NewSource wraps a Client as a mailsrc.Source.
func NewSource(c Client) mailsrc.Source { return &source{c: c} }

type source struct {
	c Client
}

// sourceErr adds the matching mailsrc sentinel to a Gmail error.
func sourceErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrReauth):
		return fmt.Errorf("%w: %w", mailsrc.ErrReauth, err)
	case errors.Is(err, ErrHistoryExpired):
		return fmt.Errorf("%w: %w", mailsrc.ErrCursorExpired, err)
	case IsNotFound(err):
		return fmt.Errorf("%w: %w", mailsrc.ErrNotFound, err)
	case IsPermissionDenied(err):
		return fmt.Errorf("%w: %w", mailsrc.ErrPermissionDenied, err)
	}
	return err
}

func (s *source) Profile(ctx context.Context) (mailsrc.Profile, error) {
	p, err := s.c.Profile(ctx)
	if err != nil {
		return mailsrc.Profile{}, sourceErr(err)
	}
	return mailsrc.Profile{Address: p.EmailAddress, Cursor: formatHistoryID(p.HistoryId)}, nil
}

func (s *source) Aliases(ctx context.Context) ([]string, error) {
	list, err := s.c.ListSendAs(ctx)
	if err != nil {
		return nil, sourceErr(err)
	}
	var primary string
	for _, sa := range list {
		if sa != nil && sa.IsPrimary {
			primary = sa.SendAsEmail
		}
	}
	return SendAsAliases(primary, list), nil
}

// SendAsAliases picks the addresses that count as the account owner from a
// sendAs list: every entry other than the primary address whose
// verification is accepted (or not required, which Gmail reports as empty).
// Pending or failed aliases can't receive mail as you yet.
func SendAsAliases(primary string, list []*gmail.SendAs) []string {
	var out []string
	for _, sa := range list {
		if sa == nil || sa.IsPrimary || strings.TrimSpace(sa.SendAsEmail) == "" {
			continue
		}
		if primary != "" && model.NormalizeAddress(sa.SendAsEmail) == model.NormalizeAddress(primary) {
			continue
		}
		if v := sa.VerificationStatus; v != "" && v != "accepted" {
			continue
		}
		out = append(out, sa.SendAsEmail)
	}
	return out
}

// Search runs BuildQueries over threads.list. Gmail reports matching
// threads, so each Ref carries only a ThreadID.
func (s *source) Search(ctx context.Context, q mailsrc.Query) ([]mailsrc.Ref, error) {
	if q.Empty() {
		return nil, nil
	}
	var out []mailsrc.Ref
	seen := map[string]bool{}
	for _, gq := range BuildQueries(Members(q.Addresses, q.Domains), q.Since) {
		ids, err := s.c.SearchThreads(ctx, gq)
		if err != nil {
			return out, sourceErr(err)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, mailsrc.Ref{ThreadID: id})
			}
		}
	}
	return out, nil
}

func (s *source) Thread(ctx context.Context, threadID string) ([]mailsrc.Message, error) {
	th, err := s.c.GetThreadMetadata(ctx, threadID)
	if err != nil {
		return nil, sourceErr(err)
	}
	out := make([]mailsrc.Message, 0, len(th.Messages))
	for _, m := range th.Messages {
		if m == nil {
			continue
		}
		msg := SourceMessage(m)
		if msg.ThreadID == "" {
			msg.ThreadID = threadID
		}
		out = append(out, msg)
	}
	return out, nil
}

func (s *source) Message(ctx context.Context, id string) (mailsrc.Message, error) {
	m, err := s.c.GetFull(ctx, id)
	if err != nil {
		return mailsrc.Message{}, sourceErr(err)
	}
	msg := SourceMessage(m)
	text, atts := mimetext.Extract(m)
	msg.Text = text
	for _, a := range atts {
		msg.Attachments = append(msg.Attachments, mailsrc.Attachment{Name: a.Filename, MIMEType: a.MimeType, Size: a.Size})
	}
	return msg, nil
}

func (s *source) Changes(ctx context.Context, cursor string) (mailsrc.Changes, error) {
	start, err := parseHistoryID(cursor)
	if err != nil {
		return mailsrc.Changes{}, err
	}
	ch, next, err := s.c.History(ctx, start)
	if err != nil {
		return mailsrc.Changes{}, sourceErr(err)
	}
	out := mailsrc.Changes{Cursor: formatHistoryID(next)}
	if ch != nil {
		out.Added, out.Deleted, out.Changed = ch.Added, ch.Deleted, ch.LabelsChanged
	}
	return out, nil
}

// SourceMessage maps a Gmail message (metadata or full format) onto a
// mailsrc.Message without its body: headers, labels, and FromMe and Draft
// from the SENT and DRAFT labels. The SENT label covers send-as aliases.
func SourceMessage(m *gmail.Message) mailsrc.Message {
	out := mailsrc.Message{
		ID:              m.Id,
		ThreadID:        m.ThreadId,
		Date:            time.UnixMilli(m.InternalDate),
		Labels:          append([]string(nil), m.LabelIds...),
		From:            header(m, "From"),
		To:              header(m, "To"),
		Cc:              header(m, "Cc"),
		Subject:         header(m, "Subject"),
		DateHeader:      header(m, "Date"),
		MessageID:       header(m, "Message-ID"),
		InReplyTo:       header(m, "In-Reply-To"),
		References:      header(m, "References"),
		ListUnsubscribe: header(m, "List-Unsubscribe"),
		AutoSubmitted:   header(m, "Auto-Submitted"),
	}
	for _, l := range m.LabelIds {
		switch l {
		case LabelSent:
			out.FromMe = true
		case LabelDraft:
			out.Draft = true
		}
	}
	return out
}

func header(m *gmail.Message, name string) string {
	if m == nil || m.Payload == nil {
		return ""
	}
	for _, h := range m.Payload.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func formatHistoryID(id uint64) string { return strconv.FormatUint(id, 10) }

func parseHistoryID(cursor string) (uint64, error) {
	id, err := strconv.ParseUint(cursor, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("gmail: stored history ID %q: %w", cursor, err)
	}
	return id, nil
}
