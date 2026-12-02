package model

import (
	"sort"
	"strings"
	"time"
)

// Status is a thread's reply state for one group.
type Status string

const (
	StatusNeedsReply    Status = "needs_reply"
	StatusWaitingOnThem Status = "waiting_on_them"
	StatusDone          Status = "done"
	// StatusDismissed is applied by callers when a thread is marked
	// "no reply needed". Classify never returns it.
	StatusDismissed Status = "dismissed"
)

// Gmail system labels the classifier looks at.
const (
	LabelSent  = "SENT"
	LabelDraft = "DRAFT"
)

// Msg is the subset of a stored message the classifier needs. Sync maps
// stored rows onto it. Address fields hold header values; each element
// may be a bare address or `"Name" <addr>`.
type Msg struct {
	ID              string
	From            string
	To              []string
	Cc              []string
	Labels          []string
	Date            time.Time
	ListUnsubscribe string // List-Unsubscribe header, empty when absent
	AutoSubmitted   string // Auto-Submitted header, empty when absent
}

// HasLabel reports whether the message carries the Gmail label.
func (m Msg) HasLabel(label string) bool {
	for _, l := range m.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// FromMe reports whether the message was sent by the account owner. Any
// message with the SENT label counts, which covers send-as aliases.
func (m Msg) FromMe() bool { return m.HasLabel(LabelSent) }

// Recipients returns To followed by Cc.
func (m Msg) Recipients() []string {
	return append(append([]string{}, m.To...), m.Cc...)
}

// IsAutomated reports whether the message looks machine-sent: a
// noreply/no-reply/donotreply local part, a List-Unsubscribe header, or an
// Auto-Submitted header with any value other than "no".
func (m Msg) IsAutomated() bool {
	if strings.TrimSpace(m.ListUnsubscribe) != "" {
		return true
	}
	if as := strings.ToLower(strings.TrimSpace(m.AutoSubmitted)); as != "" {
		// The header may carry parameters, e.g. "auto-replied; owner=x".
		if v, _, _ := strings.Cut(as, ";"); strings.TrimSpace(v) != "no" {
			return true
		}
	}
	local := localPart(NormalizeAddress(m.From))
	local, _, _ = strings.Cut(local, "+")
	local = strings.NewReplacer("-", "", "_", "", ".", "").Replace(local)
	return strings.Contains(local, "noreply") || strings.Contains(local, "donotreply")
}

// Identity is the account owner: every address mail to them may arrive at,
// including send-as aliases.
type Identity struct {
	Addresses []string
}

// Is reports whether addr is one of the owner's addresses.
func (id Identity) Is(addr string) bool {
	a := NormalizeAddress(addr)
	if a == "" {
		return false
	}
	for _, e := range id.Addresses {
		if a == NormalizeAddress(e) {
			return true
		}
	}
	return false
}

// IsAny reports whether any of addrs is one of the owner's addresses.
func (id Identity) IsAny(addrs []string) bool {
	for _, a := range addrs {
		if id.Is(a) {
			return true
		}
	}
	return false
}

// Result is a thread's raw status for one group.
type Result struct {
	Status Status
	// AwaitingSince is the arrival time of the message awaiting a reply:
	// the member's message for needs_reply (deadlines count from it), or
	// your message for waiting_on_them. Zero for done.
	AwaitingSince time.Time
	// AwaitingID is the ID of that message. Empty for done.
	AwaitingID string
}

// Classify computes a thread's status for group g from its messages, per
// docs/design.md "Thread status". Messages may be in any order; they are
// sorted by Date (stable, so equal dates keep their input order). Drafts
// are ignored. Dismissal is the caller's concern: Classify returns the raw
// status, never StatusDismissed.
func Classify(thread []Msg, g Group, me Identity) Result {
	msgs := make([]Msg, 0, len(thread))
	for _, m := range thread {
		if !m.HasLabel(LabelDraft) {
			msgs = append(msgs, m)
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].Date.Before(msgs[j].Date) })

	lastMember, lastMine := -1, -1
	for i, m := range msgs {
		switch {
		case m.FromMe():
			lastMine = i
		case g.Match(m.From):
			lastMember = i
		}
	}

	// needs_reply: the latest member message is newer than my latest reply,
	// is addressed to me in To or Cc, is not automated, and nobody replied
	// after it. Since it is the latest member message and newer than mine,
	// any later message is someone else's reply.
	if lastMember > lastMine {
		m := msgs[lastMember]
		if lastMember == len(msgs)-1 && me.IsAny(m.Recipients()) && !m.IsAutomated() {
			return Result{Status: StatusNeedsReply, AwaitingSince: m.Date, AwaitingID: m.ID}
		}
		return Result{Status: StatusDone}
	}

	// waiting_on_them: my latest message is newer than the last member
	// message (so no member has answered it) and went to a member.
	if lastMine > lastMember {
		m := msgs[lastMine]
		if g.MatchAny(m.Recipients()) {
			return Result{Status: StatusWaitingOnThem, AwaitingSince: m.Date, AwaitingID: m.ID}
		}
	}
	return Result{Status: StatusDone}
}
