package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/mimetext"
)

// fakeMsg describes one message in the fake mailbox. The labels mimic a
// provider's: "SENT" makes the message FromMe and "DRAFT" a draft, the way
// a real source decides those flags; sync itself only sees the flags.
type fakeMsg struct {
	id, thread         string
	from, to, cc       string
	subject, body      string
	labels             []string
	date               time.Time
	listUnsub, autoSub string
	attachment         string // filename of a PDF attachment, if any
	attachmentSize     int64
}

// fakeSource is a mailsrc.Source over an in-memory mailbox. Its search is
// deliberately coarse, like a provider's: a term matches when it is a
// substring of From, To or Cc, so the bare domain term "client.com" also
// hits "notclient.com" and sync must filter locally.
type fakeSource struct {
	msgs   []fakeMsg
	cursor uint64 // what Profile reports

	searches     []mailsrc.Query
	queries      []string // searches, formatted by queryString
	metaCalls    map[string]int
	fullCalls    map[string]int
	profileCalls int
	failFull     map[string]error // returned once, then cleared

	aliases     []string // aliases besides me@mine.com
	aliasesErr  error    // returned by Aliases when set
	aliasesCall int
}

var _ mailsrc.Source = (*fakeSource)(nil)

func newFake(msgs ...fakeMsg) *fakeSource {
	return &fakeSource{msgs: msgs, cursor: 4242,
		metaCalls: map[string]int{}, fullCalls: map[string]int{}, failFull: map[string]error{}}
}

// queryString formats a search for substring assertions:
// "addresses:[a b] domains:[d] after:<unix seconds>".
func queryString(q mailsrc.Query) string {
	return fmt.Sprintf("addresses:%v domains:%v after:%d", q.Addresses, q.Domains, q.Since.Unix())
}

func (f *fakeSource) Search(ctx context.Context, q mailsrc.Query) ([]mailsrc.Ref, error) {
	f.searches = append(f.searches, q)
	f.queries = append(f.queries, queryString(q))
	terms := append(slices.Clone(q.Addresses), q.Domains...)
	var out []mailsrc.Ref
	// Newest first, as providers list mail.
	for i := len(f.msgs) - 1; i >= 0; i-- {
		m := f.msgs[i]
		if m.date.Before(q.Since) {
			continue
		}
		hay := strings.ToLower(m.from + " " + m.to + " " + m.cc)
		for _, t := range terms {
			if strings.Contains(hay, strings.ToLower(t)) {
				out = append(out, mailsrc.Ref{ID: m.id, ThreadID: m.thread})
				break
			}
		}
	}
	return out, nil
}

func notFound() error { return fmt.Errorf("%w: fake", mailsrc.ErrNotFound) }

func (f *fakeSource) Thread(ctx context.Context, id string) ([]mailsrc.Message, error) {
	f.metaCalls[id]++
	var out []mailsrc.Message
	for _, m := range f.msgs {
		if m.thread == id {
			msg := f.message(m)
			msg.Text, msg.Attachments = "", nil
			out = append(out, msg)
		}
	}
	if len(out) == 0 {
		return nil, notFound()
	}
	return out, nil
}

func (f *fakeSource) Message(ctx context.Context, id string) (mailsrc.Message, error) {
	f.fullCalls[id]++
	if err := f.failFull[id]; err != nil {
		delete(f.failFull, id)
		return mailsrc.Message{}, err
	}
	for _, m := range f.msgs {
		if m.id == id {
			return f.message(m), nil
		}
	}
	return mailsrc.Message{}, notFound()
}

func (f *fakeSource) Changes(ctx context.Context, cursor string) (mailsrc.Changes, error) {
	return mailsrc.Changes{}, errors.New("fake: Changes not used by backfill")
}

func (f *fakeSource) Profile(ctx context.Context) (mailsrc.Profile, error) {
	f.profileCalls++
	return mailsrc.Profile{Address: "me@mine.com", Cursor: strconv.FormatUint(f.cursor, 10)}, nil
}

func (f *fakeSource) Aliases(ctx context.Context) ([]string, error) {
	f.aliasesCall++
	if f.aliasesErr != nil {
		return nil, f.aliasesErr
	}
	return slices.Clone(f.aliases), nil
}

func (f *fakeSource) message(m fakeMsg) mailsrc.Message {
	out := mailsrc.Message{
		ID: m.id, ThreadID: m.thread, Date: m.date,
		FromMe: slices.Contains(m.labels, "SENT"), Draft: slices.Contains(m.labels, "DRAFT"),
		Labels: slices.Clone(m.labels),
		From:   m.from, To: m.to, Cc: m.cc, Subject: m.subject,
		DateHeader: m.date.Format(time.RFC1123Z), MessageID: "<" + m.id + "@fake>",
		ListUnsubscribe: m.listUnsub, AutoSubmitted: m.autoSub,
		// A source returns the body with quoted replies trimmed.
		Text: mimetext.TrimQuotes(m.body),
	}
	if m.attachment != "" {
		out.Attachments = []mailsrc.Attachment{{Name: m.attachment, MIMEType: "application/pdf", Size: m.attachmentSize}}
	}
	return out
}
