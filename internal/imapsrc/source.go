package imapsrc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"

	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/mimetext"
	"github.com/brennanMKE/mailbroker/internal/model"
)

// Source reads one IMAP account as a mailsrc.Source (issue 0033). It uses
// only the Client's read-only methods, so everything in the package doc
// about read-only access holds for it too.
//
// Mailboxes: the \All mailbox (Gmail's All Mail) when the server has one,
// else the inbox, plus the Sent mailbox. A message is FromMe when it is in
// Sent, and a draft when it has \Draft.
//
// IDs: a message's ID is "mid:" plus its Message-ID (normalized), so the
// same message in All Mail and Sent, or seen again after UIDVALIDITY
// changed, is one message. A message without a Message-ID gets
// "uid:<mailbox>/<uidvalidity>/<uid>". Thread IDs come from Gmail's
// X-GM-THRID when the server offers it ("native:<id>"), else from
// model.AssignThreads over the new mail and the account's stored messages
// (SourceConfig.Known): a thread keeps the ID it was stored under, and when
// a new message links two stored threads, TakeMerges reports the merge.
//
// The cursor is an opaque string holding each mailbox's UIDVALIDITY,
// UIDNEXT, HIGHESTMODSEQ, message count and when its stored mail was last
// checked. Changes reports the mail at or above the stored UIDNEXT as
// Added. A changed UIDVALIDITY, or a different set of mailboxes, returns
// mailsrc.ErrCursorExpired, so sync backfills again.
//
// Changes also follows the stored mail (issue 0042). Every fetched message
// carries its Locations (mailbox, UIDVALIDITY, UID), which sync stores and
// hands back through SourceConfig.Known. With CONDSTORE, a mailbox whose
// HIGHESTMODSEQ grew gets UID FETCH <stored UIDs> (UID FLAGS)
// (CHANGEDSINCE <old modseq>). A mailbox whose message count is lower than
// the new mail explains (something was expunged), or that wasn't checked
// for RecheckEvery, gets the same fetch without CHANGEDSINCE: a stored UID
// missing from the reply was expunged. (go-imap v2 can't parse QRESYNC's
// VANISHED, so that is not used.) A message whose flags or copies changed
// is reported in Changed; one with no copy left in any mailbox read is
// reported in Deleted. A copy deleted from Sent while the message is still
// in All Mail only changes its Locations.
//
// Each Profile, Search and Changes call connects, works and logs out, so
// no connection outlives a sync pass. Throttling and dropped connections
// are retried with backoff; a refused login wraps mailsrc.ErrReauth.
// Search and Changes keep the messages they fetched (parsed, without the
// raw bytes) for the Thread and Message calls that follow in the same pass.
// A Source is meant for one sync pass: make a new one for the next.
type Source struct {
	cfg     SourceConfig
	dial    func(context.Context, Config) (*Client, error)
	backoff []time.Duration

	now func() time.Time

	mu      sync.Mutex
	msgs    map[string]*mailsrc.Message // fetched this pass, by message ID
	partial map[string]bool             // msgs only known by their flags (Changed)
	native  map[string]string           // message ID -> X-GM-THRID
	merges  []mailsrc.ThreadMerge
}

// SourceConfig configures a Source.
type SourceConfig struct {
	// IMAP is how to connect and log in.
	IMAP Config
	// Address is the account's primary address, reported by Profile.
	// Empty means IMAP.Username.
	Address string
	// Aliases are the owner's other addresses (stored, since IMAP can't
	// list them). Threading ignores the owner's addresses when it looks for
	// a participant two threads share.
	Aliases []string
	// Known returns the account's stored messages, so new mail joins the
	// threads they are stored under, and flag changes and expunges can be
	// mapped back to them. Nil means none are stored.
	Known func(ctx context.Context) ([]KnownMessage, error)
	// RecheckEvery is how often Changes fetches the flags of every stored
	// copy in a mailbox even when nothing hints at a change. It is the only
	// way to see flag changes on a server without CONDSTORE. 0 means 30
	// minutes; a negative value means every call.
	RecheckEvery time.Duration
}

// KnownMessage is a stored message as threading needs it.
type KnownMessage struct {
	ID       string // the message's source ID
	ThreadID string // the source ID of the thread it is stored under
	// Raw header values.
	MessageID, InReplyTo, References string
	Subject                          string
	From, To, Cc                     string
	Date                             time.Time
	// The stored flags and copies (issue 0042).
	FromMe, Draft bool
	Labels        []string
	Locations     []mailsrc.Location
}

// defaultRecheck is SourceConfig.RecheckEvery's default.
const defaultRecheck = 30 * time.Minute

// defaultBackoff is the wait before each retry of a throttled or dropped
// connection.
var defaultBackoff = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// NewSource returns a Source for one account.
func NewSource(cfg SourceConfig) *Source {
	return &Source{
		cfg:     cfg,
		dial:    Dial,
		backoff: defaultBackoff,
		now:     time.Now,
		msgs:    map[string]*mailsrc.Message{},
		partial: map[string]bool{},
		native:  map[string]string{},
	}
}

var (
	_ mailsrc.Source       = (*Source)(nil)
	_ mailsrc.ThreadMerger = (*Source)(nil)
)

// box is a mailbox a sync reads.
type box struct {
	name string
	sent bool
}

// readBoxes is \All (or the inbox when there is none) and Sent.
func readBoxes(m Mailboxes) []box {
	first := m.Inbox
	if m.All != "" {
		first = m.All
	}
	out := []box{{name: first}}
	if m.Sent != "" && m.Sent != first {
		out = append(out, box{name: m.Sent, sent: true})
	}
	return out
}

// Profile returns the account address and a cursor for the mailboxes'
// current state.
func (s *Source) Profile(ctx context.Context) (mailsrc.Profile, error) {
	var cur cursor
	err := s.withClient(ctx, func(c *Client) error {
		boxes, err := c.Mailboxes(ctx)
		if err != nil {
			return err
		}
		cur = cursor{V: cursorVersion}
		for _, b := range readBoxes(boxes) {
			st, err := c.Examine(ctx, b.name)
			if err != nil {
				return err
			}
			cur.Boxes = append(cur.Boxes, cursorBox{Name: b.name, UIDValidity: st.UIDValidity,
				UIDNext: st.UIDNext, HighestModSeq: st.HighestModSeq, Messages: st.Messages, Checked: s.now().Unix()})
		}
		return nil
	})
	if err != nil {
		return mailsrc.Profile{}, err
	}
	addr := s.cfg.Address
	if addr == "" {
		addr = s.cfg.IMAP.Username
	}
	return mailsrc.Profile{Address: addr, Cursor: cur.encode()}, nil
}

// Aliases returns mailsrc.ErrUnsupported: IMAP has no list of send-as
// addresses, so sync keeps the stored aliases.
func (s *Source) Aliases(context.Context) ([]string, error) {
	return nil, fmt.Errorf("%w: IMAP can't list send-as addresses", mailsrc.ErrUnsupported)
}

// Search runs UID SEARCH for the members since q.Since in each mailbox,
// fetches the hits and returns those dated on or after q.Since. IMAP's
// SINCE is date-only in the server's time zone, so it searches from the day
// before and checks the arrival time here; FROM, TO and CC match
// substrings, and sync decides membership locally.
func (s *Source) Search(ctx context.Context, q mailsrc.Query) ([]mailsrc.Ref, error) {
	if q.Empty() {
		return nil, nil
	}
	var members []Member
	for _, a := range q.Addresses {
		members = append(members, Member{Address: a})
	}
	for _, d := range q.Domains {
		members = append(members, Member{Domain: d})
	}
	iq := Query{Members: members}
	if !q.Since.IsZero() {
		iq.Since = q.Since.AddDate(0, 0, -1)
	}
	var found []fetched
	err := s.withClient(ctx, func(c *Client) error {
		found = nil
		boxes, err := c.Mailboxes(ctx)
		if err != nil {
			return err
		}
		for _, b := range readBoxes(boxes) {
			st, err := c.Examine(ctx, b.name)
			if err != nil {
				return err
			}
			uids, err := c.Search(ctx, iq)
			if err != nil {
				return err
			}
			msgs, err := s.fetch(ctx, c, b, st.UIDValidity, uids)
			if err != nil {
				return err
			}
			found = append(found, msgs...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	known, err := s.known(ctx)
	if err != nil {
		return nil, err
	}
	ids := s.add(found)
	s.keepLocations(known, nil)
	s.assign(known)
	s.mu.Lock()
	defer s.mu.Unlock()
	var refs []mailsrc.Ref
	for _, id := range ids {
		m := s.msgs[id]
		if !q.Since.IsZero() && m.Date.Before(q.Since) {
			continue // kept for Thread as context, but not a hit
		}
		refs = append(refs, mailsrc.Ref{ID: id, ThreadID: m.ThreadID})
	}
	return refs, nil
}

// Thread returns the messages of a thread fetched by this Source's Search
// or Changes calls, oldest first, without Text or Attachments, plus the
// stored messages Changes reported as Changed (with their stored headers
// and new flags). Other stored messages are not included.
func (s *Source) Thread(_ context.Context, threadID string) ([]mailsrc.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []mailsrc.Message
	for _, m := range s.msgs {
		if m.ThreadID != threadID {
			continue
		}
		c := *m
		c.Text, c.Attachments = "", nil
		c.Labels = slices.Clone(m.Labels)
		c.Locations = slices.Clone(m.Locations)
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: thread %s was not fetched in this pass", mailsrc.ErrNotFound, threadID)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Date.Equal(out[j].Date) {
			return out[i].Date.Before(out[j].Date)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Message returns a message fetched by this Source's Search or Changes
// calls.
func (s *Source) Message(_ context.Context, id string) (mailsrc.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.msgs[id]
	if !ok || s.partial[id] {
		return mailsrc.Message{}, fmt.Errorf("%w: message %s was not fetched in this pass", mailsrc.ErrNotFound, id)
	}
	c := *m
	c.Labels = slices.Clone(m.Labels)
	c.Attachments = slices.Clone(m.Attachments)
	c.Locations = slices.Clone(m.Locations)
	return c, nil
}

// errBoxesChanged means the mailboxes to read are not the ones the cursor
// describes (e.g. Sent was renamed), so it can't be used.
var errBoxesChanged = errors.New("imapsrc: the mailboxes changed since the cursor was made")

// Changes fetches the mail that arrived in each mailbox since the cursor:
// every UID at or above the stored UIDNEXT, group mail or not, like the
// Gmail history. It also reports the stored messages whose flags or copies
// changed (Changed) and those gone from every mailbox read (Deleted); see
// the Source doc. It returns mailsrc.ErrCursorExpired when a mailbox's
// UIDVALIDITY changed or the set of mailboxes did.
func (s *Source) Changes(ctx context.Context, cursorStr string) (mailsrc.Changes, error) {
	cur, err := decodeCursor(cursorStr)
	if err != nil {
		return mailsrc.Changes{}, fmt.Errorf("%w: %v", mailsrc.ErrCursorExpired, err)
	}
	known, err := s.known(ctx)
	if err != nil {
		return mailsrc.Changes{}, err
	}
	// The stored copies in each mailbox, by UID.
	storedIn := map[string]map[uint32]bool{}
	for _, k := range known {
		for _, l := range k.Locations {
			if storedIn[l.Mailbox] == nil {
				storedIn[l.Mailbox] = map[uint32]bool{}
			}
			storedIn[l.Mailbox][l.UID] = true
		}
	}
	now := s.now()
	recheck := s.cfg.RecheckEvery
	if recheck == 0 {
		recheck = defaultRecheck
	}

	var found []fetched
	var next cursor
	var copies copyState
	err = s.withClient(ctx, func(c *Client) error {
		found, next, copies = nil, cursor{V: cursorVersion}, newCopyState()
		boxes, err := c.Mailboxes(ctx)
		if err != nil {
			return err
		}
		rb := readBoxes(boxes)
		if len(rb) != len(cur.Boxes) {
			return errBoxesChanged
		}
		for i, b := range rb {
			prev := cur.Boxes[i]
			if prev.Name != b.name {
				return errBoxesChanged
			}
			st, err := c.Examine(ctx, b.name)
			if err != nil {
				return err
			}
			if st.UIDValidity != prev.UIDValidity {
				return fmt.Errorf("%w: UIDVALIDITY of %s changed from %d to %d",
					mailsrc.ErrCursorExpired, b.name, prev.UIDValidity, st.UIDValidity)
			}
			copies.validity[b.name] = st.UIDValidity
			copies.sent[b.name] = b.sent
			nb := cursorBox{Name: b.name, UIDValidity: st.UIDValidity,
				UIDNext: max(st.UIDNext, prev.UIDNext), HighestModSeq: st.HighestModSeq,
				Messages: st.Messages, Checked: prev.Checked}
			var uids []uint32
			if st.UIDNext == 0 || st.UIDNext > prev.UIDNext {
				if uids, err = c.uidsFrom(ctx, prev.UIDNext); err != nil {
					return err
				}
				for _, u := range uids {
					nb.UIDNext = max(nb.UIDNext, u+1)
				}
				msgs, err := s.fetch(ctx, c, b, st.UIDValidity, uids)
				if err != nil {
					return err
				}
				found = append(found, msgs...)
			}

			// The stored copies: flag changes and expunges (issue 0042).
			var stored []uint32
			for u := range storedIn[b.name] {
				if u < prev.UIDNext {
					stored = append(stored, u)
				}
			}
			if len(stored) > 0 {
				condstore := prev.HighestModSeq > 0 && st.HighestModSeq > 0
				expunged := uint64(st.Messages) != uint64(prev.Messages)+uint64(len(uids))
				due := recheck < 0 || now.Sub(time.Unix(prev.Checked, 0)) >= recheck
				switch {
				case expunged || due || (condstore && st.HighestModSeq < prev.HighestModSeq):
					flags, err := c.flagsOf(ctx, stored, 0)
					if err != nil {
						return err
					}
					copies.record(b.name, st.UIDValidity, stored, flags, true)
					nb.Checked = now.Unix()
				case condstore && st.HighestModSeq > prev.HighestModSeq:
					flags, err := c.flagsOf(ctx, stored, prev.HighestModSeq)
					if err != nil {
						return err
					}
					copies.record(b.name, st.UIDValidity, stored, flags, false)
				}
			}
			next.Boxes = append(next.Boxes, nb)
		}

		// A changed message's other copies weren't necessarily fetched
		// (CHANGEDSINCE reports only the copies that changed, and a count
		// check covers one mailbox): fetch their flags too, so the
		// message's flags and copies are complete.
		need := copies.missing(known)
		for _, b := range rb {
			uids := need[b.name]
			if len(uids) == 0 {
				continue
			}
			st, err := c.Examine(ctx, b.name)
			if err != nil {
				return err
			}
			if st.UIDValidity != copies.validity[b.name] {
				return fmt.Errorf("%w: UIDVALIDITY of %s changed during the pass", mailsrc.ErrCursorExpired, b.name)
			}
			flags, err := c.flagsOf(ctx, uids, 0)
			if err != nil {
				return err
			}
			copies.record(b.name, st.UIDValidity, uids, flags, true)
		}
		return nil
	})
	if errors.Is(err, errBoxesChanged) {
		return mailsrc.Changes{}, fmt.Errorf("%w: %v", mailsrc.ErrCursorExpired, err)
	}
	if err != nil {
		return mailsrc.Changes{}, err
	}
	ids := s.add(found)
	s.keepLocations(known, &copies)
	changed, deleted := s.storedChanges(known, &copies)
	s.assign(known)
	return mailsrc.Changes{Added: ids, Changed: changed, Deleted: deleted, Cursor: next.encode()}, nil
}

// known returns the stored messages from SourceConfig.Known.
func (s *Source) known(ctx context.Context) ([]KnownMessage, error) {
	if s.cfg.Known == nil {
		return nil, nil
	}
	known, err := s.cfg.Known(ctx)
	if err != nil {
		return nil, fmt.Errorf("imapsrc: stored messages: %w", err)
	}
	return known, nil
}

// copyState is what one Changes call learned about the stored copies.
type copyState struct {
	validity map[string]uint32             // mailbox -> its UIDVALIDITY now
	sent     map[string]bool               // mailbox -> is Sent
	flags    map[mailsrc.Location][]string // copies seen, with their flags
	gone     map[mailsrc.Location]bool     // copies expunged
}

func newCopyState() copyState {
	return copyState{validity: map[string]uint32{}, sent: map[string]bool{},
		flags: map[mailsrc.Location][]string{}, gone: map[mailsrc.Location]bool{}}
}

// record notes the flags fetched for uids. When complete (no
// CHANGEDSINCE), a UID missing from flags was expunged.
func (cs *copyState) record(box string, validity uint32, uids []uint32, flags map[uint32][]string, complete bool) {
	for _, u := range uids {
		l := mailsrc.Location{Mailbox: box, UIDValidity: validity, UID: u}
		if f, ok := flags[u]; ok {
			cs.flags[l] = f
		} else if complete {
			cs.gone[l] = true
		}
	}
}

// current reports whether l is in a mailbox read, under its current
// UIDVALIDITY. Other stored locations are stale and ignored.
func (cs *copyState) current(l mailsrc.Location) bool {
	v, ok := cs.validity[l.Mailbox]
	return ok && v == l.UIDValidity
}

// touched reports whether anything was learned about a copy of k.
func (cs *copyState) touched(k KnownMessage) bool {
	for _, l := range k.Locations {
		if _, ok := cs.flags[l]; ok || cs.gone[l] {
			return true
		}
	}
	return false
}

// missing returns, per mailbox, the copies of touched messages whose state
// is still unknown.
func (cs *copyState) missing(known []KnownMessage) map[string][]uint32 {
	out := map[string][]uint32{}
	for _, k := range known {
		if !cs.touched(k) {
			continue
		}
		for _, l := range k.Locations {
			if _, ok := cs.flags[l]; ok || cs.gone[l] || !cs.current(l) {
				continue
			}
			out[l.Mailbox] = append(out[l.Mailbox], l.UID)
		}
	}
	return out
}

// keepLocations adds to each fetched message that is already stored its
// stored copies that are current and not known to be gone (cs may be nil),
// since a pass fetches only the copies that are new or matched a search.
func (s *Source) keepLocations(known []KnownMessage, cs *copyState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range known {
		m, ok := s.msgs[k.ID]
		if !ok || s.partial[k.ID] {
			continue
		}
		for _, l := range k.Locations {
			if cs != nil && (cs.gone[l] || !cs.current(l)) {
				continue
			}
			if !slices.Contains(m.Locations, l) {
				m.Locations = append(m.Locations, l)
			}
		}
	}
}

// storedChanges turns what Changes learned about the stored copies into
// the Changed and Deleted IDs. A message fetched in this pass is reported
// as Added instead. A message is Deleted only when every current copy of
// it is gone. Otherwise, when its flags or copies differ from the stored
// ones, it is kept for Thread (stored headers, new flags) and Changed.
func (s *Source) storedChanges(known []KnownMessage, cs *copyState) (changed, deleted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for _, k := range known {
		if seen[k.ID] || !cs.touched(k) {
			continue
		}
		seen[k.ID] = true
		if _, fetched := s.msgs[k.ID]; fetched {
			continue
		}
		var keep []mailsrc.Location
		var labels []string
		draft, fromMe, anyFlags := true, k.FromMe, false
		for _, l := range k.Locations {
			if !cs.current(l) || cs.gone[l] {
				continue
			}
			keep = append(keep, l)
			f, ok := cs.flags[l]
			if !ok {
				continue
			}
			anyFlags = true
			fromMe = fromMe || cs.sent[l.Mailbox]
			hasDraft := false
			for _, fl := range f {
				if strings.EqualFold(fl, `\Draft`) {
					hasDraft = true
				}
				if !slices.Contains(labels, fl) {
					labels = append(labels, fl)
				}
			}
			draft = draft && hasDraft
		}
		if len(keep) == 0 {
			deleted = append(deleted, k.ID)
			continue
		}
		if !anyFlags {
			labels, draft = slices.Clone(k.Labels), k.Draft
		}
		slices.Sort(labels)
		if fromMe == k.FromMe && draft == k.Draft && sameSet(labels, k.Labels) && sameSet(keep, k.Locations) {
			continue
		}
		s.msgs[k.ID] = &mailsrc.Message{
			ID: k.ID, ThreadID: k.ThreadID, Date: k.Date,
			FromMe: fromMe, Draft: draft, Labels: labels, Locations: keep,
			From: k.From, To: k.To, Cc: k.Cc, Subject: k.Subject,
			MessageID: k.MessageID, InReplyTo: k.InReplyTo, References: k.References,
		}
		s.partial[k.ID] = true
		changed = append(changed, k.ID)
	}
	return changed, deleted
}

// sameSet reports whether a and b hold the same values, ignoring order and
// repeats.
func sameSet[T comparable](a, b []T) bool {
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	for _, x := range b {
		if !slices.Contains(a, x) {
			return false
		}
	}
	return true
}

// TakeMerges returns the stored threads that new mail linked together since
// the last call (see mailsrc.ThreadMerger).
func (s *Source) TakeMerges() []mailsrc.ThreadMerge {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.merges
	s.merges = nil
	return out
}

// withClient connects, runs fn and logs out, retrying throttling and
// dropped connections with backoff. fn must start from scratch each time.
func (s *Source) withClient(ctx context.Context, fn func(*Client) error) error {
	for attempt := 0; ; attempt++ {
		c, err := s.dial(ctx, s.cfg.IMAP)
		if err == nil {
			err = fn(c)
			c.Close()
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrAuth) {
			return fmt.Errorf("%w: %w", mailsrc.ErrReauth, err)
		}
		retry := errors.Is(err, ErrThrottled) || errors.Is(err, ErrConnection)
		if !retry || ctx.Err() != nil || attempt >= len(s.backoff) {
			return err
		}
		t := time.NewTimer(s.backoff[attempt])
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// fetched is one message as read from a mailbox.
type fetched struct {
	msg    mailsrc.Message
	native string // X-GM-THRID, or empty
}

// fetch fetches uids from the examined mailbox in batches and parses them,
// so raw messages are not all held at once.
func (s *Source) fetch(ctx context.Context, c *Client, b box, validity uint32, uids []uint32) ([]fetched, error) {
	var out []fetched
	for i := 0; i < len(uids); i += fetchBatch {
		msgs, err := c.Fetch(ctx, uids[i:min(i+fetchBatch, len(uids))])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			out = append(out, toSourceMessage(m, b, validity))
		}
	}
	return out, nil
}

// add keeps fetched messages for Thread and Message and returns their IDs,
// each once, in order. The same message from two mailboxes is kept once,
// FromMe if either copy is in Sent.
func (s *Source) add(found []fetched) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	seen := map[string]bool{}
	for _, f := range found {
		id := f.msg.ID
		if old, ok := s.msgs[id]; ok && !s.partial[id] {
			old.FromMe = old.FromMe || f.msg.FromMe
			old.Draft = old.Draft && f.msg.Draft
			for _, l := range f.msg.Labels {
				if !slices.Contains(old.Labels, l) {
					old.Labels = append(old.Labels, l)
				}
			}
			for _, l := range f.msg.Locations {
				if !slices.Contains(old.Locations, l) {
					old.Locations = append(old.Locations, l)
				}
			}
		} else {
			delete(s.partial, id)
			m := f.msg
			s.msgs[id] = &m
		}
		if f.native != "" {
			s.native[id] = f.native
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// assign sets the thread ID of every fetched message. Gmail's X-GM-THRID
// wins; otherwise model.AssignThreads groups the fetched and the stored
// messages, and each group takes the ID of the stored thread in it. A group
// with stored messages from several threads takes the one with the earliest
// message (or the one named like the group) and records merges for the
// rest.
func (s *Source) assign(known []KnownMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var tms []model.ThreadMsg
	stored := map[string]bool{}
	firstDate := map[string]time.Time{} // stored thread -> its earliest message
	for _, k := range known {
		if k.ID == "" || k.ThreadID == "" || stored[k.ID] {
			continue
		}
		stored[k.ID] = true
		if d, ok := firstDate[k.ThreadID]; !ok || k.Date.Before(d) {
			firstDate[k.ThreadID] = k.Date
		}
		tm := model.ThreadMsg{Key: k.ID, MessageID: k.MessageID, InReplyTo: k.InReplyTo, References: k.References,
			Subject: k.Subject, Participants: participants(k.From, k.To, k.Cc), Date: k.Date}
		if n, ok := strings.CutPrefix(k.ThreadID, model.ThreadKeyNative); ok {
			tm.NativeThreadID = n
		}
		tms = append(tms, tm)
	}
	for id, m := range s.msgs {
		if stored[id] {
			continue
		}
		tms = append(tms, model.ThreadMsg{Key: id, MessageID: m.MessageID, InReplyTo: m.InReplyTo,
			References: m.References, NativeThreadID: s.native[id], Subject: m.Subject,
			Participants: participants(m.From, m.To, m.Cc), Date: m.Date})
	}
	me := append([]string{s.cfg.Address, s.cfg.IMAP.Username}, s.cfg.Aliases...)
	keys := model.AssignThreads(tms, model.ThreadOptions{Me: model.Identity{Addresses: me}})

	threadsOf := map[string][]string{} // group key -> stored threads in it
	for _, k := range known {
		g := keys[k.ID]
		if k.ThreadID != "" && !slices.Contains(threadsOf[g], k.ThreadID) {
			threadsOf[g] = append(threadsOf[g], k.ThreadID)
		}
	}
	groups := make([]string, 0, len(threadsOf))
	for g := range threadsOf {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	target := map[string]string{}
	for _, g := range groups {
		threads := threadsOf[g]
		into := g
		if !slices.Contains(threads, g) {
			sort.Slice(threads, func(i, j int) bool {
				di, dj := firstDate[threads[i]], firstDate[threads[j]]
				if !di.Equal(dj) {
					return di.Before(dj)
				}
				return threads[i] < threads[j]
			})
			into = threads[0]
		}
		target[g] = into
		for _, t := range threads {
			if t != into {
				s.merges = append(s.merges, mailsrc.ThreadMerge{From: t, Into: into})
			}
		}
	}
	for id, m := range s.msgs {
		g := keys[id]
		if t, ok := target[g]; ok {
			m.ThreadID = t
		} else {
			m.ThreadID = g
		}
	}
}

// participants splits address headers into addresses for threading.
func participants(headers ...string) []string {
	var out []string
	for _, h := range headers {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if list, err := mail.ParseAddressList(h); err == nil {
			for _, a := range list {
				out = append(out, a.Address)
			}
			continue
		}
		for _, p := range strings.Split(h, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// MessageSourceID is the source ID a Source gives a message with this
// Message-ID header: "mid:" plus the normalized ID. It is "" for a header
// without a message ID; such a message gets a "uid:" ID from its location.
func MessageSourceID(messageIDHeader string) string {
	if ids := model.ParseMessageIDs(messageIDHeader); len(ids) > 0 {
		return "mid:" + ids[0]
	}
	return ""
}

// GmailAPIThreadSourceID converts a thread ID from the Gmail API, which
// MailBroker used before IMAP (issue 0038), to the ID a Source gives the
// same thread on Gmail: the Gmail API's thread ID is X-GM-THRID in hex, and
// a Source uses "native:" plus X-GM-THRID in decimal. It returns "" when id
// isn't a Gmail API thread ID.
func GmailAPIThreadSourceID(id string) string {
	if id == "" || len(id) > 16 {
		return ""
	}
	n, err := strconv.ParseUint(id, 16, 64)
	if err != nil {
		return ""
	}
	return model.ThreadKeyNative + strconv.FormatUint(n, 10)
}

// toSourceMessage parses a fetched message: headers from the raw message
// (falling back to the envelope), the trimmed text and attachment metadata.
func toSourceMessage(m Message, b box, validity uint32) fetched {
	var h gomail.Header
	if ent, err := message.Read(bytes.NewReader(m.Raw)); ent != nil && (err == nil || message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)) {
		h = gomail.Header{Header: ent.Header}
	}
	get := func(k string) string { return unfold(h.Get(k)) }
	out := mailsrc.Message{
		Date:            m.InternalDate,
		FromMe:          b.sent,
		From:            addressHeader(h, "From", m.Envelope.From),
		To:              addressHeader(h, "To", m.Envelope.To),
		Cc:              addressHeader(h, "Cc", m.Envelope.Cc),
		DateHeader:      get("Date"),
		MessageID:       get("Message-Id"),
		InReplyTo:       get("In-Reply-To"),
		References:      get("References"),
		ListUnsubscribe: get("List-Unsubscribe"),
		AutoSubmitted:   get("Auto-Submitted"),
	}
	if out.Date.IsZero() {
		out.Date = m.Envelope.Date
	}
	if subj, err := h.Subject(); err == nil && subj != "" {
		out.Subject = unfold(subj)
	} else if subj := get("Subject"); subj != "" {
		out.Subject = subj
	} else {
		out.Subject = m.Envelope.Subject
	}
	if out.MessageID == "" && m.Envelope.MessageID != "" {
		out.MessageID = "<" + m.Envelope.MessageID + ">"
	}
	if out.InReplyTo == "" && len(m.Envelope.InReplyTo) > 0 {
		out.InReplyTo = "<" + strings.Join(m.Envelope.InReplyTo, "> <") + ">"
	}
	for _, f := range m.Flags {
		if strings.EqualFold(f, `\Draft`) {
			out.Draft = true
		}
		out.Labels = append(out.Labels, f)
	}
	out.Locations = []mailsrc.Location{{Mailbox: b.name, UIDValidity: validity, UID: m.UID}}
	if out.ID = MessageSourceID(out.MessageID); out.ID == "" {
		out.ID = fmt.Sprintf("uid:%s/%d/%d", b.name, validity, m.UID)
	}
	text, atts := mimetext.ExtractRaw(m.Raw)
	out.Text = text
	for _, a := range atts {
		out.Attachments = append(out.Attachments, mailsrc.Attachment{Name: a.Filename, MIMEType: a.MimeType, Size: a.Size})
	}
	f := fetched{msg: out}
	if m.GmailThreadID != 0 {
		f.native = strconv.FormatUint(m.GmailThreadID, 10)
	}
	return f
}

// addressHeader formats an address header as `"Name" <addr>, addr2`, with
// encoded names decoded, so net/mail can parse it again. It falls back to
// the decoded raw value, then to the envelope.
func addressHeader(h gomail.Header, key string, env []Address) string {
	format := func(name, addr string) string {
		if name == "" {
			return addr
		}
		name = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name)
		return `"` + name + `" <` + addr + `>`
	}
	var parts []string
	if list, err := h.AddressList(key); err == nil && len(list) > 0 {
		for _, a := range list {
			parts = append(parts, format(a.Name, a.Address))
		}
		return strings.Join(parts, ", ")
	}
	if v, err := h.Text(key); err == nil && strings.TrimSpace(v) != "" {
		return unfold(v)
	}
	for _, a := range env {
		if a.Email != "" {
			parts = append(parts, format(a.Name, a.Email))
		}
	}
	return strings.Join(parts, ", ")
}

// unfold joins a folded header value onto one line.
func unfold(v string) string {
	if !strings.ContainsAny(v, "\r\n") {
		return strings.TrimSpace(v)
	}
	return strings.Join(strings.Fields(v), " ")
}

// cursor is the decoded change cursor.
type cursor struct {
	V     int         `json:"v"`
	Boxes []cursorBox `json:"boxes"`
}

type cursorBox struct {
	Name          string `json:"name"`
	UIDValidity   uint32 `json:"uidvalidity"`
	UIDNext       uint32 `json:"uidnext"`
	HighestModSeq uint64 `json:"highestmodseq,omitempty"`
	// Messages is the mailbox's message count (EXISTS): a lower count than
	// the new mail explains means something was expunged.
	Messages uint32 `json:"messages"`
	// Checked is when (Unix seconds) the stored copies in the mailbox were
	// last compared with the server.
	Checked int64 `json:"checked,omitempty"`
}

// cursorVersion 2 added Messages and Checked (issue 0042). A version 1
// cursor is expired, so sync backfills once and stores every message's
// Locations.
const (
	cursorVersion = 2
	cursorPrefix  = "imap:"
)

func (c cursor) encode() string {
	b, _ := json.Marshal(c)
	return cursorPrefix + string(b)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	rest, ok := strings.CutPrefix(s, cursorPrefix)
	if !ok {
		return c, fmt.Errorf("imapsrc: %q is not an IMAP cursor", s)
	}
	if err := json.Unmarshal([]byte(rest), &c); err != nil {
		return c, fmt.Errorf("imapsrc: bad cursor: %w", err)
	}
	if c.V != cursorVersion || len(c.Boxes) == 0 {
		return c, fmt.Errorf("imapsrc: unsupported cursor version %d", c.V)
	}
	return c, nil
}
