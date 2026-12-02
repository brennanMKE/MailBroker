package broker

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeSource []Header

func (f fakeSource) Recent(context.Context, string, time.Time, int) ([]Header, error) {
	return f, nil
}

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func newBroker(h ...Header) *Broker {
	return &Broker{
		Src:    fakeSource(h),
		Policy: Policy{Addresses: []string{"boss@work.com"}, Domains: []string{"bank.com"}},
		Now:    func() time.Time { return now },
	}
}

func TestMatch(t *testing.T) {
	p := Policy{Addresses: []string{"boss@work.com"}, Domains: []string{"bank.com"}}
	cases := map[string]string{
		`"The Boss" <Boss@Work.com>`:    "boss@work.com",
		"alerts@bank.com":               "bank.com",
		"Bank <no-reply@mail.bank.com>": "bank.com",
		"someone@notbank.com":           "",
		"coworker@work.com":             "",
		"phish@bank.com.evil.example":   "",
	}
	for from, want := range cases {
		_, rule, ok := p.Match(from)
		if rule != want || ok != (want != "") {
			t.Errorf("Match(%q) = %q,%v; want %q", from, rule, ok, want)
		}
	}
}

func TestCheckFiltersToWatchList(t *testing.T) {
	b := newBroker(
		Header{ID: "1", From: "boss@work.com", Subject: "hi", Date: now.Add(-time.Hour), Unread: true},
		Header{ID: "2", From: "friend@gmail.com", Subject: "private", Date: now.Add(-time.Hour)},
		Header{ID: "3", From: "alerts@bank.com", Subject: "statement", Date: now.Add(-2 * time.Hour)},
		Header{ID: "4", From: "boss@work.com", Subject: "old", Date: now.Add(-48 * time.Hour)},
	)
	got, err := b.Check(context.Background(), Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "3" {
		t.Fatalf("got %+v", got)
	}

	got, _ = b.Check(context.Background(), Query{UnreadOnly: true})
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("unread: got %+v", got)
	}

	got, _ = b.Check(context.Background(), Query{Sender: "bank.com"})
	if len(got) != 1 || got[0].ID != "3" {
		t.Fatalf("sender: got %+v", got)
	}
}

func TestCheckRejectsUnwatchedSender(t *testing.T) {
	_, err := newBroker().Check(context.Background(), Query{Sender: "gmail.com"})
	if !errors.Is(err, ErrNotWatched) {
		t.Fatalf("err = %v", err)
	}
}

func TestHideSubject(t *testing.T) {
	b := newBroker(Header{ID: "1", From: "boss@work.com", Subject: "secret", Date: now})
	b.HideSubject = true
	got, _ := b.Check(context.Background(), Query{})
	if got[0].Subject != "" {
		t.Fatal("subject leaked")
	}
}
