package imapsrc

// An in-process IMAP server for the tests: go-imap's imapmemserver on a
// loopback listener, behind a TLS-terminating proxy that records every
// command the client sends and can pretend to be Gmail (X-GM-EXT-1 and
// CONDSTORE). Nothing here talks to a real provider.
//
// The CONDSTORE emulation is partial: EXAMINE reports HIGHESTMODSEQ from
// testServer.modseq (a test bumps it to say "something changed"), and the
// proxy removes a UID FETCH's (CHANGEDSINCE n) modifier before
// imapmemserver sees it, so the reply lists every requested UID rather than
// only the changed ones. Source compares the flags with the stored ones, so
// it reports the same changes either way.

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const (
	testUser = "me@example.com"
	testPass = "app-pass-s3cret"
)

type testBox struct {
	name  string
	attrs []imap.MailboxAttr
}

type serverOpts struct {
	boxes      []testBox
	specialUse bool // advertise SPECIAL-USE and LIST-EXTENDED
	gmail      bool // proxy advertises X-GM-EXT-1 and CONDSTORE
	starttls   bool // no proxy: memserver offers STARTTLS directly
	noStartTLS bool // with starttls: the server offers no STARTTLS
	gmailIDs   map[uint32][2]uint64
}

type testServer struct {
	t       *testing.T
	addr    string // what the client dials
	backend string // plain memserver address, for test-side checks
	user    *imapmemserver.User
	pool    *x509.CertPool
	host    string
	port    int

	mu   sync.Mutex
	cmds []string // full client command lines, in order

	modseq atomic.Uint64 // HIGHESTMODSEQ the Gmail proxy reports
}

// listSession serves LIST from a fixed table, so tests control SPECIAL-USE
// attributes (imapmemserver can't set them).
type listSession struct {
	imapserver.Session
	boxes []testBox
}

func (s *listSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	for _, b := range s.boxes {
		if err := w.WriteList(&imap.ListData{Mailbox: b.name, Delim: '/', Attrs: b.attrs}); err != nil {
			return err
		}
	}
	return nil
}

func newTestServer(t *testing.T, o serverOpts) *testServer {
	t.Helper()
	if o.boxes == nil {
		o.boxes = []testBox{{name: "INBOX"}}
	}
	cert, pool := selfSigned(t)

	mem := imapmemserver.New()
	user := imapmemserver.NewUser(testUser, testPass)
	mem.AddUser(user)
	for _, b := range o.boxes {
		if hasAttr(b.attrs, imap.MailboxAttrNoSelect) {
			continue
		}
		if err := user.Create(b.name, nil); err != nil {
			t.Fatal(err)
		}
	}

	caps := imap.CapSet{imap.CapIMAP4rev1: {}}
	if o.specialUse {
		caps[imap.CapSpecialUse] = struct{}{}
		caps[imap.CapListExtended] = struct{}{}
	}
	sopts := &imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &listSession{Session: mem.NewSession(), boxes: o.boxes}, nil, nil
		},
		Caps:         caps,
		InsecureAuth: true,
		Logger:       log.New(io.Discard, "", 0),
	}
	if o.starttls && !o.noStartTLS {
		sopts.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	srv := imapserver.New(sopts)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ts := &testServer{t: t, backend: ln.Addr().String(), user: user, pool: pool}
	ts.modseq.Store(42)
	if o.starttls {
		ts.addr = ts.backend
	} else {
		pln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pln.Close() })
		ts.addr = pln.Addr().String()
		go ts.proxy(pln, o)
	}
	host, port, _ := net.SplitHostPort(ts.addr)
	ts.host = host
	ts.port, _ = strconv.Atoi(port)
	return ts
}

func (ts *testServer) config() Config {
	sec := TLS
	if ts.addr == ts.backend {
		sec = STARTTLS
	}
	return Config{
		Host:      ts.host,
		Port:      ts.port,
		Security:  sec,
		Username:  testUser,
		Password:  testPass,
		TLSConfig: &tls.Config{RootCAs: ts.pool, ServerName: "localhost"},
	}
}

// commands returns the command names sent so far, e.g. "EXAMINE",
// "UID FETCH".
func (ts *testServer) commands() []string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []string
	for _, line := range ts.cmds {
		out = append(out, commandName(line))
	}
	return out
}

func (ts *testServer) lines() []string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]string(nil), ts.cmds...)
}

func commandName(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	name := strings.ToUpper(f[1])
	if name == "UID" && len(f) > 2 {
		name += " " + strings.ToUpper(f[2])
	}
	return name
}

func (ts *testServer) proxy(ln net.Listener, o serverOpts) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go ts.serveProxy(c, o)
	}
}

func (ts *testServer) serveProxy(client net.Conn, o serverOpts) {
	defer client.Close()
	backend, err := net.Dial("tcp", ts.backend)
	if err != nil {
		return
	}
	defer backend.Close()

	var wmu sync.Mutex // whole segments to the client
	var tmu sync.Mutex
	examineTags := map[string]bool{}

	go func() { // server -> client
		br := bufio.NewReader(backend)
		start := true
		for {
			seg, err := br.ReadBytes('\n')
			if err != nil {
				client.Close()
				return
			}
			out := seg
			if start && o.gmail {
				s := string(seg)
				if strings.Contains(s, "CAPABILITY ") {
					s = strings.Replace(s, "IMAP4rev1", "IMAP4rev1 X-GM-EXT-1 CONDSTORE", 1)
				}
				tag, _, _ := strings.Cut(s, " ")
				tmu.Lock()
				ex := examineTags[tag]
				delete(examineTags, tag)
				tmu.Unlock()
				if ex && strings.HasPrefix(s, tag+" OK") {
					s = fmt.Sprintf("* OK [HIGHESTMODSEQ %d] Highest\r\n", ts.modseq.Load()) + s
				}
				out = []byte(s)
			}
			n, lit := literalSize(seg)
			wmu.Lock()
			client.Write(out)
			if lit {
				io.CopyN(client, br, n)
			}
			wmu.Unlock()
			start = !lit
		}
	}()

	br := bufio.NewReader(client)
	for { // client -> server
		seg, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		line := strings.TrimRight(string(seg), "\r\n")
		f := strings.Fields(line)
		if len(f) >= 2 {
			ts.mu.Lock()
			ts.cmds = append(ts.cmds, line)
			ts.mu.Unlock()
		}
		name := commandName(line)
		if o.gmail && name == "UID FETCH" && strings.Contains(line, "X-GM-THRID") {
			var resp bytes.Buffer
			for _, uid := range expandSet(f[3]) {
				ids := o.gmailIDs[uid]
				fmt.Fprintf(&resp, "* 1 FETCH (X-GM-THRID %d X-GM-MSGID %d UID %d)\r\n", ids[0], ids[1], uid)
			}
			fmt.Fprintf(&resp, "%s OK Success\r\n", f[0])
			wmu.Lock()
			client.Write(resp.Bytes())
			wmu.Unlock()
			continue
		}
		if o.gmail && name == "EXAMINE" {
			tmu.Lock()
			examineTags[f[0]] = true
			tmu.Unlock()
			seg = []byte(strings.Replace(line, " (CONDSTORE)", "", 1) + "\r\n")
		}
		if o.gmail && name == "UID FETCH" && changedSince.MatchString(line) {
			seg = []byte(changedSince.ReplaceAllString(line, "") + "\r\n")
		}
		if n, lit := literalSize(seg); lit {
			backend.Write(seg)
			io.CopyN(backend, br, n)
			continue
		}
		backend.Write(seg)
	}
}

// changedSince is CONDSTORE's FETCH modifier, which imapmemserver lacks.
var changedSince = regexp.MustCompile(` \(CHANGEDSINCE \d+\)`)

// setFlags replaces a message's flags, and expunge removes messages, as
// another mail client would: over a separate, unrecorded connection.
func (ts *testServer) setFlags(box string, uid uint32, flags ...imap.Flag) {
	ts.t.Helper()
	ts.backendDo(box, func(c *imapclient.Client) error {
		return c.Store(imap.UIDSetNum(imap.UID(uid)), &imap.StoreFlags{Op: imap.StoreFlagsSet, Silent: true, Flags: flags}, nil).Close()
	})
}

func (ts *testServer) expunge(box string, uids ...uint32) {
	ts.t.Helper()
	ts.backendDo(box, func(c *imapclient.Client) error {
		set := imap.UIDSet{}
		for _, u := range uids {
			set.AddNum(imap.UID(u))
		}
		if err := c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
			return err
		}
		return c.UIDExpunge(set).Close()
	})
}

func (ts *testServer) backendDo(box string, fn func(*imapclient.Client) error) {
	ts.t.Helper()
	c, err := imapclient.DialInsecure(ts.backend, nil)
	if err != nil {
		ts.t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login(testUser, testPass).Wait(); err != nil {
		ts.t.Fatal(err)
	}
	if _, err := c.Select(box, nil).Wait(); err != nil {
		ts.t.Fatal(err)
	}
	if err := fn(c); err != nil {
		ts.t.Fatal(err)
	}
}

func expandSet(s string) []uint32 {
	var out []uint32
	for _, r := range strings.Split(s, ",") {
		a, b, ok := strings.Cut(r, ":")
		lo, _ := strconv.ParseUint(a, 10, 32)
		hi := lo
		if ok {
			hi, _ = strconv.ParseUint(b, 10, 32)
		}
		for u := lo; u <= hi; u++ {
			out = append(out, uint32(u))
		}
	}
	return out
}

// appendMsg stores a message directly through imapmemserver (no IMAP
// command, so nothing is recorded).
func (ts *testServer) appendMsg(box string, date time.Time, raw string, flags ...imap.Flag) {
	ts.t.Helper()
	raw = strings.ReplaceAll(raw, "\n", "\r\n")
	_, err := ts.user.Append(box, bytes.NewReader([]byte(raw)), &imap.AppendOptions{Time: date, Flags: flags})
	if err != nil {
		ts.t.Fatal(err)
	}
}

// flags reads a message's flags, sorted, over a separate, unrecorded
// connection.
func (ts *testServer) flags(box string, uid uint32) []imap.Flag {
	ts.t.Helper()
	c, err := imapclient.DialInsecure(ts.backend, nil)
	if err != nil {
		ts.t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login(testUser, testPass).Wait(); err != nil {
		ts.t.Fatal(err)
	}
	if _, err := c.Select(box, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		ts.t.Fatal(err)
	}
	bufs, err := c.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{Flags: true}).Collect()
	if err != nil || len(bufs) != 1 {
		ts.t.Fatalf("flags: %v (%d results)", err, len(bufs))
	}
	// imapmemserver keeps flags in a map, so their order varies.
	flags := bufs[0].Flags
	slices.Sort(flags)
	return flags
}

func selfSigned(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
