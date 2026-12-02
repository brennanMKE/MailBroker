package model

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// DefaultSubjectWindow bounds the subject fallback in AssignThreads: a
// message without references joins a thread by subject only if that thread
// has a message with the same subject at most this long before it.
const DefaultSubjectWindow = 30 * 24 * time.Hour

// ThreadMsg is the subset of a message that threading needs. Address
// fields hold header values; each element may be a bare address or
// `"Name" <addr>`.
type ThreadMsg struct {
	// Key identifies the message to the caller (e.g. its store ID). It
	// must be unique within one AssignThreads call.
	Key        string
	MessageID  string // Message-ID header, empty when absent
	InReplyTo  string // In-Reply-To header, empty when absent
	References string // References header, empty when absent
	// NativeThreadID is the source's own thread ID (Gmail's X-GM-THRID or
	// API threadId). When set it decides the message's thread.
	NativeThreadID string
	Subject        string
	// Participants are the From, To and Cc addresses.
	Participants []string
	Date         time.Time
}

// ThreadOptions tunes AssignThreads. The zero value is usable.
type ThreadOptions struct {
	// SubjectWindow bounds the subject fallback. Zero means
	// DefaultSubjectWindow; negative disables the fallback.
	SubjectWindow time.Duration
	// Me lists the account owner's addresses. They are ignored when
	// looking for a participant two threads share, since the owner is on
	// nearly every message.
	Me Identity
}

// Thread key prefixes returned by AssignThreads.
const (
	ThreadKeyNative    = "native:" // + the source's native thread ID
	ThreadKeyMessageID = "msgid:"  // + the root Message-ID, normalized
	ThreadKeyMessage   = "key:"    // + ThreadMsg.Key of a message with no IDs at all
)

// AssignThreads groups messages into threads and returns each message's
// thread key, indexed by ThreadMsg.Key. It is a simplified JWZ algorithm:
//
//   - A message with a NativeThreadID belongs to that thread, whatever its
//     headers say.
//   - Otherwise, messages that share a Message-ID, or are linked through
//     In-Reply-To or References (directly or through a parent that isn't
//     in msgs), share a thread. If such a thread contains a message whose
//     Message-ID belongs to a native-threaded message, it takes that
//     native thread.
//   - A message with no In-Reply-To or References joins an earlier thread
//     by normalized subject (see NormalizeSubject) only when that thread
//     has a message with the same subject within the subject window before
//     it, and the two share a participant other than the owner.
//
// The result does not depend on the order of msgs. Header-based keys are
// "msgid:" plus the thread's root Message-ID (the first reference of its
// earliest message, or that message's own ID), so a thread keeps its key
// when its missing root arrives later. Keys can change when threads merge.
func AssignThreads(msgs []ThreadMsg, opt ThreadOptions) map[string]string {
	window := opt.SubjectWindow
	if window == 0 {
		window = DefaultSubjectWindow
	}

	sorted := append([]ThreadMsg(nil), msgs...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].Date.Equal(sorted[j].Date) {
			return sorted[i].Date.Before(sorted[j].Date)
		}
		return sorted[i].Key < sorted[j].Key
	})

	out := make(map[string]string, len(sorted))
	uf := unionFind{}
	nativeByID := map[string]string{} // normalized Message-ID -> native thread ID
	type node struct {
		m    ThreadMsg
		self string   // union-find node for the message
		refs []string // normalized In-Reply-To and References IDs
	}
	var nodes []node
	for _, m := range sorted {
		ids := ParseMessageIDs(m.MessageID)
		if m.NativeThreadID != "" {
			out[m.Key] = ThreadKeyNative + m.NativeThreadID
			// Earliest wins if the same Message-ID is in two native threads.
			if len(ids) > 0 {
				if _, ok := nativeByID[ids[0]]; !ok {
					nativeByID[ids[0]] = m.NativeThreadID
				}
			}
			continue
		}
		n := node{m: m, self: ThreadKeyMessage + m.Key}
		if len(ids) > 0 {
			n.self = ThreadKeyMessageID + ids[0]
		}
		n.refs = append(ParseMessageIDs(m.References), ParseMessageIDs(m.InReplyTo)...)
		uf.add(n.self)
		for _, r := range n.refs {
			uf.union(n.self, ThreadKeyMessageID+r)
		}
		nodes = append(nodes, n)
	}

	// Subject fallback, in date order, for messages without references.
	if window > 0 {
		participants := map[string]map[string]bool{} // component root -> addresses
		for _, n := range nodes {
			root := uf.find(n.self)
			if participants[root] == nil {
				participants[root] = map[string]bool{}
			}
			for _, p := range n.m.Participants {
				if a := NormalizeAddress(p); a != "" && !opt.Me.Is(a) {
					participants[root][a] = true
				}
			}
		}
		for i, n := range nodes {
			subj := NormalizeSubject(n.m.Subject)
			if len(n.refs) > 0 || subj == "" {
				continue
			}
			for j := i - 1; j >= 0; j-- {
				prev := nodes[j]
				if n.m.Date.Sub(prev.m.Date) > window {
					break
				}
				a, b := uf.find(n.self), uf.find(prev.self)
				if a == b || NormalizeSubject(prev.m.Subject) != subj || !overlaps(participants[a], participants[b]) {
					continue
				}
				merged := map[string]bool{}
				for p := range participants[a] {
					merged[p] = true
				}
				for p := range participants[b] {
					merged[p] = true
				}
				uf.union(a, b)
				participants[uf.find(a)] = merged
				break
			}
		}
	}

	// Native threads reached through headers, earliest native message first.
	nativeOf := map[string]string{}
	for _, m := range sorted {
		ids := ParseMessageIDs(m.MessageID)
		if m.NativeThreadID == "" || len(ids) == 0 || !uf.has(ThreadKeyMessageID+ids[0]) {
			continue
		}
		root := uf.find(ThreadKeyMessageID + ids[0])
		if _, ok := nativeOf[root]; !ok {
			nativeOf[root] = nativeByID[ids[0]]
		}
	}

	// Each component's key comes from its earliest message.
	keyOf := map[string]string{}
	for _, n := range nodes {
		root := uf.find(n.self)
		if _, ok := keyOf[root]; ok {
			continue
		}
		switch {
		case nativeOf[root] != "":
			keyOf[root] = ThreadKeyNative + nativeOf[root]
		case len(n.refs) > 0:
			keyOf[root] = ThreadKeyMessageID + firstRef(n.m)
		default:
			keyOf[root] = n.self
		}
	}
	for _, n := range nodes {
		out[n.m.Key] = keyOf[uf.find(n.self)]
	}
	return out
}

// firstRef returns the oldest ancestor a message names: the first
// References entry, or else its In-Reply-To.
func firstRef(m ThreadMsg) string {
	if r := ParseMessageIDs(m.References); len(r) > 0 {
		return r[0]
	}
	return ParseMessageIDs(m.InReplyTo)[0]
}

func overlaps(a, b map[string]bool) bool {
	if len(b) < len(a) {
		a, b = b, a
	}
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

var angleID = regexp.MustCompile(`<([^<>\s]+)>`)

// ParseMessageIDs returns the message IDs in a Message-ID, In-Reply-To or
// References header value, in order, without angle brackets, lowercased and
// deduplicated. Text outside angle brackets (such as In-Reply-To comments)
// is ignored; a value with no angle brackets at all is split on whitespace
// and commas, keeping tokens that contain '@'.
func ParseMessageIDs(s string) []string {
	var raw []string
	if ms := angleID.FindAllStringSubmatch(s, -1); len(ms) > 0 {
		for _, m := range ms {
			raw = append(raw, m[1])
		}
	} else {
		for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n' }) {
			if strings.Contains(f, "@") {
				raw = append(raw, f)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, id := range raw {
		id = strings.ToLower(strings.TrimSpace(id))
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// subjectPrefix matches one reply or forward prefix such as "Re:",
// "RE[2]:", "Fwd:", "AW:" or "Antw:", in any case.
var subjectPrefix = regexp.MustCompile(`(?i)^\s*(re|fwd?|aw|wg|sv|vs|antw|odp|rif|r|tr|ref|enc|res)\s*(\[\d+\]|\(\d+\))?\s*[:：]`)

// NormalizeSubject strips leading reply and forward prefixes (Re:, Fwd:,
// Fw:, AW:, WG:, SV: and similar, repeated), a trailing "(fwd)", collapses
// whitespace and lowercases, so a reply's subject matches its original's.
func NormalizeSubject(s string) string {
	for {
		loc := subjectPrefix.FindStringIndex(s)
		if loc == nil {
			break
		}
		s = s[loc[1]:]
	}
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	return strings.TrimSpace(strings.TrimSuffix(s, "(fwd)"))
}

// unionFind is a disjoint-set over string nodes. Unions are by insertion
// order: the root is always the node added first, which keeps results
// deterministic for a deterministic input order.
type unionFind struct {
	parent map[string]string
	order  map[string]int
}

func (u *unionFind) add(x string) {
	if u.parent == nil {
		u.parent, u.order = map[string]string{}, map[string]int{}
	}
	if _, ok := u.parent[x]; !ok {
		u.parent[x] = x
		u.order[x] = len(u.order)
	}
}

func (u *unionFind) has(x string) bool {
	_, ok := u.parent[x]
	return ok
}

func (u *unionFind) find(x string) string {
	u.add(x)
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b string) {
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	if u.order[rb] < u.order[ra] {
		ra, rb = rb, ra
	}
	u.parent[rb] = ra
}
