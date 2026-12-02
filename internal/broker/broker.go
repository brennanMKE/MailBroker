// Package broker is the policy layer between agents and Gmail. Every surface
// (REST, MCP, web) goes through Broker, so the rules live in one place:
// only watched senders are reported, only header metadata is returned,
// and nothing can be sent or modified.
package broker

import (
	"context"
	"errors"
	"net/mail"
	"sort"
	"strings"
	"time"
)

// Header is the metadata a Source returns for one message.
type Header struct {
	ID       string
	ThreadID string
	From     string
	Subject  string
	Date     time.Time
	Unread   bool
}

// Source lists recent messages' headers, newest first, stopping once it
// passes cutoff or has inspected max messages.
type Source interface {
	Recent(ctx context.Context, label string, cutoff time.Time, max int) ([]Header, error)
}

// Message is what agents see.
type Message struct {
	ID      string    `json:"id"`
	From    string    `json:"from"`
	Address string    `json:"address"`
	Matched string    `json:"matched" jsonschema:"the watched address or domain this message matched"`
	Subject string    `json:"subject,omitempty"`
	Date    time.Time `json:"date"`
	Unread  bool      `json:"unread"`
	Link    string    `json:"link" jsonschema:"opens the message in Gmail for the user"`
}

type Query struct {
	Since      time.Duration // how far back; default DefaultWindow, capped at MaxWindow
	UnreadOnly bool
	Sender     string // optional: one watched address or domain
}

const (
	DefaultWindow = 24 * time.Hour
	MaxWindow     = 7 * 24 * time.Hour
)

var ErrNotWatched = errors.New("sender is not on the watch list")

type Policy struct {
	Addresses []string `json:"addresses"`
	Domains   []string `json:"domains"`
}

// Match reports which watch-list entry, if any, covers the From header.
// A domain also covers its subdomains.
func (p Policy) Match(from string) (addr, rule string, ok bool) {
	addr = strings.ToLower(from)
	if a, err := mail.ParseAddress(from); err == nil {
		addr = strings.ToLower(a.Address)
	}
	for _, a := range p.Addresses {
		if addr == a {
			return addr, a, true
		}
	}
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return addr, "", false
	}
	domain := addr[at+1:]
	for _, d := range p.Domains {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return addr, d, true
		}
	}
	return addr, "", false
}

func (p Policy) has(entry string) bool {
	for _, e := range append(append([]string{}, p.Addresses...), p.Domains...) {
		if e == entry {
			return true
		}
	}
	return false
}

type Broker struct {
	Src         Source
	Policy      Policy
	Label       string
	MaxScan     int
	HideSubject bool
	Now         func() time.Time
}

func (b *Broker) Check(ctx context.Context, q Query) ([]Message, error) {
	sender := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(q.Sender)), "@")
	if sender != "" && !b.Policy.has(sender) {
		return nil, ErrNotWatched
	}
	if q.Since <= 0 {
		q.Since = DefaultWindow
	}
	if q.Since > MaxWindow {
		q.Since = MaxWindow
	}
	now := time.Now
	if b.Now != nil {
		now = b.Now
	}
	cutoff := now().Add(-q.Since)

	hdrs, err := b.Src.Recent(ctx, b.Label, cutoff, b.MaxScan)
	if err != nil {
		return nil, err
	}
	out := []Message{}
	for _, h := range hdrs {
		if h.Date.Before(cutoff) || (q.UnreadOnly && !h.Unread) {
			continue
		}
		addr, rule, ok := b.Policy.Match(h.From)
		if !ok || (sender != "" && rule != sender) {
			continue
		}
		m := Message{
			ID: h.ID, From: h.From, Address: addr, Matched: rule,
			Subject: h.Subject, Date: h.Date, Unread: h.Unread,
			Link: "https://mail.google.com/mail/u/0/#all/" + h.ThreadID,
		}
		if b.HideSubject {
			m.Subject = ""
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	return out, nil
}
