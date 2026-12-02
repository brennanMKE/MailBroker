package imapsrc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/emersion/go-imap/v2"
)

// go-imap v2 does not know Gmail's X-GM-EXT-1 fetch items: it fails the whole
// connection on an unknown FETCH attribute. So the Gmail IDs are fetched by a
// command this package writes itself, on the same connection, and the replies
// to it are taken out of the byte stream before go-imap's reader sees them.
//
// tapConn sits between go-imap and the network. It passes every byte through
// unchanged except, while a Gmail fetch is in flight, the untagged FETCH
// lines carrying X-GM-* items and the fetch's own tagged completion. Server
// literals ({n}) are passed through raw, so message bodies are never parsed
// as lines.
//
// The only command it writes is UID FETCH (X-GM-THRID X-GM-MSGID), which
// reads and changes nothing.
type tapConn struct {
	net.Conn
	br *bufio.Reader

	// Reader state. Only go-imap's reader goroutine calls Read.
	pending []byte // bytes ready to hand to go-imap
	literal int64  // raw literal bytes still to pass through
	atStart bool   // the next segment starts a new response
	readErr error  // returned once pending is drained

	mu      sync.Mutex
	capture *gmCapture
	dead    error
}

type gmCapture struct {
	tag  string
	ids  map[imap.UID]gmailIDs
	done chan error // buffered, receives exactly once
}

type gmailIDs struct {
	thread, msg uint64
}

// newTapConn wraps conn. A non-empty greeting is handed to go-imap before
// any network data (used after a STARTTLS this package did itself, where the
// server's real greeting was already read).
func newTapConn(conn net.Conn, greeting []byte) *tapConn {
	return &tapConn{
		Conn:    conn,
		br:      bufio.NewReaderSize(conn, 64*1024),
		pending: greeting,
		atStart: true,
	}
}

func (t *tapConn) Read(p []byte) (int, error) {
	for len(t.pending) == 0 {
		if t.readErr != nil {
			return 0, t.readErr
		}
		if t.literal > 0 {
			n := int64(len(p))
			if n > t.literal {
				n = t.literal
			}
			m, err := t.br.Read(p[:n])
			t.literal -= int64(m)
			if err != nil {
				t.fail(err)
			}
			return m, err
		}
		seg, err := t.br.ReadBytes('\n')
		if err != nil {
			t.fail(err)
			t.readErr = err
			t.pending = seg
			break
		}
		start := t.atStart
		size, hasLit := literalSize(seg)
		if hasLit {
			t.literal = size
			t.atStart = false
		} else {
			t.atStart = true
		}
		if start && !hasLit && t.filter(seg) {
			continue
		}
		t.pending = seg
	}
	n := copy(p, t.pending)
	t.pending = t.pending[n:]
	return n, nil
}

// literalSize reports whether seg ends with a literal marker ({n}, {n+} or
// ~{n}) and its size.
func literalSize(seg []byte) (int64, bool) {
	s := strings.TrimRight(string(seg), "\r\n")
	if !strings.HasSuffix(s, "}") {
		return 0, false
	}
	open := strings.LastIndexByte(s, '{')
	if open < 0 {
		return 0, false
	}
	num := strings.TrimSuffix(s[open+1:len(s)-1], "+")
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

var (
	reUID      = regexp.MustCompile(`(?i)\bUID (\d+)`)
	reGmThread = regexp.MustCompile(`(?i)\bX-GM-THRID (\d+)`)
	reGmMsg    = regexp.MustCompile(`(?i)\bX-GM-MSGID (\d+)`)
	reRespCode = regexp.MustCompile(`^\[([A-Za-z0-9-]+)[^\]]*\]\s*`)
)

// filter reports whether seg is a reply to the Gmail fetch in flight, and
// records it if so.
func (t *tapConn) filter(seg []byte) bool {
	t.mu.Lock()
	c := t.capture
	t.mu.Unlock()
	if c == nil {
		return false
	}
	line := strings.TrimRight(string(seg), "\r\n")
	if rest, ok := strings.CutPrefix(line, c.tag+" "); ok {
		status, text, _ := strings.Cut(rest, " ")
		var err error
		switch strings.ToUpper(status) {
		case "OK":
		case "NO", "BAD":
			ie := &imap.Error{Type: imap.StatusResponseType(strings.ToUpper(status)), Text: text}
			if m := reRespCode.FindStringSubmatch(text); m != nil {
				ie.Code = imap.ResponseCode(strings.ToUpper(m[1]))
				ie.Text = text[len(m[0]):]
			}
			err = ie
		default:
			err = fmt.Errorf("imapsrc: unexpected reply to Gmail fetch: %q", line)
		}
		t.finish(c, err)
		return true
	}
	upper := strings.ToUpper(line)
	if strings.HasPrefix(line, "* ") && strings.Contains(upper, " FETCH (") && strings.Contains(upper, "X-GM-") {
		m := reUID.FindStringSubmatch(line)
		if m == nil {
			return true
		}
		uid, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil {
			return true
		}
		var ids gmailIDs
		if m := reGmThread.FindStringSubmatch(line); m != nil {
			ids.thread, _ = strconv.ParseUint(m[1], 10, 64)
		}
		if m := reGmMsg.FindStringSubmatch(line); m != nil {
			ids.msg, _ = strconv.ParseUint(m[1], 10, 64)
		}
		c.ids[imap.UID(uid)] = ids
		return true
	}
	return false
}

func (t *tapConn) finish(c *gmCapture, err error) {
	t.mu.Lock()
	own := t.capture == c
	if own {
		t.capture = nil
	}
	t.mu.Unlock()
	if own {
		c.done <- err
	}
}

// fail ends any Gmail fetch in flight with err and marks the connection dead.
func (t *tapConn) fail(err error) {
	t.mu.Lock()
	c := t.capture
	t.capture = nil
	if t.dead == nil {
		t.dead = err
	}
	t.mu.Unlock()
	if c != nil {
		c.done <- err
	}
}

var gmTagSeq struct {
	sync.Mutex
	n int
}

// gmailFetch sends UID FETCH uids (X-GM-THRID X-GM-MSGID) and returns the IDs
// by UID. The caller must hold the Client's lock (so no go-imap command is in
// flight) and have a mailbox selected.
func (t *tapConn) gmailFetch(ctx context.Context, uids imap.UIDSet) (map[imap.UID]gmailIDs, error) {
	gmTagSeq.Lock()
	gmTagSeq.n++
	tag := fmt.Sprintf("MBGM%d", gmTagSeq.n)
	gmTagSeq.Unlock()

	c := &gmCapture{tag: tag, ids: make(map[imap.UID]gmailIDs), done: make(chan error, 1)}
	t.mu.Lock()
	if t.dead != nil {
		err := t.dead
		t.mu.Unlock()
		return nil, err
	}
	if t.capture != nil {
		t.mu.Unlock()
		return nil, errors.New("imapsrc: Gmail fetch already in flight")
	}
	t.capture = c
	t.mu.Unlock()

	cmd := tag + " UID FETCH " + uids.String() + " (X-GM-THRID X-GM-MSGID)\r\n"
	if _, err := t.Conn.Write([]byte(cmd)); err != nil {
		t.fail(err)
		return nil, err
	}
	select {
	case err := <-c.done:
		if err != nil {
			return nil, err
		}
		return c.ids, nil
	case <-ctx.Done():
		// The Client closes the connection on cancel, which ends the read.
		t.mu.Lock()
		if t.capture == c {
			t.capture = nil
		}
		t.mu.Unlock()
		return nil, ctx.Err()
	}
}
