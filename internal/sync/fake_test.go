package sync

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	gmail "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"

	"github.com/brennanMKE/mailbroker/internal/gmailsrc"
)

// fakeMsg describes one message in the fake mailbox.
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

// fakeGmail is a gmailsrc.Client over an in-memory mailbox. Its search is
// deliberately coarse, like Gmail's: a term matches when it is a substring
// of From, To or Cc, so the bare domain term "client.com" also hits
// "notclient.com" and sync must filter locally.
type fakeGmail struct {
	msgs      []fakeMsg
	historyID uint64

	queries      []string
	metaCalls    map[string]int
	fullCalls    map[string]int
	profileCalls int
	failFull     map[string]error // returned once, then cleared

	aliases     []string // accepted send-as aliases besides me@mine.com
	sendAsErr   error    // returned by ListSendAs when set
	sendAsCalls int
}

var _ gmailsrc.Client = (*fakeGmail)(nil)

func newFake(msgs ...fakeMsg) *fakeGmail {
	return &fakeGmail{msgs: msgs, historyID: 4242,
		metaCalls: map[string]int{}, fullCalls: map[string]int{}, failFull: map[string]error{}}
}

func (f *fakeGmail) Search(ctx context.Context, q string) ([]string, error) {
	return nil, errors.New("fake: Search not used by backfill")
}

func (f *fakeGmail) SearchThreads(ctx context.Context, q string) ([]string, error) {
	f.queries = append(f.queries, q)
	terms, after := parseQuery(q)
	var out []string
	seen := map[string]bool{}
	// Newest first, as Gmail lists threads.
	for i := len(f.msgs) - 1; i >= 0; i-- {
		m := f.msgs[i]
		if m.date.Unix() < after || seen[m.thread] {
			continue
		}
		hay := strings.ToLower(m.from + " " + m.to + " " + m.cc)
		for _, t := range terms {
			if strings.Contains(hay, t) {
				seen[m.thread] = true
				out = append(out, m.thread)
				break
			}
		}
	}
	return out, nil
}

// parseQuery reads the from:(...) terms and after: seconds of a BuildQuery
// query, and checks that to: and cc: carry the same list.
func parseQuery(q string) ([]string, int64) {
	body, afterStr, _ := strings.Cut(q, " after:")
	after, _ := strconv.ParseInt(afterStr, 10, 64)
	inner := strings.TrimSuffix(strings.TrimPrefix(body, "{from:("), ")}")
	from, rest, _ := strings.Cut(inner, ") to:(")
	to, cc, _ := strings.Cut(rest, ") cc:(")
	if from != to || from != cc {
		panic("fake: from/to/cc lists differ in " + q)
	}
	var terms []string
	for _, t := range strings.Split(from, " OR ") {
		terms = append(terms, strings.Trim(t, `"`))
	}
	return terms, after
}

func notFound() error { return &googleapi.Error{Code: http.StatusNotFound, Message: "not found"} }

func (f *fakeGmail) GetThreadMetadata(ctx context.Context, id string) (*gmail.Thread, error) {
	f.metaCalls[id]++
	th := &gmail.Thread{Id: id}
	for _, m := range f.msgs {
		if m.thread == id {
			g := f.message(m)
			g.Payload.Body, g.Payload.Parts = nil, nil
			th.Messages = append(th.Messages, g)
		}
	}
	if len(th.Messages) == 0 {
		return nil, notFound()
	}
	return th, nil
}

func (f *fakeGmail) GetFull(ctx context.Context, id string) (*gmail.Message, error) {
	f.fullCalls[id]++
	if err := f.failFull[id]; err != nil {
		delete(f.failFull, id)
		return nil, err
	}
	for _, m := range f.msgs {
		if m.id == id {
			return f.message(m), nil
		}
	}
	return nil, notFound()
}

func (f *fakeGmail) History(ctx context.Context, start uint64) (*gmailsrc.HistoryChanges, uint64, error) {
	return nil, 0, errors.New("fake: History not used by backfill")
}

func (f *fakeGmail) Profile(ctx context.Context) (*gmail.Profile, error) {
	f.profileCalls++
	return &gmail.Profile{EmailAddress: "me@mine.com", HistoryId: f.historyID}, nil
}

func (f *fakeGmail) ListSendAs(ctx context.Context) ([]*gmail.SendAs, error) {
	f.sendAsCalls++
	if f.sendAsErr != nil {
		return nil, f.sendAsErr
	}
	out := []*gmail.SendAs{{SendAsEmail: "me@mine.com", IsPrimary: true}}
	for _, a := range f.aliases {
		out = append(out, &gmail.SendAs{SendAsEmail: a, VerificationStatus: "accepted"})
	}
	return out, nil
}

func (f *fakeGmail) message(m fakeMsg) *gmail.Message {
	var hs []*gmail.MessagePartHeader
	add := func(name, v string) {
		if v != "" {
			hs = append(hs, &gmail.MessagePartHeader{Name: name, Value: v})
		}
	}
	add("From", m.from)
	add("To", m.to)
	add("Cc", m.cc)
	add("Subject", m.subject)
	add("Date", m.date.Format(time.RFC1123Z))
	add("Message-ID", "<"+m.id+"@fake>")
	add("List-Unsubscribe", m.listUnsub)
	add("Auto-Submitted", m.autoSub)
	text := &gmail.MessagePart{MimeType: "text/plain",
		Body: &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(m.body))}}
	payload := &gmail.MessagePart{MimeType: "multipart/mixed", Headers: hs, Parts: []*gmail.MessagePart{text}}
	if m.attachment != "" {
		payload.Parts = append(payload.Parts, &gmail.MessagePart{MimeType: "application/pdf", Filename: m.attachment,
			Body: &gmail.MessagePartBody{AttachmentId: "att-" + m.id, Size: m.attachmentSize}})
	}
	return &gmail.Message{Id: m.id, ThreadId: m.thread, LabelIds: append([]string(nil), m.labels...),
		InternalDate: m.date.UnixMilli(), Payload: payload}
}
