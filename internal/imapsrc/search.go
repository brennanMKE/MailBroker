package imapsrc

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
)

// Member is one group member as an IMAP search sees it: either a full
// address or a whole domain. Exactly one field should be set.
type Member struct {
	Address string // e.g. "amy@example.com"
	Domain  string // e.g. "example.com" or "@example.com"
}

// Query selects mail in the examined mailbox.
type Query struct {
	// Since keeps mail whose INTERNALDATE is on or after this date. IMAP
	// compares dates only, in the server's time zone, so a caller wanting
	// an exact cut-off should also check Message.InternalDate. Zero means
	// no date limit.
	Since time.Time

	// Members matches mail with any member in From, To or Cc. IMAP header
	// search is a case-insensitive substring match, so this is a coarse
	// prefilter (a domain also matches its subdomains and longer names);
	// callers must decide membership locally.
	Members []Member

	// MinUID, when non-zero, keeps only UIDs >= MinUID: pass the UIDNEXT
	// stored by the last sync to read only new mail.
	MinUID uint32
}

// membersPerSearch caps the members in one UID SEARCH (each adds three
// OR'd keys), keeping command lines short.
const membersPerSearch = 10

// Search runs UID SEARCH on the examined mailbox and returns the matching
// UIDs in ascending order. With no usable members it returns nil and sends
// nothing: it never matches the whole mailbox.
func (c *Client) Search(ctx context.Context, q Query) ([]uint32, error) {
	terms := memberTerms(q.Members)
	if len(terms) == 0 {
		return nil, nil
	}
	seen := make(map[uint32]bool)
	var out []uint32
	for i := 0; i < len(terms); i += membersPerSearch {
		end := min(i+membersPerSearch, len(terms))
		crit := buildCriteria(q, terms[i:end])
		err := c.do(ctx, func() error {
			if c.selected == "" {
				return errNotExamined
			}
			data, err := c.ic.UIDSearch(crit, nil).Wait()
			if err != nil {
				return err
			}
			for _, uid := range data.AllUIDs() {
				u := uint32(uid)
				// "n:*" always includes the highest UID, even below n.
				if u < q.MinUID || seen[u] {
					continue
				}
				seen[u] = true
				out = append(out, u)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out, nil
}

// uidsFrom runs UID SEARCH UID min:* on the examined mailbox and returns
// every UID at or above min, ascending: the mail that arrived since a sync
// stored min as UIDNEXT. It is unexported because it matches mail outside
// any group; only Source uses it, to find new mail.
func (c *Client) uidsFrom(ctx context.Context, min uint32) ([]uint32, error) {
	if min == 0 {
		min = 1
	}
	var out []uint32
	err := c.do(ctx, func() error {
		if c.selected == "" {
			return errNotExamined
		}
		crit := &imap.SearchCriteria{UID: []imap.UIDSet{{imap.UIDRange{Start: imap.UID(min), Stop: 0}}}}
		data, err := c.ic.UIDSearch(crit, nil).Wait()
		if err != nil {
			return err
		}
		for _, uid := range data.AllUIDs() {
			// "n:*" always includes the highest UID, even below n.
			if u := uint32(uid); u >= min {
				out = append(out, u)
			}
		}
		return nil
	})
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out, err
}

// memberTerms returns the search strings for members: the address, or the
// domain without a leading "@" so subdomains match too.
func memberTerms(members []Member) []string {
	var out []string
	seen := make(map[string]bool)
	for _, m := range members {
		v := strings.TrimSpace(m.Address)
		if v == "" {
			v = strings.TrimPrefix(strings.TrimSpace(m.Domain), "@")
		}
		v = strings.ToLower(v)
		if v == "" || seen[v] || strings.ContainsAny(v, "\r\n") {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// buildCriteria returns SINCE d UID n:* (OR FROM t1 (OR TO t1 (OR CC t1 ...))).
func buildCriteria(q Query, terms []string) *imap.SearchCriteria {
	var keys []imap.SearchCriteria
	for _, t := range terms {
		for _, h := range []string{"From", "To", "Cc"} {
			keys = append(keys, imap.SearchCriteria{
				Header: []imap.SearchCriteriaHeaderField{{Key: h, Value: t}},
			})
		}
	}
	crit := orAll(keys)
	if !q.Since.IsZero() {
		crit.Since = q.Since
	}
	if q.MinUID > 0 {
		crit.UID = []imap.UIDSet{{imap.UIDRange{Start: imap.UID(q.MinUID), Stop: 0}}}
	}
	return &crit
}

func orAll(keys []imap.SearchCriteria) imap.SearchCriteria {
	if len(keys) == 1 {
		return keys[0]
	}
	return imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{keys[0], orAll(keys[1:])}}}
}
