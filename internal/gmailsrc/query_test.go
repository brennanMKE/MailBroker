package gmailsrc

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestBuildQueryFormat(t *testing.T) {
	after := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	got := BuildQuery([]Member{
		{Address: "Amy@Example.com"},
		{Address: "bob+boat@x.org"},
		{Domain: "client.com"},
	}, after)
	l := "amy@example.com OR bob+boat@x.org OR @client.com OR client.com"
	want := "{from:(" + l + ") to:(" + l + ") cc:(" + l + ")} after:1788220800"
	if got != want {
		t.Fatalf("BuildQuery:\n got %s\nwant %s", got, want)
	}
}

// Gmail reads after:YYYY/MM/DD as midnight Pacific time, so the query uses
// Unix seconds: the same instant gives the same query in every zone, and
// local midnight elsewhere is not shifted to Pacific midnight.
func TestBuildQueryAfterIsExactInstant(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	m := []Member{{Address: "a@x.com"}}
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, ny) // 04:00 UTC
	got := BuildQuery(m, start)
	if !strings.HasSuffix(got, fmt.Sprintf(" after:%d", start.Unix())) {
		t.Fatalf("query %q does not end with the start's Unix seconds %d", got, start.Unix())
	}
	if start.Unix() != time.Date(2026, 9, 1, 4, 0, 0, 0, time.UTC).Unix() {
		t.Fatal("test setup: New York midnight should be 04:00 UTC in September")
	}
	if strings.Contains(got, "2026/09/01") {
		t.Fatalf("query %q uses a date, which Gmail reads as Pacific midnight", got)
	}
	if again := BuildQuery(m, start.UTC()); again != got {
		t.Fatalf("same instant in another zone gave a different query: %q vs %q", again, got)
	}
	if q := BuildQuery(m, time.Time{}); strings.Contains(q, "after:") {
		t.Fatalf("zero time should omit after:, got %q", q)
	}
}

func TestBuildQueryEscaping(t *testing.T) {
	cases := []struct {
		name string
		in   Member
		want string // the term inside from:( ... )
	}{
		{"lowercased and trimmed", Member{Address: "  Amy@EXAMPLE.com "}, "amy@example.com"},
		{"plus and dots stay bare", Member{Address: "a.b+c_d%e@x-y.com"}, "a.b+c_d%e@x-y.com"},
		{"domain gets @ and bare term", Member{Domain: "Client.COM"}, "@client.com OR client.com"},
		{"domain extra @ trimmed", Member{Domain: "@@client.com"}, "@client.com OR client.com"},
		{"parens and spaces quoted", Member{Address: "a) OR (b@x.com"}, `"a) or (b@x.com"`},
		{"quotes and backslashes removed", Member{Address: `x"y\z@x.com`}, `"xyz@x.com"`},
		{"leading minus quoted, not negation", Member{Address: "-a@x.com"}, `"-a@x.com"`},
		{"braces quoted", Member{Address: "a}{b@x.com"}, `"a}{b@x.com"`},
		{"bare operator word quoted", Member{Address: "OR"}, `"or"`},
		{"apostrophe quoted", Member{Address: "o'brien@x.com"}, `"o'brien@x.com"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := BuildQuery([]Member{c.in}, time.Time{})
			want := "{from:(" + c.want + ") to:(" + c.want + ") cc:(" + c.want + ")}"
			if got != want {
				t.Fatalf("got %s\nwant %s", got, want)
			}
		})
	}
}

func TestBuildQuerySkipsEmptyAndDuplicates(t *testing.T) {
	got := BuildQuery([]Member{
		{Address: "a@x.com"}, {Address: "A@X.COM"}, {Address: "  "}, {Domain: "@"},
		{Address: `""`}, {Domain: "x.com"}, {Domain: "@X.com"}, {},
	}, time.Time{})
	l := "a@x.com OR @x.com OR x.com"
	want := "{from:(" + l + ") to:(" + l + ") cc:(" + l + ")}"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if q := BuildQuery([]Member{{Address: " "}, {Domain: "@"}}, time.Now()); q != "" {
		t.Fatalf("no usable members must give an empty query (never the whole mailbox), got %q", q)
	}
	if qs := BuildQueries(nil, time.Now()); qs != nil {
		t.Fatalf("BuildQueries(nil) = %q, want nil", qs)
	}
}

func TestBuildQueriesSmallListIsOneQuery(t *testing.T) {
	m := Members([]string{"a@x.com", "b@y.com"}, []string{"z.com"})
	after := time.Unix(1_700_000_000, 0)
	qs := BuildQueries(m, after)
	if len(qs) != 1 || qs[0] != BuildQuery(m, after) {
		t.Fatalf("BuildQueries = %q, want just BuildQuery's %q", qs, BuildQuery(m, after))
	}
}

func TestBuildQueriesSplitsLargeLists(t *testing.T) {
	var addrs []string
	for i := range 300 {
		addrs = append(addrs, fmt.Sprintf("member%03d@example%03d.com", i, i))
	}
	after := time.Unix(1_700_000_000, 0)
	qs := BuildQueries(Members(addrs, []string{"bigclient.com"}), after)
	if len(qs) < 2 {
		t.Fatalf("expected the list to split, got %d query", len(qs))
	}
	var seen []string
	for i, q := range qs {
		if len(q) > MaxQueryLen {
			t.Errorf("query %d is %d long, max %d", i, len(q), MaxQueryLen)
		}
		if !strings.HasPrefix(q, "{from:(") || !strings.HasSuffix(q, ")} after:1700000000") {
			t.Errorf("query %d malformed: %.80s...", i, q)
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(q, "{from:("), ")} after:1700000000")
		from, rest, ok := strings.Cut(inner, ") to:(")
		to, cc, ok2 := strings.Cut(rest, ") cc:(")
		if !ok || !ok2 || from != to || from != cc {
			t.Errorf("query %d: from, to and cc lists differ", i)
		}
		seen = append(seen, strings.Split(from, " OR ")...)
	}
	want := append(append([]string{}, addrs...), "@bigclient.com", "bigclient.com")
	sort.Strings(seen)
	sort.Strings(want)
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("split queries do not cover every member exactly once: got %d terms, want %d", len(seen), len(want))
	}
}

func TestBuildQueriesOversizedMemberGetsOwnQuery(t *testing.T) {
	huge := strings.Repeat("a", MaxQueryLen) + "@x.com"
	qs := BuildQueries([]Member{{Address: "a@x.com"}, {Address: huge}, {Address: "b@x.com"}}, time.Time{})
	if len(qs) != 3 {
		t.Fatalf("got %d queries, want 3 (the oversized member alone in the middle)", len(qs))
	}
	if !strings.Contains(qs[1], huge) || strings.Contains(qs[1], " OR ") {
		t.Fatalf("oversized member should be alone in its query")
	}
}

// Gmail's to: may not cover Cc, so the query searches cc: too: mail where
// a member is only on Cc is still found.
func TestBuildQueryIncludesCc(t *testing.T) {
	q := BuildQuery([]Member{{Address: "a@x.com"}}, time.Time{})
	if !strings.Contains(q, " cc:(a@x.com)") {
		t.Fatalf("query %q has no cc: clause", q)
	}
}

// from:@d.com may not match x@mail.d.com, so a domain also adds the bare
// "d.com" term. Real-Gmail behaviour is unverified; matching is local anyway.
func TestBuildQueryDomainAddsBareTerm(t *testing.T) {
	q := BuildQuery([]Member{{Domain: "@d.com"}}, time.Time{})
	if !strings.Contains(q, "from:(@d.com OR d.com)") {
		t.Fatalf("query %q lacks the bare domain term", q)
	}
}
