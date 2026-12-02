package imapsrc

// Tests of Source (issue 0033), the mailsrc.Source over IMAP, against the
// in-process server from server_test.go.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

var (
	nov01 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	nov21 = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	nov26 = time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
)

// rawMsg builds a plain-text message. inReplyTo and refs are bare IDs.
func rawMsg(from, to, subject, id, inReplyTo, refs string, date time.Time, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\nTo: %s\nSubject: %s\nDate: %s\n", from, to, subject, date.Format(time.RFC1123Z))
	if id != "" {
		fmt.Fprintf(&b, "Message-ID: <%s>\n", id)
	}
	if inReplyTo != "" {
		fmt.Fprintf(&b, "In-Reply-To: <%s>\n", inReplyTo)
	}
	if refs != "" {
		fmt.Fprintf(&b, "References: <%s>\n", strings.Join(strings.Fields(refs), ">\n <"))
	}
	fmt.Fprintf(&b, "Content-Type: text/plain; charset=utf-8\n\n%s\n", body)
	return b.String()
}

// sourceServer has an INBOX and a Sent mailbox, plus "[Gmail]/All Mail"
// (\All) when all is set.
func sourceServer(t *testing.T, all, gmail bool, gmailIDs map[uint32][2]uint64) *testServer {
	boxes := []testBox{{name: "INBOX"}, {name: "Sent", attrs: []imap.MailboxAttr{imap.MailboxAttrSent}}}
	if all {
		boxes = append(boxes, testBox{name: "[Gmail]/All Mail", attrs: []imap.MailboxAttr{imap.MailboxAttrAll}})
	}
	return newTestServer(t, serverOpts{specialUse: true, gmail: gmail, gmailIDs: gmailIDs, boxes: boxes})
}

func (ts *testServer) source(known func(context.Context) ([]KnownMessage, error)) *Source {
	s := NewSource(SourceConfig{IMAP: ts.config(), Address: testUser, Known: known})
	s.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	return s
}

func knownList(ms ...KnownMessage) func(context.Context) ([]KnownMessage, error) {
	return func(context.Context) ([]KnownMessage, error) { return ms, nil }
}

var (
	amyA1   = rawMsg("Amy <amy@client.com>", "Me <me@example.com>", "Boat schedule", "a1@client.com", "", "", nov20, "When does the boat leave?")
	meM1    = rawMsg("Me <me@example.com>", "Amy <amy@client.com>", "Re: Boat schedule", "m1@example.com", "a1@client.com", "a1@client.com", nov21, "Friday.")
	bobB1   = rawMsg("bob@other.com", "me@example.com", "Unrelated", "b1@other.com", "", "", nov20, "Not in any group.")
	amyOld  = rawMsg("amy@client.com", "me@example.com", "Old", "a0@client.com", "", "", jan01, "Too old.")
	amyEarl = rawMsg("amy@client.com", "me@example.com", "Early", "e1@client.com", "", "", nov20.Add(-10*time.Hour), "Same day, before the cut-off.")
)

func TestSourceSearchAllMailAndSent(t *testing.T) {
	ts := sourceServer(t, true, false, nil)
	ts.appendMsg("INBOX", nov20, amyA1)
	ts.appendMsg("[Gmail]/All Mail", nov20, amyA1)
	ts.appendMsg("[Gmail]/All Mail", nov21, meM1)
	ts.appendMsg("Sent", nov21, meM1, imap.FlagSeen)
	ts.appendMsg("[Gmail]/All Mail", nov20, bobB1)
	ts.appendMsg("[Gmail]/All Mail", jan01, amyOld)
	ctx := context.Background()
	s := ts.source(nil)

	refs, err := s.Search(ctx, mailsrc.Query{Addresses: []string{"amy@client.com"}, Since: nov01})
	if err != nil {
		t.Fatal(err)
	}
	want := []mailsrc.Ref{
		{ID: "mid:a1@client.com", ThreadID: "msgid:a1@client.com"},
		{ID: "mid:m1@example.com", ThreadID: "msgid:a1@client.com"},
	}
	if !slices.Equal(refs, want) {
		t.Fatalf("refs = %+v, want %+v", refs, want)
	}
	for _, line := range ts.lines() {
		if commandName(line) == "EXAMINE" && strings.Contains(line, "INBOX") {
			t.Errorf("read INBOX although All Mail exists: %s", line)
		}
	}

	a1, err := s.Message(ctx, "mid:a1@client.com")
	if err != nil {
		t.Fatal(err)
	}
	if a1.FromMe || a1.Draft || a1.From != `"Amy" <amy@client.com>` || a1.To != `"Me" <me@example.com>` ||
		a1.Subject != "Boat schedule" || a1.MessageID != "<a1@client.com>" || !a1.Date.Equal(nov20) ||
		a1.Text != "When does the boat leave?" {
		t.Errorf("a1 = %+v", a1)
	}
	m1, err := s.Message(ctx, "mid:m1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !m1.FromMe || m1.InReplyTo != "<a1@client.com>" || m1.References != "<a1@client.com>" ||
		!slices.Contains(m1.Labels, `\Seen`) {
		t.Errorf("m1 (in All Mail and Sent) = %+v, want FromMe with Sent's flags", m1)
	}

	th, err := s.Thread(ctx, "msgid:a1@client.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(th) != 2 || th[0].ID != "mid:a1@client.com" || th[1].ID != "mid:m1@example.com" || th[0].Text != "" {
		t.Errorf("thread = %+v", th)
	}
	if _, err := s.Thread(ctx, "msgid:nope"); !errors.Is(err, mailsrc.ErrNotFound) {
		t.Errorf("unknown thread: %v", err)
	}
	if _, err := s.Message(ctx, "mid:b1@other.com"); !errors.Is(err, mailsrc.ErrNotFound) {
		t.Errorf("message not found by the search: %v", err)
	}
	if _, err := s.Aliases(ctx); !errors.Is(err, mailsrc.ErrUnsupported) {
		t.Errorf("Aliases: %v, want ErrUnsupported", err)
	}
	if refs, err := s.Search(ctx, mailsrc.Query{Since: nov01}); err != nil || refs != nil {
		t.Errorf("empty query = %v, %v", refs, err)
	}
}

func TestSourceSearchChecksDatesLocally(t *testing.T) {
	ts := sourceServer(t, false, false, nil)
	ts.appendMsg("INBOX", nov20.Add(-10*time.Hour), amyEarl)
	ts.appendMsg("INBOX", nov20, amyA1)
	s := ts.source(nil)
	refs, err := s.Search(context.Background(), mailsrc.Query{Domains: []string{"client.com"}, Since: nov20.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ID != "mid:a1@client.com" {
		t.Errorf("refs = %+v, want only a1 (e1 is the same day but earlier)", refs)
	}
}

func TestSourceGmailThreadIDs(t *testing.T) {
	ts := sourceServer(t, false, true, map[uint32][2]uint64{1: {777, 1001}, 2: {888, 1002}})
	ts.appendMsg("INBOX", nov20, amyA1)                                                                                                  // UID 1
	ts.appendMsg("INBOX", nov25, rawMsg("amy@client.com", "me@example.com", "Re: x", "a2@client.com", "a1@client.com", "", nov25, "Hi")) // UID 2
	s := ts.source(nil)
	refs, err := s.Search(context.Background(), mailsrc.Query{Addresses: []string{"amy@client.com"}, Since: nov01})
	if err != nil {
		t.Fatal(err)
	}
	// X-GM-THRID wins over the headers, which would put both in one thread.
	want := []mailsrc.Ref{{ID: "mid:a1@client.com", ThreadID: "native:777"}, {ID: "mid:a2@client.com", ThreadID: "native:888"}}
	if !slices.Equal(refs, want) {
		t.Errorf("refs = %+v, want %+v", refs, want)
	}
}

func TestSourceThreadsAgainstStoredMessages(t *testing.T) {
	ts := sourceServer(t, false, false, nil)
	// Links two stored threads, and replies into a thread stored under an
	// ID that isn't a header key.
	ts.appendMsg("INBOX", nov25, rawMsg("amy@client.com", "me@example.com", "Re: both", "n1@client.com", "y1@client.com", "x1@client.com y1@client.com", nov25, "Both."))
	ts.appendMsg("INBOX", nov26, rawMsg("amy@client.com", "me@example.com", "Re: legacy", "n2@client.com", "p1@client.com", "", nov26, "Legacy."))
	known := knownList(
		KnownMessage{ID: "mid:x1@client.com", ThreadID: "msgid:x1@client.com", MessageID: "<x1@client.com>",
			Subject: "Hull", From: "amy@client.com", To: "me@example.com", Date: nov20},
		KnownMessage{ID: "mid:y1@client.com", ThreadID: "msgid:y1@client.com", MessageID: "<y1@client.com>",
			Subject: "Sails", From: "amy@client.com", To: "me@example.com", Date: nov21},
		KnownMessage{ID: "mid:p1@client.com", ThreadID: "legacy-thread", MessageID: "<p1@client.com>",
			Subject: "Legacy", From: "amy@client.com", To: "me@example.com", Date: nov21},
	)
	s := ts.source(known)
	refs, err := s.Search(context.Background(), mailsrc.Query{Addresses: []string{"amy@client.com"}, Since: nov01})
	if err != nil {
		t.Fatal(err)
	}
	want := []mailsrc.Ref{
		{ID: "mid:n1@client.com", ThreadID: "msgid:x1@client.com"},
		{ID: "mid:n2@client.com", ThreadID: "legacy-thread"},
	}
	if !slices.Equal(refs, want) {
		t.Errorf("refs = %+v, want %+v", refs, want)
	}
	merges := s.TakeMerges()
	if !slices.Equal(merges, []mailsrc.ThreadMerge{{From: "msgid:y1@client.com", Into: "msgid:x1@client.com"}}) {
		t.Errorf("merges = %+v", merges)
	}
	if again := s.TakeMerges(); len(again) != 0 {
		t.Errorf("merges taken twice: %+v", again)
	}
}

func TestSourceChangesAndCursor(t *testing.T) {
	ts := sourceServer(t, false, false, nil)
	ts.appendMsg("INBOX", nov20, amyA1)
	ctx := context.Background()
	p, err := ts.source(nil).Profile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p.Address != testUser || !strings.HasPrefix(p.Cursor, cursorPrefix) {
		t.Fatalf("profile = %+v", p)
	}
	ch, err := ts.source(nil).Changes(ctx, p.Cursor)
	if err != nil || len(ch.Added) != 0 || ch.Cursor != p.Cursor {
		t.Fatalf("no new mail: %+v, %v", ch, err)
	}

	ts.appendMsg("INBOX", nov25, bobB1)
	ts.appendMsg("INBOX", nov25, rawMsg("amy@client.com", "me@example.com", "Re: Boat schedule", "a2@client.com", "a1@client.com", "", nov25, "Also..."))
	ts.appendMsg("Sent", nov26, meM1)
	s := ts.source(nil)
	ch, err = s.Changes(ctx, p.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ch.Added, []string{"mid:b1@other.com", "mid:a2@client.com", "mid:m1@example.com"}) {
		t.Errorf("added = %v", ch.Added)
	}
	if m, err := s.Message(ctx, "mid:m1@example.com"); err != nil || !m.FromMe || m.ThreadID != "msgid:a1@client.com" {
		t.Errorf("m1 = %+v, %v", m, err)
	}
	if len(ch.Deleted) != 0 || len(ch.Changed) != 0 {
		t.Errorf("deleted/changed = %v/%v", ch.Deleted, ch.Changed)
	}
	cur, err := decodeCursor(ch.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(cur.Boxes) != 2 || cur.Boxes[0].Name != "INBOX" || cur.Boxes[0].UIDNext != 4 || cur.Boxes[1].UIDNext != 2 {
		t.Errorf("cursor = %+v", cur)
	}
	if again, err := ts.source(nil).Changes(ctx, ch.Cursor); err != nil || len(again.Added) != 0 {
		t.Errorf("second pass = %+v, %v", again, err)
	}

	// INBOX recreated: UIDVALIDITY changes and the cursor is void.
	if err := ts.user.Delete("INBOX"); err != nil {
		t.Fatal(err)
	}
	if err := ts.user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.source(nil).Changes(ctx, ch.Cursor); !errors.Is(err, mailsrc.ErrCursorExpired) {
		t.Errorf("after UIDVALIDITY change: %v, want ErrCursorExpired", err)
	}
	for _, bad := range []string{"", "4242", "imap:{", `imap:{"v":9,"boxes":[]}`} {
		if _, err := ts.source(nil).Changes(ctx, bad); !errors.Is(err, mailsrc.ErrCursorExpired) {
			t.Errorf("cursor %q: %v, want ErrCursorExpired", bad, err)
		}
	}
}

func TestSourceGmailCursorHasModSeq(t *testing.T) {
	ts := sourceServer(t, false, true, nil)
	p, err := ts.source(nil).Profile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cur, err := decodeCursor(p.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Boxes[0].HighestModSeq != 42 {
		t.Errorf("cursor = %+v, want HIGHESTMODSEQ 42", cur)
	}
}

func TestSourceBadPasswordIsReauth(t *testing.T) {
	ts := sourceServer(t, false, false, nil)
	cfg := ts.config()
	cfg.Password = "wrong"
	s := NewSource(SourceConfig{IMAP: cfg})
	attempts := 0
	s.dial = func(ctx context.Context, c Config) (*Client, error) { attempts++; return Dial(ctx, c) }
	_, err := s.Profile(context.Background())
	if !errors.Is(err, mailsrc.ErrReauth) || !errors.Is(err, ErrAuth) {
		t.Errorf("err = %v, want ErrReauth wrapping ErrAuth", err)
	}
	if attempts != 1 {
		t.Errorf("a refused login was tried %d times", attempts)
	}
}

func TestSourceRetriesThrottlingAndDrops(t *testing.T) {
	ts := sourceServer(t, false, false, nil)
	s := ts.source(nil)
	attempts := 0
	s.dial = func(ctx context.Context, c Config) (*Client, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("%w: too many simultaneous connections", ErrThrottled)
		}
		return Dial(ctx, c)
	}
	if _, err := s.Profile(context.Background()); err != nil || attempts != 2 {
		t.Errorf("throttled once: err %v after %d attempts", err, attempts)
	}

	cfg := ts.config()
	cfg.Port = closedPort(t)
	s = NewSource(SourceConfig{IMAP: cfg})
	s.backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	attempts = 0
	s.dial = func(ctx context.Context, c Config) (*Client, error) { attempts++; return Dial(ctx, c) }
	if _, err := s.Profile(context.Background()); !errors.Is(err, ErrConnection) || attempts != 4 {
		t.Errorf("unreachable: err %v after %d attempts, want ErrConnection after 4", err, attempts)
	}
}

// closedPort returns a loopback port nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// TestSourceReadOnlyCommands is #0036's guard for the Source: every command
// a whole pass sends (Profile, Search, Changes) is on the read-only list.
func TestSourceReadOnlyCommands(t *testing.T) {
	for _, mode := range readOnlyModes {
		t.Run(mode.name, func(t *testing.T) {
			ts := readOnlyServer(t, mode.gmail)
			ctx := context.Background()
			p, err := ts.source(nil).Profile(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ts.source(nil).Search(ctx, mailsrc.Query{Addresses: []string{"amy@client.com"}, Domains: []string{"client.org"}, Since: jan01}); err != nil {
				t.Fatal(err)
			}
			ts.appendMsg("INBOX", nov25, amyA1)
			ch, err := ts.source(nil).Changes(ctx, p.Cursor)
			if err != nil || len(ch.Added) != 1 {
				t.Fatalf("changes = %+v, %v", ch, err)
			}
			for _, cmd := range ts.commands() {
				if slices.Contains(mutatingCommands, cmd) || !slices.Contains(readCommands, cmd) {
					t.Errorf("sent %s", cmd)
				}
			}
			for _, line := range ts.lines() {
				if commandName(line) == "UID FETCH" && !strings.Contains(line, "X-GM-THRID") && !strings.Contains(line, "BODY.PEEK[]") {
					t.Errorf("fetch is not BODY.PEEK: %s", line)
				}
			}
		})
	}
}
