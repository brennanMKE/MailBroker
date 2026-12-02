package model

import (
	"math/rand"
	"reflect"
	"testing"
	"time"
)

var (
	thAlice = `"Alice" <alice@boats.com>`
	thBob   = "bob@boats.com"
	thCarol = "carol@other.example"
	thOwner = "me@example.com"
	thMe    = Identity{Addresses: []string{thOwner}}
)

func day(d int) time.Time { return t0.Add(time.Duration(d) * 24 * time.Hour) }

// sameThread fails unless every listed key got the same thread key.
func sameThread(t *testing.T, got map[string]string, keys ...string) {
	t.Helper()
	for _, k := range keys[1:] {
		if got[k] != got[keys[0]] {
			t.Errorf("%s and %s in different threads: %q vs %q", keys[0], k, got[keys[0]], got[k])
		}
	}
}

func differentThreads(t *testing.T, got map[string]string, a, b string) {
	t.Helper()
	if got[a] == got[b] {
		t.Errorf("%s and %s share thread %q; want different", a, b, got[a])
	}
}

func TestThreadReplyChain(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "1", MessageID: "<a@boats.com>", Subject: "Hull survey", Participants: []string{thAlice, thOwner}, Date: day(0)},
		{Key: "2", MessageID: "<b@example.com>", InReplyTo: "<a@boats.com>", References: "<a@boats.com>",
			Subject: "Re: Hull survey", Participants: []string{thOwner, thAlice}, Date: day(1)},
		{Key: "3", MessageID: "<c@boats.com>", InReplyTo: "<b@example.com>", References: "<a@boats.com> <b@example.com>",
			Subject: "RE: Hull survey", Participants: []string{thAlice, thOwner}, Date: day(2)},
		// Unrelated, same participants.
		{Key: "4", MessageID: "<d@boats.com>", Subject: "Sail order", Participants: []string{thAlice, thOwner}, Date: day(2)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got, "1", "2", "3")
	differentThreads(t, got, "1", "4")
	if got["1"] != "msgid:a@boats.com" {
		t.Errorf("thread key = %q; want msgid:a@boats.com", got["1"])
	}
	if len(got) != 4 {
		t.Errorf("got %d assignments; want 4", len(got))
	}
}

func TestThreadMissingParent(t *testing.T) {
	// The original (<a>) was never stored. Both replies name it, and the
	// second also names the first reply, so all share a thread whose key is
	// the missing root.
	msgs := []ThreadMsg{
		{Key: "r1", MessageID: "<b@boats.com>", InReplyTo: "<a@boats.com>", References: "<a@boats.com>",
			Subject: "Re: Mooring", Participants: []string{thBob, thOwner}, Date: day(1)},
		{Key: "r2", MessageID: "<c@other.example>", InReplyTo: "<a@boats.com>",
			Subject: "Re: Mooring", Participants: []string{thCarol, thOwner}, Date: day(2)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got, "r1", "r2")
	if got["r1"] != "msgid:a@boats.com" {
		t.Errorf("thread key = %q; want msgid:a@boats.com", got["r1"])
	}
	// When the original arrives, it joins with the same key.
	msgs = append(msgs, ThreadMsg{Key: "orig", MessageID: "<a@boats.com>", Subject: "Mooring",
		Participants: []string{thBob, thOwner}, Date: day(0)})
	got2 := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got2, "orig", "r1", "r2")
	if got2["orig"] != got["r1"] {
		t.Errorf("key changed when root arrived: %q -> %q", got["r1"], got2["orig"])
	}
}

func TestThreadSameSubjectUnrelated(t *testing.T) {
	msgs := []ThreadMsg{
		// Same subject, only the thOwner in common: not merged.
		{Key: "a", MessageID: "<1@boats.com>", Subject: "Invoice", Participants: []string{thAlice, thOwner}, Date: day(0)},
		{Key: "b", MessageID: "<2@other.example>", Subject: "Invoice", Participants: []string{thCarol, thOwner}, Date: day(1)},
		// Same subject and sender, but outside the 30-day window.
		{Key: "c", MessageID: "<3@boats.com>", Subject: "Invoice", Participants: []string{thAlice, thOwner}, Date: day(45)},
		// Same subject, sender and window, but it references its own
		// (missing) parent, so the subject fallback doesn't apply.
		{Key: "d", MessageID: "<4@boats.com>", InReplyTo: "<x@boats.com>", Subject: "Re: Invoice",
			Participants: []string{thAlice, thOwner}, Date: day(46)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	differentThreads(t, got, "a", "b")
	differentThreads(t, got, "a", "c")
	differentThreads(t, got, "c", "d")
	differentThreads(t, got, "b", "c")
}

func TestThreadSubjectFallback(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "a", MessageID: "<1@boats.com>", Subject: "Engine  parts", Participants: []string{thAlice, thOwner}, Date: day(0)},
		// A client that sends no In-Reply-To: same normalized subject,
		// shared participant (Alice), within the window.
		{Key: "b", MessageID: "<2@example.com>", Subject: "AW: Re: engine parts", Participants: []string{thOwner, thAlice, thBob}, Date: day(3)},
		// Bob was added in b, so this joins through the thread's participants.
		{Key: "c", MessageID: "<3@boats.com>", Subject: "Re[2]: Engine parts", Participants: []string{thBob, thOwner}, Date: day(20)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got, "a", "b", "c")
	if got["a"] != "msgid:1@boats.com" {
		t.Errorf("thread key = %q", got["a"])
	}
	// A negative window turns the fallback off.
	off := AssignThreads(msgs, ThreadOptions{Me: thMe, SubjectWindow: -1})
	differentThreads(t, off, "a", "b")
}

func TestThreadForwardedMessage(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "orig", MessageID: "<1@boats.com>", Subject: "Survey report", Participants: []string{thAlice, thOwner}, Date: day(0)},
		// Forward that keeps References (as Gmail and Apple Mail do).
		{Key: "fwd1", MessageID: "<2@example.com>", References: "<1@boats.com>", Subject: "Fwd: Survey report",
			Participants: []string{thOwner, thBob}, Date: day(1)},
		// Forward with no references, from Alice herself to Bob: joins by
		// subject (Fwd: stripped) through Alice.
		{Key: "fwd2", MessageID: "<3@boats.com>", Subject: "FW: Survey report", Participants: []string{thAlice, thCarol}, Date: day(2)},
		// Forward with no references and no shared participant: separate.
		{Key: "fwd3", MessageID: "<4@else.example>", Subject: "Fwd: Survey report", Participants: []string{"dan@else.example", thOwner}, Date: day(2)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got, "orig", "fwd1", "fwd2")
	differentThreads(t, got, "orig", "fwd3")
}

func TestThreadMissingMessageID(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "a", MessageID: "<1@boats.com>", Subject: "Keel", Participants: []string{thAlice, thOwner}, Date: day(0)},
		// No Message-ID, but it replies to a.
		{Key: "b", InReplyTo: "<1@boats.com>", Subject: "Re: Keel", Participants: []string{thOwner, thAlice}, Date: day(1)},
		// No IDs at all and an unrelated subject: its own thread, keyed by Key.
		{Key: "c", Subject: "Hello", Participants: []string{thCarol, thOwner}, Date: day(1)},
		// No IDs at all, and another one also without: never merged by ID.
		{Key: "d", Subject: "Hello", Participants: []string{"dan@else.example", thOwner}, Date: day(2)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, got, "a", "b")
	if got["c"] != "key:c" || got["d"] != "key:d" {
		t.Errorf("c, d = %q, %q; want key:c, key:d", got["c"], got["d"])
	}
}

func TestThreadOutOfOrder(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "1", MessageID: "<a@boats.com>", Subject: "Rigging", Participants: []string{thAlice, thOwner}, Date: day(0)},
		{Key: "2", MessageID: "<b@example.com>", InReplyTo: "<a@boats.com>", Subject: "Re: Rigging", Participants: []string{thOwner, thAlice}, Date: day(1)},
		{Key: "3", MessageID: "<c@boats.com>", References: "<a@boats.com> <b@example.com>", Subject: "Re: Rigging", Participants: []string{thAlice, thOwner}, Date: day(2)},
		{Key: "4", MessageID: "<d@boats.com>", Subject: "Rigging quote", Participants: []string{thBob, thOwner}, Date: day(2)},
		{Key: "5", MessageID: "<e@boats.com>", Subject: "Re: Rigging quote", Participants: []string{thBob, thOwner}, Date: day(3)},
		{Key: "6", MessageID: "<f@other.example>", Subject: "Unrelated", Participants: []string{thCarol}, Date: day(3)},
	}
	want := AssignThreads(msgs, ThreadOptions{Me: thMe})
	sameThread(t, want, "1", "2", "3")
	sameThread(t, want, "4", "5")
	differentThreads(t, want, "1", "4")
	differentThreads(t, want, "1", "6")

	// The newest reply arriving first (alone) already gets the final key.
	alone := AssignThreads(msgs[2:3], ThreadOptions{Me: thMe})
	if alone["3"] != want["3"] {
		t.Errorf("reply alone keyed %q; want %q", alone["3"], want["3"])
	}

	r := rand.New(rand.NewSource(1))
	for i := 0; i < 50; i++ {
		shuffled := append([]ThreadMsg(nil), msgs...)
		r.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
		if got := AssignThreads(shuffled, ThreadOptions{Me: thMe}); !reflect.DeepEqual(got, want) {
			t.Fatalf("order %d: got %v; want %v", i, got, want)
		}
	}
}

func TestThreadNativeIDWins(t *testing.T) {
	msgs := []ThreadMsg{
		{Key: "1", MessageID: "<a@boats.com>", NativeThreadID: "T1", Subject: "Anchor", Participants: []string{thAlice, thOwner}, Date: day(0)},
		// Headers say it replies to 1, but Gmail split it into its own thread.
		{Key: "2", MessageID: "<b@example.com>", InReplyTo: "<a@boats.com>", NativeThreadID: "T2",
			Subject: "Different topic", Participants: []string{thOwner, thAlice}, Date: day(1)},
		// Same subject and participants as 1, but a different native thread.
		{Key: "3", MessageID: "<c@boats.com>", NativeThreadID: "T3", Subject: "Anchor", Participants: []string{thAlice, thOwner}, Date: day(1)},
		// No native ID, replies to 1: takes 1's native thread.
		{Key: "4", MessageID: "<d@boats.com>", InReplyTo: "<a@boats.com>", Subject: "Re: Anchor", Participants: []string{thBob}, Date: day(2)},
	}
	got := AssignThreads(msgs, ThreadOptions{Me: thMe})
	want := map[string]string{"1": "native:T1", "2": "native:T2", "3": "native:T3", "4": "native:T1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v; want %v", got, want)
	}
}

func TestNormalizeSubject(t *testing.T) {
	cases := map[string]string{
		"Hull survey":                 "hull survey",
		"Re: Hull survey":             "hull survey",
		"RE: re: Fwd:  Hull   survey": "hull survey",
		"AW: WG: Hull survey":         "hull survey",
		"Re[3]: Hull survey":          "hull survey",
		"Re (2): Hull survey":         "hull survey",
		"SV: Hull survey (fwd)":       "hull survey",
		"Fw : Hull survey":            "hull survey",
		"Reply needed":                "reply needed",
		"Re:":                         "",
		"":                            "",
	}
	for in, want := range cases {
		if got := NormalizeSubject(in); got != want {
			t.Errorf("NormalizeSubject(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestParseMessageIDs(t *testing.T) {
	cases := map[string][]string{
		"<A@Boats.com>":                                {"a@boats.com"},
		" <a@b>\r\n\t<c@d> <a@b>":                      {"a@b", "c@d"},
		`<a@b> (Alice's message of "Mon, 2 Nov 2026")`: {"a@b"},
		"a@b c@d":   {"a@b", "c@d"},
		"not an id": nil,
		"":          nil,
	}
	for in, want := range cases {
		if got := ParseMessageIDs(in); !reflect.DeepEqual(got, want) {
			t.Errorf("ParseMessageIDs(%q) = %v; want %v", in, got, want)
		}
	}
}
