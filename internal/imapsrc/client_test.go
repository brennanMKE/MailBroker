package imapsrc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

var (
	nov20 = time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	nov25 = time.Date(2026, 11, 25, 9, 30, 0, 0, time.UTC)
	jan01 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
)

const (
	msgAmy = `From: Amy <amy@client.com>
To: Me <me@example.com>
Subject: Boat schedule
Date: Fri, 20 Nov 2026 15:00:00 +0000
Message-ID: <a1@client.com>

When does the boat leave?
`
	msgBob = `From: bob@other.com
To: me@example.com
Subject: Unrelated
Date: Fri, 20 Nov 2026 15:00:00 +0000
Message-ID: <b1@other.com>

Not in any group.
`
	msgToCarl = `From: me@example.com
To: carl@sub.client.org
Subject: Re: Hull
Date: Wed, 25 Nov 2026 09:30:00 +0000
Message-ID: <m1@example.com>
In-Reply-To: <c0@sub.client.org>

Sounds good.
`
	msgOldAmy = `From: amy@client.com
To: me@example.com
Subject: Old
Date: Thu, 01 Jan 2026 12:00:00 +0000
Message-ID: <a0@client.com>

Too old.
`
	msgDana = `From: Dana <dana@client.org>
To: me@example.com
Cc: amy@client.com
Subject: =?UTF-8?Q?Plan_=E2=9C=93?=
Date: Wed, 25 Nov 2026 09:30:00 +0000
Message-ID: <d1@client.org>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="XX"

--XX
Content-Type: text/plain; charset=utf-8

See attached.
--XX
Content-Type: application/pdf; name="plan.pdf"
Content-Disposition: attachment; filename="plan.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--XX--
`
)

// seed stores five messages in INBOX: UIDs 1 (amy), 2 (bob), 3 (to carl),
// 4 (old amy) and 5 (dana, with an attachment).
func seed(ts *testServer) {
	ts.appendMsg("INBOX", nov20, msgAmy)
	ts.appendMsg("INBOX", nov20, msgBob)
	ts.appendMsg("INBOX", nov25, msgToCarl)
	ts.appendMsg("INBOX", jan01, msgOldAmy)
	ts.appendMsg("INBOX", nov25, msgDana)
}

var groupMembers = []Member{{Address: "Amy@Client.com"}, {Domain: "@client.org"}}

func dial(t *testing.T, ts *testServer) *Client {
	t.Helper()
	c, err := Dial(context.Background(), ts.config())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestMailboxesFromSpecialUse(t *testing.T) {
	ts := newTestServer(t, serverOpts{specialUse: true, boxes: []testBox{
		{name: "INBOX"},
		{name: "[Gmail]", attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}},
		{name: "[Gmail]/All Mail", attrs: []imap.MailboxAttr{imap.MailboxAttrAll}},
		{name: "[Gmail]/Gesendet", attrs: []imap.MailboxAttr{imap.MailboxAttrSent}},
		{name: "Sent"}, // a user label; \Sent wins over the name
		{name: "[Gmail]/Drafts", attrs: []imap.MailboxAttr{imap.MailboxAttrDrafts}},
	}})
	c := dial(t, ts)
	got, err := c.Mailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Mailboxes{Inbox: "INBOX", Sent: "[Gmail]/Gesendet", All: "[Gmail]/All Mail"}
	if got != want {
		t.Fatalf("Mailboxes = %+v, want %+v", got, want)
	}
	if !slices.Equal(got.Names(), []string{"INBOX", "[Gmail]/Gesendet", "[Gmail]/All Mail"}) {
		t.Fatalf("Names = %v", got.Names())
	}
	i := slices.IndexFunc(ts.lines(), func(l string) bool { return commandName(l) == "LIST" })
	if i < 0 || !strings.Contains(ts.lines()[i], "RETURN (SPECIAL-USE)") {
		t.Fatalf("LIST did not ask for SPECIAL-USE: %v", ts.lines())
	}
}

func TestMailboxesFallBackToNames(t *testing.T) {
	ts := newTestServer(t, serverOpts{boxes: []testBox{
		{name: "INBOX"},
		{name: "Drafts"},
		{name: "Sent Items"},
		{name: "Archive"},
	}})
	c := dial(t, ts)
	got, err := c.Mailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Mailboxes{Inbox: "INBOX", Sent: "Sent Items"}); got != want {
		t.Fatalf("Mailboxes = %+v, want %+v", got, want)
	}
}

func TestExamineReportsUIDState(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	st, err := c.Examine(context.Background(), "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "INBOX" || st.Messages != 5 || st.UIDNext != 6 || st.UIDValidity == 0 || st.HighestModSeq != 0 {
		t.Fatalf("Examine = %+v", st)
	}
}

func TestSearchByMembersSinceAndMinUID(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	ctx := context.Background()
	if _, err := c.Search(ctx, Query{Members: groupMembers}); err == nil {
		t.Fatal("Search before Examine succeeded")
	}
	if _, err := c.Examine(ctx, "INBOX"); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	got, err := c.Search(ctx, Query{Since: since, Members: groupMembers})
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint32{1, 3, 5}; !slices.Equal(got, want) {
		t.Fatalf("Search = %v, want %v", got, want)
	}
	got, err = c.Search(ctx, Query{Members: groupMembers})
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint32{1, 3, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("Search without Since = %v, want %v", got, want)
	}
	got, err = c.Search(ctx, Query{Since: since, Members: groupMembers, MinUID: 4})
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint32{5}; !slices.Equal(got, want) {
		t.Fatalf("Search MinUID 4 = %v, want %v", got, want)
	}
	// "6:*" matches the highest UID (5) on the server; it must be dropped.
	got, err = c.Search(ctx, Query{Members: groupMembers, MinUID: 6})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("Search MinUID 6 = %v, want none", got)
	}
}

func TestSearchSplitsManyMembers(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	ctx := context.Background()
	if _, err := c.Examine(ctx, "INBOX"); err != nil {
		t.Fatal(err)
	}
	var members []Member
	for i := 0; i < 2*membersPerSearch; i++ {
		members = append(members, Member{Address: "nobody" + string(rune('a'+i)) + "@nowhere.test"})
	}
	members = append(members, Member{Address: "amy@client.com"})
	got, err := c.Search(ctx, Query{Members: members})
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint32{1, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("Search = %v, want %v", got, want)
	}
	n := 0
	for _, cmd := range ts.commands() {
		if cmd == "UID SEARCH" {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("sent %d UID SEARCH commands, want 3", n)
	}
}

func TestSearchWithoutMembersSendsNothing(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	if _, err := c.Examine(context.Background(), "INBOX"); err != nil {
		t.Fatal(err)
	}
	got, err := c.Search(context.Background(), Query{Members: []Member{{Address: " "}, {Domain: "@"}}})
	if err != nil || got != nil {
		t.Fatalf("Search = %v, %v; want nil, nil", got, err)
	}
	if slices.Contains(ts.commands(), "UID SEARCH") {
		t.Fatal("sent UID SEARCH with no members")
	}
}

func TestFetchMessage(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	ctx := context.Background()
	if _, err := c.Examine(ctx, "INBOX"); err != nil {
		t.Fatal(err)
	}
	msgs, err := c.Fetch(ctx, []uint32{5, 3, 99})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].UID != 3 || msgs[1].UID != 5 {
		t.Fatalf("Fetch returned UIDs %v", uidsOf(msgs))
	}
	m := msgs[1]
	if !m.InternalDate.Equal(nov25) {
		t.Errorf("InternalDate = %v", m.InternalDate)
	}
	if m.Size != int64(len(m.Raw)) || m.Size == 0 {
		t.Errorf("Size = %d, raw %d bytes", m.Size, len(m.Raw))
	}
	if !bytes.Contains(m.Raw, []byte("See attached.")) || !bytes.HasPrefix(m.Raw, []byte("From: Dana")) {
		t.Errorf("Raw = %q", m.Raw)
	}
	e := m.Envelope
	if e.Subject != "Plan ✓" || e.MessageID != "d1@client.org" {
		t.Errorf("Envelope subject/id = %q %q", e.Subject, e.MessageID)
	}
	if len(e.From) != 1 || e.From[0] != (Address{Name: "Dana", Email: "dana@client.org"}) {
		t.Errorf("From = %+v", e.From)
	}
	if len(e.Cc) != 1 || e.Cc[0].Email != "amy@client.com" {
		t.Errorf("Cc = %+v", e.Cc)
	}
	s := m.Structure
	if s == nil || s.MIMEType != "multipart/mixed" || len(s.Children) != 2 {
		t.Fatalf("Structure = %+v", s)
	}
	if a := s.Children[1]; a.MIMEType != "application/pdf" || a.Filename != "plan.pdf" || a.Disposition != "attachment" {
		t.Errorf("attachment part = %+v", a)
	}
	if got := msgs[0].Envelope.InReplyTo; !slices.Equal(got, []string{"c0@sub.client.org"}) {
		t.Errorf("InReplyTo = %v", got)
	}
	if m.GmailThreadID != 0 || m.GmailMessageID != 0 || c.HasGmailExtensions() {
		t.Errorf("Gmail IDs set on a non-Gmail server")
	}
}

func uidsOf(msgs []Message) []uint32 {
	var out []uint32
	for _, m := range msgs {
		out = append(out, m.UID)
	}
	return out
}

// TestReadOnlyCommands is #0036's guard: run a whole sync's worth of calls
// and fail on any command that could change the mailbox.
func TestReadOnlyCommands(t *testing.T) {
	ts := newTestServer(t, serverOpts{specialUse: true, boxes: []testBox{
		{name: "INBOX"},
		{name: "Sent", attrs: []imap.MailboxAttr{imap.MailboxAttrSent}},
	}})
	seed(ts)
	ts.appendMsg("Sent", nov25, msgToCarl)
	c := dial(t, ts)
	ctx := context.Background()
	boxes, err := c.Mailboxes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range boxes.Names() {
		if _, err := c.Examine(ctx, name); err != nil {
			t.Fatal(err)
		}
		uids, err := c.Search(ctx, Query{Since: jan01, Members: groupMembers})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Fetch(ctx, uids); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	forbidden := []string{"SELECT", "STORE", "UID STORE", "COPY", "UID COPY", "MOVE", "UID MOVE",
		"EXPUNGE", "UID EXPUNGE", "APPEND", "DELETE", "CREATE", "RENAME", "CLOSE",
		"SUBSCRIBE", "UNSUBSCRIBE", "SETACL", "SETMETADATA", "SETQUOTA"}
	allowed := []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "LIST", "EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT"}
	cmds := ts.commands()
	for _, cmd := range cmds {
		if slices.Contains(forbidden, cmd) {
			t.Errorf("sent mutating command %s", cmd)
		}
		if !slices.Contains(allowed, cmd) {
			t.Errorf("sent unexpected command %q", cmd)
		}
	}
	for _, want := range []string{"EXAMINE", "UID SEARCH", "UID FETCH"} {
		if !slices.Contains(cmds, want) {
			t.Errorf("never sent %s; commands: %v", want, cmds)
		}
	}
	for _, line := range ts.lines() {
		if commandName(line) == "UID FETCH" {
			if !strings.Contains(line, "BODY.PEEK[]") || strings.Contains(strings.ReplaceAll(line, "BODY.PEEK[", ""), "BODY[") {
				t.Errorf("fetch is not BODY.PEEK only: %s", line)
			}
		}
	}
}

func TestFetchDoesNotSetSeen(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	ts.appendMsg("INBOX", nov25, msgAmy, imap.FlagSeen, imap.FlagFlagged) // UID 6
	before := map[uint32][]imap.Flag{}
	for uid := uint32(1); uid <= 6; uid++ {
		before[uid] = ts.flags("INBOX", uid)
	}
	if slices.Contains(before[1], imap.FlagSeen) {
		t.Fatal("seed message already \\Seen")
	}

	c := dial(t, ts)
	ctx := context.Background()
	if _, err := c.Examine(ctx, "INBOX"); err != nil {
		t.Fatal(err)
	}
	msgs, err := c.Fetch(ctx, []uint32{1, 2, 3, 4, 5, 6})
	if err != nil || len(msgs) != 6 {
		t.Fatalf("Fetch: %v (%d)", err, len(msgs))
	}
	if !slices.Contains(msgs[5].Flags, string(imap.FlagSeen)) || slices.Contains(msgs[0].Flags, string(imap.FlagSeen)) {
		t.Errorf("Flags as fetched: %v / %v", msgs[0].Flags, msgs[5].Flags)
	}
	for uid := uint32(1); uid <= 6; uid++ {
		if after := ts.flags("INBOX", uid); !slices.Equal(before[uid], after) {
			t.Errorf("UID %d flags changed: %v -> %v", uid, before[uid], after)
		}
	}
}

func TestGmailExtensionsAndCondstore(t *testing.T) {
	ts := newTestServer(t, serverOpts{gmail: true, gmailIDs: map[uint32][2]uint64{
		1: {1700000000000000001, 1800000000000000001},
		5: {1700000000000000005, 1800000000000000005},
	}})
	seed(ts)
	c := dial(t, ts)
	if !c.HasGmailExtensions() {
		t.Fatalf("X-GM-EXT-1 not seen; caps %v", c.Capabilities())
	}
	ctx := context.Background()
	st, err := c.Examine(ctx, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if st.HighestModSeq != 42 {
		t.Errorf("HighestModSeq = %d, want 42", st.HighestModSeq)
	}
	msgs, err := c.Fetch(ctx, []uint32{1, 3, 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("Fetch returned %v", uidsOf(msgs))
	}
	if m := msgs[0]; m.GmailThreadID != 1700000000000000001 || m.GmailMessageID != 1800000000000000001 {
		t.Errorf("UID 1 Gmail IDs = %d %d", m.GmailThreadID, m.GmailMessageID)
	}
	if m := msgs[1]; m.GmailThreadID != 0 || m.GmailMessageID != 0 {
		t.Errorf("UID 3 Gmail IDs = %d %d, want 0", m.GmailThreadID, m.GmailMessageID)
	}
	if m := msgs[2]; m.GmailThreadID != 1700000000000000005 || !bytes.Contains(m.Raw, []byte("See attached.")) {
		t.Errorf("UID 5 = thread %d, raw %d bytes", m.GmailThreadID, len(m.Raw))
	}
	// The connection is still usable after the Gmail fetch.
	if uids, err := c.Search(ctx, Query{Members: groupMembers}); err != nil || len(uids) != 4 {
		t.Fatalf("Search after Gmail fetch = %v, %v", uids, err)
	}
	var sawExamine bool
	for _, line := range ts.lines() {
		if commandName(line) == "EXAMINE" {
			sawExamine = true
			if !strings.Contains(line, "(CONDSTORE)") {
				t.Errorf("EXAMINE without CONDSTORE: %s", line)
			}
		}
	}
	if !sawExamine {
		t.Error("no EXAMINE sent")
	}
}

func TestSTARTTLS(t *testing.T) {
	ts := newTestServer(t, serverOpts{starttls: true})
	seed(ts)
	c := dial(t, ts)
	st, err := c.Examine(context.Background(), "INBOX")
	if err != nil || st.Messages != 5 {
		t.Fatalf("Examine over STARTTLS = %+v, %v", st, err)
	}
}

func TestSTARTTLSRefusedMeansNoPlaintext(t *testing.T) {
	ts := newTestServer(t, serverOpts{starttls: true, noStartTLS: true})
	_, err := Dial(context.Background(), ts.config())
	if !errors.Is(err, ErrConnection) || !strings.Contains(err.Error(), "plaintext is refused") {
		t.Fatalf("Dial = %v, want ErrConnection refusing plaintext", err)
	}
}

func TestPlaintextSecurityRefused(t *testing.T) {
	cfg := Config{Host: "127.0.0.1", Port: 1, Security: Security(7), Username: "u", Password: "p"}
	if _, err := Dial(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("Dial = %v", err)
	}
}

func TestBadPasswordIsErrAuth(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	cfg := ts.config()
	cfg.Password = "wrong-Pa55word"
	_, err := Dial(context.Background(), cfg)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("Dial = %v, want ErrAuth", err)
	}
	if strings.Contains(err.Error(), cfg.Password) {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestUntrustedCertificateIsErrConnection(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	cfg := ts.config()
	cfg.TLSConfig = nil // system roots don't trust the test certificate
	cfg.Host = "localhost"
	_, err := Dial(context.Background(), cfg)
	if !errors.Is(err, ErrConnection) {
		t.Fatalf("Dial = %v, want ErrConnection", err)
	}
}

func TestConnectionRefusedIsErrConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	ln.Close()
	_, err = Dial(context.Background(), Config{Host: "127.0.0.1", Port: addr.Port, Username: "u", Password: "p"})
	if !errors.Is(err, ErrConnection) {
		t.Fatalf("Dial = %v, want ErrConnection", err)
	}
}

func TestCancelClosesConnection(t *testing.T) {
	ts := newTestServer(t, serverOpts{})
	seed(ts)
	c := dial(t, ts)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Examine(ctx, "INBOX"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Examine with cancelled ctx = %v", err)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		auth bool
		want error
	}{
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "Invalid credentials"}, true, ErrAuth},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAlert, Text: "Application-specific password required"}, true, ErrAuth},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAlert, Text: "Too many simultaneous connections. (Failure)"}, true, ErrThrottled},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Text: "Account exceeded command or bandwidth limits. (Failure)"}, false, ErrThrottled},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeLimit, Text: "slow down"}, false, ErrThrottled},
		{&imap.Error{Type: imap.StatusResponseTypeBye, Code: imap.ResponseCodeUnavailable, Text: "Temporary System Problem"}, false, ErrThrottled},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeNonExistent, Text: "No such mailbox"}, false, nil},
		{io.ErrUnexpectedEOF, false, ErrConnection},
		{&net.OpError{Op: "dial", Err: errors.New("refused")}, true, ErrConnection},
	}
	for _, tc := range cases {
		got := classify(tc.err)
		if tc.auth {
			got = classifyAuth(tc.err)
		}
		for _, s := range []error{ErrAuth, ErrConnection, ErrThrottled} {
			if errors.Is(got, s) != (s == tc.want) {
				t.Errorf("classify(%v) = %v, want %v", tc.err, got, tc.want)
			}
		}
	}
}

// TestTapConnPassesLiterals checks that bytes inside a literal are never
// taken for a Gmail fetch reply, even when they look like one.
func TestTapConnPassesLiterals(t *testing.T) {
	body := "MBGM1 OK fake\r\n* 1 FETCH (X-GM-THRID 9 UID 1)\r\n"
	stream := "* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(len(body)) + "}\r\n" + body + ")\r\n" +
		"* 2 FETCH (X-GM-THRID 7 X-GM-MSGID 8 UID 2)\r\n" +
		"MBGM1 OK done\r\n" +
		"A1 OK after\r\n"
	server, client := net.Pipe()
	go func() { server.Write([]byte(stream)); server.Close() }()
	tap := newTapConn(client, nil)
	c := &gmCapture{tag: "MBGM1", ids: map[imap.UID]gmailIDs{}, done: make(chan error, 1)}
	tap.capture = c
	got, _ := io.ReadAll(tap)
	want := "* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(len(body)) + "}\r\n" + body + ")\r\nA1 OK after\r\n"
	if string(got) != want {
		t.Fatalf("passed through:\n%q\nwant\n%q", got, want)
	}
	if err := <-c.done; err != nil {
		t.Fatal(err)
	}
	if len(c.ids) != 1 || c.ids[2] != (gmailIDs{thread: 7, msg: 8}) {
		t.Fatalf("ids = %+v", c.ids)
	}
}
