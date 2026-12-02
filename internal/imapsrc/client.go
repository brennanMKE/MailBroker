// Package imapsrc reads mail from a standard IMAP server (Gmail, iCloud,
// Fastmail, Yahoo and most others) with a username and app password.
//
// It is read-only by construction, because an app password itself is not
// limited (see issue #0036). The only commands it sends are CAPABILITY,
// STARTTLS, AUTHENTICATE or LOGIN, LIST, EXAMINE (never SELECT), UID SEARCH,
// UID FETCH with BODY.PEEK[] (never BODY[], so \Seen is never set), UID
// FETCH of FLAGS only (with CONDSTORE's CHANGEDSINCE modifier when the
// server offers it) and LOGOUT. No method reaches a command that changes
// the mailbox.
//
// The package never logs, and never puts the password in an error.
package imapsrc

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-sasl"
)

// Security is how the connection is encrypted. There is no plaintext option.
type Security int

const (
	// TLS is implicit TLS, usually on port 993. It is the default.
	TLS Security = iota
	// STARTTLS connects in the clear, usually on port 143, and upgrades to
	// TLS before logging in. If the server refuses STARTTLS, Dial fails.
	STARTTLS
)

func (s Security) String() string {
	switch s {
	case TLS:
		return "tls"
	case STARTTLS:
		return "starttls"
	}
	return "Security(" + strconv.Itoa(int(s)) + ")"
}

// Config says how to reach and log in to one IMAP account.
type Config struct {
	Host     string   // e.g. "imap.gmail.com"
	Port     int      // 0 means 993 for TLS, 143 for STARTTLS
	Security Security // TLS (default) or STARTTLS
	Username string
	Password string // an app password, from the Keychain; never logged

	// TLSConfig is optional. ServerName defaults to Host and the minimum
	// version is TLS 1.2. Tests use it to trust their own certificate.
	TLSConfig *tls.Config

	// DialTimeout bounds connecting and the TLS handshake. 0 means 30s.
	DialTimeout time.Duration
}

func (cfg Config) addr() string {
	port := cfg.Port
	if port == 0 {
		port = 993
		if cfg.Security == STARTTLS {
			port = 143
		}
	}
	return net.JoinHostPort(cfg.Host, strconv.Itoa(port))
}

func (cfg Config) tlsConfig() *tls.Config {
	var tc *tls.Config
	if cfg.TLSConfig != nil {
		tc = cfg.TLSConfig.Clone()
	} else {
		tc = &tls.Config{}
	}
	if tc.ServerName == "" {
		tc.ServerName = cfg.Host
	}
	if tc.MinVersion < tls.VersionTLS12 {
		tc.MinVersion = tls.VersionTLS12
	}
	if tc.NextProtos == nil {
		tc.NextProtos = []string{"imap"}
	}
	return tc
}

// Client is one logged-in, read-only IMAP connection. Its methods are safe
// to call from several goroutines but run one at a time. If a method's
// context is cancelled, the connection is closed and the Client can't be
// used again: Dial a new one.
type Client struct {
	mu        sync.Mutex
	ic        *imapclient.Client
	tap       *tapConn
	caps      imap.CapSet
	gmail     bool // X-GM-EXT-1
	condstore bool
	selected  string
}

// Dial connects, upgrades or starts TLS, and logs in. Errors wrap ErrAuth,
// ErrConnection or ErrThrottled when the cause is one of those.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Host == "" {
		return nil, errors.New("imapsrc: no host")
	}
	if cfg.Username == "" || cfg.Password == "" {
		return nil, fmt.Errorf("%w: no username or password", ErrAuth)
	}
	if cfg.Security != TLS && cfg.Security != STARTTLS {
		return nil, fmt.Errorf("imapsrc: unsupported security %v: plaintext IMAP is refused", cfg.Security)
	}
	timeout := cfg.DialTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	d := &net.Dialer{}
	raw, err := d.DialContext(dctx, "tcp", cfg.addr())
	if err != nil {
		return nil, classify(err)
	}
	var greeting []byte
	if cfg.Security == STARTTLS {
		if err := startTLS(dctx, raw); err != nil {
			raw.Close()
			return nil, err
		}
		greeting = []byte("* OK [mailbroker] TLS established\r\n")
	}
	tc := tls.Client(raw, cfg.tlsConfig())
	if err := tc.HandshakeContext(dctx); err != nil {
		raw.Close()
		return nil, classify(err)
	}

	tap := newTapConn(tc, greeting)
	ic := imapclient.New(tap, &imapclient.Options{
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
	})
	c := &Client{ic: ic, tap: tap}
	if err := c.login(ctx, cfg); err != nil {
		ic.Close()
		return nil, err
	}
	return c, nil
}

// startTLS reads the plaintext greeting and runs STARTTLS before go-imap
// sees the connection, so tapConn can sit above TLS.
func startTLS(ctx context.Context, conn net.Conn) error {
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
		defer conn.SetDeadline(time.Time{})
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return classify(err)
	}
	switch {
	case strings.HasPrefix(line, "* OK"):
	case strings.HasPrefix(line, "* PREAUTH"):
		// RFC 9051 7.1.4: no STARTTLS after PREAUTH, so this would be plaintext.
		return fmt.Errorf("%w: server sent PREAUTH before STARTTLS; plaintext is refused", ErrConnection)
	default:
		return classify(&imap.Error{Type: imap.StatusResponseTypeBye, Text: strings.TrimSpace(line)})
	}
	if _, err := conn.Write([]byte("MBTLS STARTTLS\r\n")); err != nil {
		return classify(err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return classify(err)
		}
		if strings.HasPrefix(line, "* ") {
			continue
		}
		if strings.HasPrefix(line, "MBTLS OK") {
			break
		}
		return fmt.Errorf("%w: server refused STARTTLS (%s); plaintext is refused", ErrConnection, strings.TrimSpace(line))
	}
	if br.Buffered() > 0 {
		return fmt.Errorf("%w: data after STARTTLS reply", ErrConnection)
	}
	return nil
}

func (c *Client) login(ctx context.Context, cfg Config) error {
	return c.run(ctx, classify, func() error {
		if err := c.ic.WaitGreeting(); err != nil {
			return err
		}
		if c.ic.State() == imap.ConnStateNotAuthenticated {
			caps, err := c.ic.Capability().Wait()
			if err != nil {
				return err
			}
			switch {
			case caps.Has(imap.AuthCap(sasl.Plain)):
				err = c.ic.Authenticate(sasl.NewPlainClient("", cfg.Username, cfg.Password))
			case caps.Has(imap.CapLoginDisabled):
				return fmt.Errorf("%w: server offers neither AUTH=PLAIN nor LOGIN", ErrAuth)
			default:
				err = c.ic.Login(cfg.Username, cfg.Password).Wait()
			}
			if err != nil {
				return classifyAuth(err)
			}
		}
		caps, err := c.ic.Capability().Wait()
		if err != nil {
			return err
		}
		c.caps = caps
		c.gmail = caps.Has("X-GM-EXT-1")
		c.condstore = caps.Has(imap.CapCondStore)
		return nil
	})
}

// run calls fn with the lock held, closing the connection if ctx ends first,
// and classifies the error.
func (c *Client) run(ctx context.Context, cls func(error) error, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.ic.Close() })
	err := fn()
	if !stop() {
		return fmt.Errorf("%w: %w", ErrConnection, ctx.Err())
	}
	return cls(err)
}

func (c *Client) do(ctx context.Context, fn func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.run(ctx, classify, fn)
}

// Capabilities returns what the server advertised after login.
func (c *Client) Capabilities() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.caps))
	for cp := range c.caps {
		out = append(out, string(cp))
	}
	return out
}

// HasGmailExtensions reports whether the server advertises X-GM-EXT-1, in
// which case Fetch fills Message.GmailThreadID and GmailMessageID.
func (c *Client) HasGmailExtensions() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gmail
}

// Close logs out and closes the connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		c.ic.Logout().Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return c.ic.Close()
}

// Mailboxes names the mailboxes to read. Sent and All are empty when the
// server has none. On Gmail, All ("[Gmail]/All Mail") also holds the inbox
// and sent mail, so a caller may read it alone.
type Mailboxes struct {
	Inbox string
	Sent  string
	All   string
}

// Names returns the non-empty mailbox names, inbox first.
func (m Mailboxes) Names() []string {
	var out []string
	for _, n := range []string{m.Inbox, m.Sent, m.All} {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// sentFallbacks are tried, in order, when no mailbox has \Sent.
var sentFallbacks = []string{
	"Sent",
	"Sent Items",
	"Sent Messages",
	"Sent Mail",
	"[Gmail]/Sent Mail",
	"[Google Mail]/Sent Mail",
	"INBOX.Sent",
	"INBOX/Sent",
}

// Mailboxes finds the inbox, the sent mailbox and, when present, the \All
// mailbox using LIST and the SPECIAL-USE attributes (RFC 6154), falling back
// to common names for Sent.
func (c *Client) Mailboxes(ctx context.Context) (Mailboxes, error) {
	var list []*imap.ListData
	err := c.do(ctx, func() error {
		var opts *imap.ListOptions
		if c.caps.Has(imap.CapSpecialUse) && (c.caps.Has(imap.CapListExtended) || c.caps.Has(imap.CapIMAP4rev2)) {
			opts = &imap.ListOptions{ReturnSpecialUse: true}
		}
		var err error
		list, err = c.ic.List("", "*", opts).Collect()
		return err
	})
	if err != nil {
		return Mailboxes{}, err
	}
	return pickMailboxes(list), nil
}

func pickMailboxes(list []*imap.ListData) Mailboxes {
	var m Mailboxes
	names := make(map[string]string) // lower-case name -> name
	for _, d := range list {
		if hasAttr(d.Attrs, imap.MailboxAttrNoSelect) || hasAttr(d.Attrs, imap.MailboxAttrNonExistent) {
			continue
		}
		names[strings.ToLower(d.Mailbox)] = d.Mailbox
		if strings.EqualFold(d.Mailbox, "INBOX") && m.Inbox == "" {
			m.Inbox = d.Mailbox
		}
		if hasAttr(d.Attrs, imap.MailboxAttrSent) && m.Sent == "" {
			m.Sent = d.Mailbox
		}
		if hasAttr(d.Attrs, imap.MailboxAttrAll) && m.All == "" {
			m.All = d.Mailbox
		}
	}
	if m.Inbox == "" {
		m.Inbox = "INBOX" // always exists (RFC 9051 5.1)
	}
	if m.Sent == "" {
		for _, f := range sentFallbacks {
			if n, ok := names[strings.ToLower(f)]; ok {
				m.Sent = n
				break
			}
		}
	}
	return m
}

func hasAttr(attrs []imap.MailboxAttr, want imap.MailboxAttr) bool {
	for _, a := range attrs {
		if strings.EqualFold(string(a), string(want)) {
			return true
		}
	}
	return false
}

// MailboxStatus is what EXAMINE reports. A sync keeps UIDValidity, UIDNext
// and HighestModSeq to read only new mail next time; if UIDValidity changes,
// every stored UID for the mailbox is void.
type MailboxStatus struct {
	Name          string
	Messages      uint32
	UIDValidity   uint32
	UIDNext       uint32
	HighestModSeq uint64 // 0 unless the server offers CONDSTORE
}

// Examine opens a mailbox read-only (EXAMINE, never SELECT). Search and
// Fetch work on the mailbox examined last.
func (c *Client) Examine(ctx context.Context, name string) (MailboxStatus, error) {
	var st MailboxStatus
	err := c.do(ctx, func() error {
		data, err := c.ic.Select(name, &imap.SelectOptions{ReadOnly: true, CondStore: c.condstore}).Wait()
		if err != nil {
			c.selected = ""
			return err
		}
		c.selected = name
		st = MailboxStatus{
			Name:          name,
			Messages:      data.NumMessages,
			UIDValidity:   data.UIDValidity,
			UIDNext:       uint32(data.UIDNext),
			HighestModSeq: data.HighestModSeq,
		}
		return nil
	})
	return st, err
}

var errNotExamined = errors.New("imapsrc: no mailbox examined: call Examine first")
