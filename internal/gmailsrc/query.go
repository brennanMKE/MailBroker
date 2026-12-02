package gmailsrc

import (
	"strconv"
	"strings"
	"time"
)

// Member is one group member as Gmail search sees it: either a full address
// or a whole domain. Exactly one of the fields should be set.
type Member struct {
	Address string // e.g. "amy@example.com"
	Domain  string // e.g. "example.com" or "@example.com"
}

// Members turns a group's addresses and domains (as in model.Group) into
// search members.
func Members(addresses, domains []string) []Member {
	out := make([]Member, 0, len(addresses)+len(domains))
	for _, a := range addresses {
		out = append(out, Member{Address: a})
	}
	for _, d := range domains {
		out = append(out, Member{Domain: d})
	}
	return out
}

// MaxQueryLen caps the length of one query from BuildQueries. Gmail does not
// document a limit for q, but it travels in a GET URL where every ':', '(',
// '@' and space is percent-encoded, so stay well under common URL limits.
const MaxQueryLen = 1500

// BuildQuery returns one Gmail search for mail from or to any member:
//
//	{from:(a@x.com OR @d.com) to:(a@x.com OR @d.com)} after:1767225600
//
// The after: value is Unix seconds, not YYYY/MM/DD: Gmail reads a date as
// midnight Pacific time, which would skip or add hours of mail for any other
// zone, while seconds are exact. A zero after omits the clause. With no
// usable members it returns "", never a query that matches the whole mailbox.
// Use BuildQueries for member lists that may be long.
func BuildQuery(members []Member, after time.Time) string {
	terms := memberTerms(members)
	if len(terms) == 0 {
		return ""
	}
	return formatQuery(terms, afterClause(after))
}

// BuildQueries is BuildQuery split into several queries, each at most
// MaxQueryLen long (unless a single member alone is longer), which together
// cover every member. It returns nil when there are no usable members.
func BuildQueries(members []Member, after time.Time) []string {
	terms := memberTerms(members)
	if len(terms) == 0 {
		return nil
	}
	suffix := afterClause(after)
	// Length of "{from:() to:()}" plus the suffix, then each term appears twice
	// and each extra term adds " OR " twice.
	base := len("{from:() to:()}") + len(suffix)
	var out []string
	var chunk []string
	size := base
	for _, t := range terms {
		add := 2 * len(t)
		if len(chunk) > 0 {
			add += 2 * len(" OR ")
		}
		if len(chunk) > 0 && size+add > MaxQueryLen {
			out = append(out, formatQuery(chunk, suffix))
			chunk, size = nil, base
			add = 2 * len(t)
		}
		chunk = append(chunk, t)
		size += add
	}
	return append(out, formatQuery(chunk, suffix))
}

func formatQuery(terms []string, suffix string) string {
	list := strings.Join(terms, " OR ")
	return "{from:(" + list + ") to:(" + list + ")}" + suffix
}

func afterClause(after time.Time) string {
	if after.IsZero() {
		return ""
	}
	return " after:" + strconv.FormatInt(after.Unix(), 10)
}

// memberTerms normalizes, escapes and de-duplicates members, keeping order.
func memberTerms(members []Member) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range members {
		var t string
		switch {
		case strings.TrimSpace(m.Address) != "":
			t = escapeTerm(m.Address)
		case strings.TrimSpace(m.Domain) != "":
			d := strings.TrimLeft(strings.TrimSpace(m.Domain), "@")
			if d == "" {
				continue
			}
			t = escapeTerm("@" + d)
		}
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// escapeTerm lowercases v and returns it bare when it holds only characters
// that are safe in a Gmail search term. Otherwise it is wrapped in double
// quotes, after removing characters Gmail cannot escape (quotes, backslashes,
// control characters), so it cannot close the group or inject operators.
func escapeTerm(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	safe := v != "" && v[0] != '-' && v != "or" && v != "and"
	for _, r := range v {
		if !isSafeRune(r) {
			safe = false
			break
		}
	}
	if safe {
		return v
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	cleaned = strings.TrimSpace(cleaned)
	if strings.Trim(cleaned, "@") == "" {
		return ""
	}
	return `"` + cleaned + `"`
}

func isSafeRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '_', r == '%', r == '+', r == '-', r == '@':
		return true
	}
	return false
}
