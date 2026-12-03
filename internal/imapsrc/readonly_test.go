package imapsrc

// Issue #0036: an IMAP app password can read, change, delete and send
// mail, so the read-only guarantee has to come from this package. These
// tests check it three ways: the exported API has no mutating method, the
// commands a whole sync sends are all read-only, and a whole sync leaves
// every flag on the server as it was.

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
)

// readOnlyAPI is every exported function and method in the package. Adding
// one fails TestAPIExposesOnlyReadOperations until it is reviewed against
// #0036 and listed here.
var readOnlyAPI = []string{
	"Dial",
	"Security.String",
	"Mailboxes.Names",
	"Client.Capabilities",
	"Client.HasGmailExtensions",
	"Client.Mailboxes",
	"Client.Examine",
	"Client.Search",
	"Client.Fetch",
	"Client.Close",
	// The mailsrc.Source adapter (#0033). It holds no Client between calls
	// and reaches the server only through the methods above plus the
	// unexported uidsFrom (UID SEARCH UID n:*) and flagsOf (UID FETCH of
	// FLAGS only, with CHANGEDSINCE under CONDSTORE; #0042).
	"NewSource",
	"Source.Profile",
	"Source.Aliases",
	"Source.Search",
	"Source.Thread",
	"Source.Message",
	"Source.Changes",
	"Source.TakeMerges",
	// Pure ID functions for switching a Gmail API account to IMAP (#0038).
	// They take strings and touch no connection.
	"MessageSourceID",
	"GmailAPIThreadSourceID",
}

// mutatingCommands change the mailbox, its flags or the account. CLOSE is
// here because, on a SELECTed mailbox, it expunges.
var mutatingCommands = []string{
	"SELECT", "STORE", "UID STORE", "COPY", "UID COPY", "MOVE", "UID MOVE",
	"EXPUNGE", "UID EXPUNGE", "APPEND", "DELETE", "CREATE", "RENAME", "CLOSE",
	"SUBSCRIBE", "UNSUBSCRIBE", "SETACL", "DELETEACL", "SETMETADATA", "SETQUOTA",
}

// readCommands is everything a sync is allowed to send.
var readCommands = []string{
	"CAPABILITY", "AUTHENTICATE", "LOGIN", "LIST", "EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT",
}

// TestAPIExposesOnlyReadOperations parses the package's non-test sources and
// fails if an exported function or method is not on the reviewed list, or if
// any exported signature or struct field hands out the underlying go-imap
// client or connection, through which a caller could send any command.
func TestAPIExposesOnlyReadOperations(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no package sources found")
	}
	leaks := func(where, expr string) {
		for _, bad := range []string{"imapclient.", "net.Conn", "tapConn"} {
			if strings.Contains(expr, bad) {
				t.Errorf("%s exposes %s: %s", where, bad, expr)
			}
		}
	}

	var got []string
	for _, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				name := d.Name.Name
				if d.Recv != nil {
					recv := types.ExprString(d.Recv.List[0].Type)
					recv = strings.TrimPrefix(recv, "*")
					if !ast.IsExported(recv) {
						continue
					}
					name = recv + "." + name
				}
				got = append(got, name)
				leaks(name, types.ExprString(d.Type))
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || !ts.Name.IsExported() {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						leaks(ts.Name.Name, types.ExprString(ts.Type))
						continue
					}
					for _, field := range st.Fields.List {
						if len(field.Names) == 0 {
							t.Errorf("%s embeds %s; embedded fields promote their methods", ts.Name.Name, types.ExprString(field.Type))
							continue
						}
						for _, n := range field.Names {
							if n.IsExported() {
								leaks(ts.Name.Name+"."+n.Name, types.ExprString(field.Type))
							}
						}
					}
				}
			}
		}
	}
	for _, name := range got {
		if !slices.Contains(readOnlyAPI, name) {
			t.Errorf("exported %s is not on the reviewed read-only list (#0036)", name)
		}
	}
	for _, name := range readOnlyAPI {
		if !slices.Contains(got, name) {
			t.Errorf("reviewed %s no longer exists; update readOnlyAPI", name)
		}
	}
}

// syncAll runs everything a sync does: list the mailboxes, then examine,
// search and fetch each one, then log out.
func syncAll(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	boxes, err := c.Mailboxes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes.Names()) < 2 {
		t.Fatalf("Mailboxes = %+v, want INBOX and Sent", boxes)
	}
	for _, name := range boxes.Names() {
		if _, err := c.Examine(ctx, name); err != nil {
			t.Fatal(err)
		}
		uids, err := c.Search(ctx, Query{Since: jan01, Members: groupMembers})
		if err != nil {
			t.Fatal(err)
		}
		if len(uids) == 0 {
			t.Fatalf("Search in %s found nothing", name)
		}
		if _, err := c.Fetch(ctx, uids); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// followStored runs what Changes does for stored mail (#0042) with every
// seeded message stored: under CONDSTORE (gmail) a pass after HIGHESTMODSEQ
// grew, which sends UID FETCH (UID FLAGS) (CHANGEDSINCE n), then in both
// modes a pass that compares every stored copy (UID FETCH (UID FLAGS)).
func followStored(t *testing.T, ts *testServer, gmail bool, counts map[string]uint32) {
	t.Helper()
	ctx := context.Background()
	p, err := ts.source(nil).Profile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := decodeCursor(p.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	var known []KnownMessage
	for _, b := range cur.Boxes {
		for uid := uint32(1); uid <= counts[b.Name]; uid++ {
			known = append(known, KnownMessage{ID: "stored:" + key(b.Name, uid), ThreadID: "t",
				Locations: []mailsrc.Location{{Mailbox: b.Name, UIDValidity: b.UIDValidity, UID: uid}}})
		}
	}
	if gmail {
		ts.modseq.Add(1)
		ch, err := ts.source(knownList(known...)).Changes(ctx, p.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(ch.Changed) == 0 {
			t.Error("CHANGEDSINCE pass reported no flag changes")
		}
	}
	s := ts.source(knownList(known...))
	s.cfg.RecheckEvery = -1
	ch, err := s.Changes(ctx, p.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Deleted) != 0 {
		t.Errorf("full check deleted %v", ch.Deleted)
	}
}

// flagsFetch is a flags-only UID FETCH, with CONDSTORE's modifier or not.
var flagsFetch = regexp.MustCompile(`^\S+ UID FETCH [0-9:,]+ \(UID FLAGS\)( \(CHANGEDSINCE \d+\))?$`)

// readOnlyServer is a server with an INBOX and a Sent mailbox whose
// messages carry a mix of flags, as Gmail or as a plain IMAP server.
func readOnlyServer(t *testing.T, gmail bool) *testServer {
	ts := newTestServer(t, serverOpts{specialUse: true, gmail: gmail, boxes: []testBox{
		{name: "INBOX"},
		{name: "Sent", attrs: []imap.MailboxAttr{imap.MailboxAttrSent}},
	}})
	seed(ts)                                                              // INBOX UIDs 1-5, no flags
	ts.appendMsg("INBOX", nov25, msgAmy, imap.FlagSeen, imap.FlagFlagged) // UID 6
	ts.appendMsg("INBOX", nov20, msgDana, imap.FlagAnswered)              // UID 7
	ts.appendMsg("Sent", nov25, msgToCarl, imap.FlagSeen)                 // UID 1
	ts.appendMsg("Sent", nov25, msgToCarl)                                // UID 2
	return ts
}

var readOnlyModes = []struct {
	name  string
	gmail bool
}{
	{"plain", false},
	{"gmail", true}, // adds CONDSTORE and the package's own X-GM UID FETCH
}

// TestReadOnlyCommands is #0036's guard: run a whole sync against the
// in-process server and fail on any command that could change the mailbox,
// and on any command not on the read-only list.
func TestReadOnlyCommands(t *testing.T) {
	for _, mode := range readOnlyModes {
		t.Run(mode.name, func(t *testing.T) {
			ts := readOnlyServer(t, mode.gmail)
			c := dial(t, ts)
			if c.HasGmailExtensions() != mode.gmail {
				t.Fatalf("HasGmailExtensions = %v", c.HasGmailExtensions())
			}
			syncAll(t, c)
			followStored(t, ts, mode.gmail, map[string]uint32{"INBOX": 7, "Sent": 2})

			cmds := ts.commands()
			for _, cmd := range cmds {
				if slices.Contains(mutatingCommands, cmd) {
					t.Errorf("sent mutating command %s", cmd)
				}
				if !slices.Contains(readCommands, cmd) {
					t.Errorf("sent unexpected command %q", cmd)
				}
			}
			for _, want := range []string{"LIST", "EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT"} {
				if !slices.Contains(cmds, want) {
					t.Errorf("never sent %s; commands: %v", want, cmds)
				}
			}
			sawGmail, sawFlags, sawChangedSince := false, false, false
			for _, line := range ts.lines() {
				if commandName(line) != "UID FETCH" {
					continue
				}
				if m := flagsFetch.FindStringSubmatch(line); m != nil {
					// Source's own flags fetch (#0042): flags only.
					sawFlags = true
					sawChangedSince = sawChangedSince || m[1] != ""
					continue
				}
				if strings.Contains(line, "X-GM-THRID") {
					// The package's own Gmail fetch: IDs only, no body.
					sawGmail = true
					if strings.Contains(line, "BODY") || strings.Contains(line, "RFC822") {
						t.Errorf("Gmail ID fetch asks for content: %s", line)
					}
					continue
				}
				if !strings.Contains(line, "BODY.PEEK[]") || strings.Contains(strings.ReplaceAll(line, "BODY.PEEK[", ""), "BODY[") {
					t.Errorf("fetch is not BODY.PEEK only: %s", line)
				}
				// RFC822 and RFC822.TEXT set \Seen like BODY[]; RFC822.SIZE does not.
				if strings.Contains(strings.ReplaceAll(line, "RFC822.SIZE", ""), "RFC822") {
					t.Errorf("fetch uses RFC822, which sets \\Seen: %s", line)
				}
			}
			if sawGmail != mode.gmail {
				t.Errorf("Gmail ID fetch sent = %v, want %v", sawGmail, mode.gmail)
			}
			if !sawFlags {
				t.Error("never sent the flags-only UID FETCH")
			}
			if sawChangedSince != mode.gmail {
				t.Errorf("CHANGEDSINCE sent = %v, want %v (only with CONDSTORE)", sawChangedSince, mode.gmail)
			}
		})
	}
}

// TestSyncLeavesFlagsUnchanged checks every message's flags on the server
// before and after a whole sync of every mailbox: \Seen is never added and
// nothing else moves.
func TestSyncLeavesFlagsUnchanged(t *testing.T) {
	for _, mode := range readOnlyModes {
		t.Run(mode.name, func(t *testing.T) {
			ts := readOnlyServer(t, mode.gmail)
			counts := map[string]uint32{"INBOX": 7, "Sent": 2}
			before := map[string][]imap.Flag{}
			for box, n := range counts {
				for uid := uint32(1); uid <= n; uid++ {
					before[key(box, uid)] = ts.flags(box, uid)
				}
			}
			if slices.Contains(before[key("INBOX", 1)], imap.FlagSeen) || slices.Contains(before[key("Sent", 2)], imap.FlagSeen) {
				t.Fatal("seed messages already \\Seen")
			}

			syncAll(t, dial(t, ts))
			followStored(t, ts, mode.gmail, counts)

			for box, n := range counts {
				for uid := uint32(1); uid <= n; uid++ {
					k := key(box, uid)
					if after := ts.flags(box, uid); !slices.Equal(before[k], after) {
						t.Errorf("%s flags changed: %v -> %v", k, before[k], after)
					}
				}
			}
		})
	}
}

func key(box string, uid uint32) string {
	return fmt.Sprintf("%s/%d", box, uid)
}
