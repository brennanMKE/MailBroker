// Package model holds MailBroker's pure domain logic: groups of senders,
// address matching, and the per-thread reply-status classifier. It has no
// dependency on Gmail, storage or the network so it tests anywhere.
package model

import (
	"net/mail"
	"strings"
)

// Group is a named set of email addresses and domains. A domain also
// matches its subdomains.
type Group struct {
	Name      string
	Addresses []string
	Domains   []string
}

// Match reports whether addr belongs to the group. addr may be a bare
// address or a full header value such as `"Name" <user@example.com>`.
// Comparison is case-insensitive. A domain entry matches that domain and
// any subdomain, so "bank.com" matches "mail.bank.com" but not
// "bank.com.evil.example" or "notbank.com".
func (g Group) Match(addr string) bool {
	a := NormalizeAddress(addr)
	if a == "" {
		return false
	}
	for _, e := range g.Addresses {
		if a == NormalizeAddress(e) {
			return true
		}
	}
	domain := domainOf(a)
	if domain == "" {
		return false
	}
	for _, d := range g.Domains {
		d = normalizeDomain(d)
		if d == "" {
			continue
		}
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// MatchAny reports whether any of addrs belongs to the group.
func (g Group) MatchAny(addrs []string) bool {
	for _, a := range addrs {
		if g.Match(a) {
			return true
		}
	}
	return false
}

// NormalizeAddress extracts the bare address from a header value and
// lowercases it. Unparseable input is trimmed and lowercased as is.
func NormalizeAddress(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if a, err := mail.ParseAddress(s); err == nil {
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(s)
}

func normalizeDomain(d string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "@")
}

func domainOf(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return ""
	}
	return addr[at+1:]
}

func localPart(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return addr
	}
	return addr[:at]
}
