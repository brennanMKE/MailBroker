package imapsrc

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
)

// Message is one message fetched by UID.
type Message struct {
	UID          uint32
	InternalDate time.Time // when the server received it
	Size         int64     // RFC822.SIZE
	Flags        []string  // e.g. \Seen, \Answered; read, never changed
	Envelope     Envelope
	Structure    *Part  // the BODYSTRUCTURE tree; nil if the server sent none
	Raw          []byte // the whole message (BODY.PEEK[])

	// Gmail's IDs (X-GM-THRID, X-GM-MSGID), when the server advertises
	// X-GM-EXT-1; zero otherwise. Nothing here depends on them.
	GmailThreadID  uint64
	GmailMessageID uint64
}

// Envelope is the parsed header summary the server sends.
type Envelope struct {
	Date      time.Time
	Subject   string
	From      []Address
	Sender    []Address
	ReplyTo   []Address
	To        []Address
	Cc        []Address
	Bcc       []Address
	InReplyTo []string // message IDs, without angle brackets
	MessageID string   // without angle brackets
}

// Address is one mailbox in an envelope.
type Address struct {
	Name  string
	Email string // "local@host"; empty for group syntax markers
}

// Part is one node of a message's MIME structure.
type Part struct {
	MIMEType    string // lower case, e.g. "text/plain", "multipart/mixed"
	Disposition string // lower case, e.g. "attachment", "inline"; may be empty
	Filename    string
	Size        uint32 // encoded size in bytes; 0 for multipart
	Children    []*Part
}

// fetchBatch caps the UIDs in one UID FETCH.
const fetchBatch = 50

// rawSection is BODY.PEEK[]: the whole message, without setting \Seen.
var rawSection = &imap.FetchItemBodySection{Peek: true}

// Fetch returns the messages with the given UIDs from the examined
// mailbox, in UID order. UIDs that no longer exist are skipped. It fetches
// with BODY.PEEK[], so flags never change.
func (c *Client) Fetch(ctx context.Context, uids []uint32) ([]Message, error) {
	sorted := append([]uint32(nil), uids...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })
	var out []Message
	for i := 0; i < len(sorted); i += fetchBatch {
		end := min(i+fetchBatch, len(sorted))
		batch, err := c.fetchBatch(ctx, sorted[i:end])
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)
	}
	return out, nil
}

func (c *Client) fetchBatch(ctx context.Context, uids []uint32) ([]Message, error) {
	set := imap.UIDSet{}
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
	opts := &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		RFC822Size:    true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{rawSection},
	}
	var out []Message
	err := c.do(ctx, func() error {
		if c.selected == "" {
			return errNotExamined
		}
		bufs, err := c.ic.Fetch(set, opts).Collect()
		if err != nil {
			return err
		}
		for _, b := range bufs {
			out = append(out, toMessage(b.UID, b.InternalDate, b.RFC822Size, b.Flags, b.Envelope, b.BodyStructure, b.FindBodySection(rawSection)))
		}
		if !c.gmail || len(out) == 0 {
			return nil
		}
		ids, err := c.tap.gmailFetch(ctx, set)
		if err != nil {
			return err
		}
		for i := range out {
			if id, ok := ids[imap.UID(out[i].UID)]; ok {
				out[i].GmailThreadID = id.thread
				out[i].GmailMessageID = id.msg
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(a, b int) bool { return out[a].UID < out[b].UID })
	return out, nil
}

func toMessage(uid imap.UID, date time.Time, size int64, flags []imap.Flag, env *imap.Envelope, bs imap.BodyStructure, raw []byte) Message {
	m := Message{
		UID:          uint32(uid),
		InternalDate: date,
		Size:         size,
		Raw:          raw,
		Structure:    toPart(bs),
	}
	for _, f := range flags {
		m.Flags = append(m.Flags, string(f))
	}
	if env != nil {
		m.Envelope = Envelope{
			Date:      env.Date,
			Subject:   env.Subject,
			From:      toAddrs(env.From),
			Sender:    toAddrs(env.Sender),
			ReplyTo:   toAddrs(env.ReplyTo),
			To:        toAddrs(env.To),
			Cc:        toAddrs(env.Cc),
			Bcc:       toAddrs(env.Bcc),
			InReplyTo: env.InReplyTo,
			MessageID: env.MessageID,
		}
	}
	return m
}

func toAddrs(in []imap.Address) []Address {
	var out []Address
	for i := range in {
		out = append(out, Address{Name: in[i].Name, Email: in[i].Addr()})
	}
	return out
}

func toPart(bs imap.BodyStructure) *Part {
	switch bs := bs.(type) {
	case *imap.BodyStructureSinglePart:
		p := &Part{MIMEType: bs.MediaType(), Filename: bs.Filename(), Size: bs.Size}
		if d := bs.Disposition(); d != nil {
			p.Disposition = strings.ToLower(d.Value)
		}
		return p
	case *imap.BodyStructureMultiPart:
		p := &Part{MIMEType: bs.MediaType()}
		if d := bs.Disposition(); d != nil {
			p.Disposition = strings.ToLower(d.Value)
		}
		for _, ch := range bs.Children {
			if cp := toPart(ch); cp != nil {
				p.Children = append(p.Children, cp)
			}
		}
		return p
	}
	return nil
}
