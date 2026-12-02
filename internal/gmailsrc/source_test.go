package gmailsrc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	gmail "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// stubClient is a Client with canned answers, for testing the
// mailsrc.Source adapter without HTTP.
type stubClient struct {
	queries  []string
	threads  map[string][]string // query -> thread IDs
	thread   *gmail.Thread
	full     *gmail.Message
	history  *HistoryChanges
	histNext uint64
	starts   []uint64
	sendAs   []*gmail.SendAs
	err      error // returned by every call when set
}

func (c *stubClient) Search(ctx context.Context, q string) ([]string, error) { return nil, c.err }
func (c *stubClient) SearchThreads(ctx context.Context, q string) ([]string, error) {
	c.queries = append(c.queries, q)
	return c.threads[q], c.err
}
func (c *stubClient) GetThreadMetadata(ctx context.Context, id string) (*gmail.Thread, error) {
	return c.thread, c.err
}
func (c *stubClient) GetFull(ctx context.Context, id string) (*gmail.Message, error) {
	return c.full, c.err
}
func (c *stubClient) History(ctx context.Context, start uint64) (*HistoryChanges, uint64, error) {
	c.starts = append(c.starts, start)
	return c.history, c.histNext, c.err
}
func (c *stubClient) Profile(ctx context.Context) (*gmail.Profile, error) {
	return &gmail.Profile{EmailAddress: "me@gmail.com", HistoryId: 777}, c.err
}
func (c *stubClient) ListSendAs(ctx context.Context) ([]*gmail.SendAs, error) { return c.sendAs, c.err }

func gmailMsg(id, thread string, labels []string, hs map[string]string) *gmail.Message {
	m := &gmail.Message{Id: id, ThreadId: thread, LabelIds: labels, InternalDate: 1767225600000,
		Payload: &gmail.MessagePart{MimeType: "text/plain"}}
	for k, v := range hs {
		m.Payload.Headers = append(m.Payload.Headers, &gmail.MessagePartHeader{Name: k, Value: v})
	}
	return m
}

func TestSourceMessageMapsLabelsToFlags(t *testing.T) {
	sent := SourceMessage(gmailMsg("m1", "t1", []string{"SENT", "INBOX"}, map[string]string{
		"From": "Me <me@gmail.com>", "To": "a@x.com", "Cc": "b@y.com", "Subject": "Hi",
		"Date": "Thu, 1 Jan 2026 00:00:00 +0000", "Message-ID": "<m1@x>", "In-Reply-To": "<m0@x>",
		"References": "<m0@x>", "List-Unsubscribe": "<mailto:u@x>", "Auto-Submitted": "no",
	}))
	want := mailsrc.Message{
		ID: "m1", ThreadID: "t1", Date: time.UnixMilli(1767225600000), FromMe: true,
		Labels: []string{"SENT", "INBOX"}, From: "Me <me@gmail.com>", To: "a@x.com", Cc: "b@y.com",
		Subject: "Hi", DateHeader: "Thu, 1 Jan 2026 00:00:00 +0000", MessageID: "<m1@x>",
		InReplyTo: "<m0@x>", References: "<m0@x>", ListUnsubscribe: "<mailto:u@x>", AutoSubmitted: "no",
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("SourceMessage =\n%+v\nwant\n%+v", sent, want)
	}
	draft := SourceMessage(gmailMsg("m2", "t1", []string{"DRAFT"}, nil))
	if draft.FromMe || !draft.Draft {
		t.Fatalf("draft = %+v", draft)
	}
	inbox := SourceMessage(gmailMsg("m3", "t1", []string{"INBOX", "UNREAD"}, nil))
	if inbox.FromMe || inbox.Draft {
		t.Fatalf("inbox = %+v", inbox)
	}
}

func TestSourceSearchBuildsQueriesAndDedups(t *testing.T) {
	since := time.Unix(1700000000, 0)
	q := BuildQuery(Members([]string{"a@x.com"}, []string{"y.com"}), since)
	c := &stubClient{threads: map[string][]string{q: {"t1", "t2", "t1"}}}
	refs, err := NewSource(c).Search(context.Background(),
		mailsrc.Query{Addresses: []string{"a@x.com"}, Domains: []string{"y.com"}, Since: since})
	if err != nil {
		t.Fatal(err)
	}
	if want := []mailsrc.Ref{{ThreadID: "t1"}, {ThreadID: "t2"}}; !reflect.DeepEqual(refs, want) {
		t.Fatalf("refs = %+v, want %+v", refs, want)
	}
	if len(c.queries) != 1 || c.queries[0] != q {
		t.Fatalf("queries = %q, want [%q]", c.queries, q)
	}

	// No members: nothing is searched (never the whole mailbox).
	c.queries = nil
	if refs, err := NewSource(c).Search(context.Background(), mailsrc.Query{Since: since}); err != nil ||
		len(refs) != 0 || len(c.queries) != 0 {
		t.Fatalf("empty query: refs %v, err %v, queries %q", refs, err, c.queries)
	}
}

func TestSourceSearchSplitsLongMemberLists(t *testing.T) {
	var addrs []string
	for i := 0; i < 200; i++ {
		addrs = append(addrs, fmt.Sprintf("member%03d@example.com", i))
	}
	c := &stubClient{threads: map[string][]string{}}
	if _, err := NewSource(c).Search(context.Background(), mailsrc.Query{Addresses: addrs}); err != nil {
		t.Fatal(err)
	}
	if len(c.queries) < 2 {
		t.Fatalf("queries = %d, want the member list split", len(c.queries))
	}
}

func TestSourceThreadAndMessage(t *testing.T) {
	body := base64.URLEncoding.EncodeToString([]byte("Sounds good.\n\nOn Mon, Jan 5, 2026 at 9:00 AM Amy <amy@x.com> wrote:\n> Lunch?\n"))
	full := gmailMsg("m1", "t1", []string{"INBOX"}, map[string]string{"From": "amy@x.com"})
	full.Payload.Body = &gmail.MessagePartBody{Data: body}
	c := &stubClient{
		thread: &gmail.Thread{Id: "t1", Messages: []*gmail.Message{
			gmailMsg("m0", "", []string{"SENT"}, map[string]string{"From": "me@gmail.com"}), nil, full}},
		full: full,
	}
	src := NewSource(c)
	msgs, err := src.Thread(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != "m0" || msgs[0].ThreadID != "t1" || !msgs[0].FromMe || msgs[1].Text != "" {
		t.Fatalf("Thread = %+v", msgs)
	}
	m, err := src.Message(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(m.Text) != "Sounds good." || strings.Contains(m.Text, "Lunch") || m.From != "amy@x.com" || m.FromMe {
		t.Fatalf("Message = %+v (text %q)", m, m.Text)
	}
}

func TestSourceProfileAndChangesUseDecimalCursors(t *testing.T) {
	c := &stubClient{history: &HistoryChanges{Added: []string{"a"}, Deleted: []string{"d"},
		LabelsChanged: []string{"l"}}, histNext: 900}
	src := NewSource(c)
	p, err := src.Profile(context.Background())
	if err != nil || p.Address != "me@gmail.com" || p.Cursor != "777" {
		t.Fatalf("Profile = %+v, %v", p, err)
	}
	ch, err := src.Changes(context.Background(), p.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	want := mailsrc.Changes{Added: []string{"a"}, Deleted: []string{"d"}, Changed: []string{"l"}, Cursor: "900"}
	if !reflect.DeepEqual(ch, want) || !reflect.DeepEqual(c.starts, []uint64{777}) {
		t.Fatalf("Changes = %+v (starts %v), want %+v", ch, c.starts, want)
	}
	if _, err := src.Changes(context.Background(), "not-a-number"); err == nil {
		t.Fatal("Changes accepted a malformed cursor")
	}
}

func TestSourceErrorsMapToSentinels(t *testing.T) {
	cases := []struct {
		err  error
		want error
	}{
		{fmt.Errorf("%w (invalid_grant)", ErrReauth), mailsrc.ErrReauth},
		{fmt.Errorf("%w (start 1)", ErrHistoryExpired), mailsrc.ErrCursorExpired},
		{&googleapi.Error{Code: http.StatusNotFound}, mailsrc.ErrNotFound},
		{&googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "insufficientPermissions"}}},
			mailsrc.ErrPermissionDenied},
	}
	for _, tc := range cases {
		src := NewSource(&stubClient{err: tc.err})
		_, err := src.Message(context.Background(), "m")
		if !errors.Is(err, tc.want) || !errors.Is(err, tc.err) {
			t.Errorf("Message error %v: want %v and the original in the chain", err, tc.want)
		}
	}
	// The original Gmail error stays reachable, e.g. for the admin's
	// "reconnect" check.
	_, err := NewSource(&stubClient{err: fmt.Errorf("%w (x)", ErrReauth)}).Changes(context.Background(), "1")
	if !errors.Is(err, ErrReauth) || !errors.Is(err, mailsrc.ErrReauth) {
		t.Fatalf("Changes error = %v", err)
	}
	// A rate limit that survived retries is not a sentinel.
	rl := &googleapi.Error{Code: http.StatusTooManyRequests}
	_, err = NewSource(&stubClient{err: rl}).Thread(context.Background(), "t")
	for _, s := range []error{mailsrc.ErrNotFound, mailsrc.ErrPermissionDenied, mailsrc.ErrReauth} {
		if errors.Is(err, s) {
			t.Errorf("rate limit mapped to %v", s)
		}
	}
}

func TestSourceAliasesFilters(t *testing.T) {
	c := &stubClient{sendAs: []*gmail.SendAs{
		{SendAsEmail: "me@mine.com", IsPrimary: true},
		{SendAsEmail: "ME@mine.com"}, // the primary again, not flagged
		{SendAsEmail: "ok@mine.com", VerificationStatus: "accepted"},
		{SendAsEmail: "nover@mine.com"},
		{SendAsEmail: "wait@else.com", VerificationStatus: "pending"},
		{SendAsEmail: " "},
		nil,
	}}
	got, err := NewSource(c).Aliases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ok@mine.com", "nover@mine.com"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Aliases = %v, want %v", got, want)
	}

	c = &stubClient{err: &googleapi.Error{Code: http.StatusForbidden,
		Errors: []googleapi.ErrorItem{{Reason: "insufficientPermissions"}}}}
	if _, err := NewSource(c).Aliases(context.Background()); !errors.Is(err, mailsrc.ErrPermissionDenied) {
		t.Fatalf("Aliases refused = %v, want ErrPermissionDenied", err)
	}
}

func TestThreadHeadersIncludeThreadingHeaders(t *testing.T) {
	joined := strings.Join(ThreadHeaders, ",")
	for _, h := range []string{"Message-ID", "In-Reply-To", "References"} {
		if !strings.Contains(joined, h) {
			t.Errorf("ThreadHeaders lacks %s", h)
		}
	}
}
