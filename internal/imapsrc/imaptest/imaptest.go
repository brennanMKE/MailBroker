// Package imaptest runs an in-process IMAP server for tests in other
// packages: go-imap's imapmemserver on a loopback listener with implicit
// TLS and a self-signed certificate. Nothing here talks to a real provider.
//
// It is meant only for tests; production code must not import it.
package imaptest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// Mailbox is a mailbox the server lists, with its SPECIAL-USE attributes
// (e.g. imap.MailboxAttrSent).
type Mailbox struct {
	Name  string
	Attrs []imap.MailboxAttr
}

// Options configure NewServer.
type Options struct {
	// Username and Password are the one account's credentials.
	Username string
	Password string
	// Mailboxes are listed by LIST. Nil means INBOX only.
	Mailboxes []Mailbox
}

// Server is a running in-process IMAP server.
type Server struct {
	Host string
	Port int
	// ClientTLS trusts the server's certificate; pass it as
	// imapsrc.Config.TLSConfig.
	ClientTLS *tls.Config
}

// listSession serves LIST from a fixed table, so tests control the
// SPECIAL-USE attributes (imapmemserver can't set them).
type listSession struct {
	imapserver.Session
	boxes []Mailbox
}

func (s *listSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	for _, b := range s.boxes {
		if err := w.WriteList(&imap.ListData{Mailbox: b.Name, Delim: '/', Attrs: b.Attrs}); err != nil {
			return err
		}
	}
	return nil
}

// NewServer starts a server that stops when the test ends.
func NewServer(t testing.TB, o Options) *Server {
	t.Helper()
	if o.Mailboxes == nil {
		o.Mailboxes = []Mailbox{{Name: "INBOX"}}
	}
	cert, pool := selfSigned(t)

	mem := imapmemserver.New()
	user := imapmemserver.NewUser(o.Username, o.Password)
	mem.AddUser(user)
	// imapmemserver.NewUser starts with no mailboxes at all, INBOX included.
	for _, b := range o.Mailboxes {
		if err := user.Create(b.Name, nil); err != nil {
			t.Fatal(err)
		}
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &listSession{Session: mem.NewSession(), boxes: o.Mailboxes}, nil, nil
		},
		Caps:   imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapSpecialUse: {}, imap.CapListExtended: {}},
		Logger: log.New(io.Discard, "", 0),
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	return &Server{Host: host, Port: p, ClientTLS: &tls.Config{RootCAs: pool, ServerName: "localhost"}}
}

func selfSigned(t testing.TB) (tls.Certificate, *x509.CertPool) {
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
