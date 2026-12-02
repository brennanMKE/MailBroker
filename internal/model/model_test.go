package model

import (
	"testing"
	"time"
)

func TestGroupMatch(t *testing.T) {
	g := Group{Addresses: []string{"Boss@Work.com"}, Domains: []string{"bank.com", "@Boat.Example"}}
	cases := map[string]bool{
		`"The Boss" <Boss@Work.com>`:    true,
		"boss@work.com":                 true,
		"alerts@bank.com":               true,
		"Bank <no-reply@mail.bank.com>": true,
		"ALERTS@Deep.Mail.Bank.COM":     true,
		"captain@boat.example":          true,
		"someone@notbank.com":           false,
		"coworker@work.com":             false,
		"phish@bank.com.evil.example":   false,
		"bank.com":                      false,
		"":                              false,
	}
	for addr, want := range cases {
		if got := g.Match(addr); got != want {
			t.Errorf("Match(%q) = %v; want %v", addr, got, want)
		}
	}
}

func TestIsAutomated(t *testing.T) {
	cases := []struct {
		name string
		m    Msg
		want bool
	}{
		{"person", Msg{From: "Ann <ann@boat.example>"}, false},
		{"noreply", Msg{From: "noreply@boat.example"}, true},
		{"no-reply", Msg{From: "Boat <No-Reply@boat.example>"}, true},
		{"donotreply", Msg{From: "donotreply@boat.example"}, true},
		{"do_not_reply prefixed", Msg{From: "billing-do_not_reply@boat.example"}, true},
		{"noreply plus tag", Msg{From: "noreply+x@boat.example"}, true},
		{"list-unsubscribe", Msg{From: "ann@boat.example", ListUnsubscribe: "<mailto:u@boat.example>"}, true},
		{"auto-submitted no", Msg{From: "ann@boat.example", AutoSubmitted: "No"}, false},
		{"auto-replied", Msg{From: "ann@boat.example", AutoSubmitted: "auto-replied"}, true},
		{"auto-generated with params", Msg{From: "ann@boat.example", AutoSubmitted: "auto-generated; owner=x"}, true},
		{"reply in domain only", Msg{From: "ann@noreply.example"}, false},
	}
	for _, c := range cases {
		if got := c.m.IsAutomated(); got != c.want {
			t.Errorf("%s: IsAutomated() = %v; want %v", c.name, got, c.want)
		}
	}
}

const (
	me        = "me@home.example"
	alias     = "me@alias.example"
	ann       = "Ann <ann@boat.example>"
	bob       = "bob@boat.example"
	colleague = "pat@home.example"
	outsider  = "zed@other.example"
	lawyer    = "lee@law.example"
)

var (
	t0      = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	boat    = Group{Name: "Boat", Domains: []string{"boat.example"}}
	legal   = Group{Name: "Legal", Addresses: []string{"lee@law.example"}}
	ident   = Identity{Addresses: []string{me, alias}}
	sentLbl = []string{"SENT"}
	inbox   = []string{"INBOX"}
)

func at(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }

func TestClassify(t *testing.T) {
	cases := []struct {
		name   string
		thread []Msg
		group  Group
		want   Status
		since  time.Time
		id     string
	}{
		{
			name:   "empty thread",
			thread: nil,
			group:  boat, want: StatusDone,
		},
		{
			name:   "member to me in To",
			thread: []Msg{{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusNeedsReply, since: at(0), id: "a",
		},
		{
			name:   "member to me in Cc",
			thread: []Msg{{ID: "a", From: ann, To: []string{colleague}, Cc: []string{"Me <ME@home.example>"}, Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusNeedsReply, since: at(0), id: "a",
		},
		{
			name:   "member to my alias",
			thread: []Msg{{ID: "a", From: ann, To: []string{alias}, Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusNeedsReply, since: at(0), id: "a",
		},
		{
			name:   "Bcc only: me not in To or Cc",
			thread: []Msg{{ID: "a", From: ann, To: []string{colleague}, Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusDone,
		},
		{
			name:   "automated member sender",
			thread: []Msg{{ID: "a", From: "no-reply@boat.example", To: []string{me}, Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusDone,
		},
		{
			name:   "member mailing list",
			thread: []Msg{{ID: "a", From: ann, To: []string{me}, ListUnsubscribe: "<https://boat.example/u>", Labels: inbox, Date: at(0)}},
			group:  boat, want: StatusDone,
		},
		{
			name: "colleague replied after them",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me, colleague}, Labels: inbox, Date: at(0)},
				{ID: "b", From: colleague, To: []string{ann}, Cc: []string{me}, Labels: inbox, Date: at(1)},
			},
			group: boat, want: StatusDone,
		},
		{
			name: "me replied",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)},
				{ID: "b", From: me, To: []string{ann}, Labels: sentLbl, Date: at(1)},
			},
			group: boat, want: StatusWaitingOnThem, since: at(1), id: "b",
		},
		{
			name: "me replied from alias, recognised by SENT label",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)},
				{ID: "b", From: "other-alias@x.example", To: []string{ann}, Labels: []string{"SENT", "INBOX"}, Date: at(1)},
			},
			group: boat, want: StatusWaitingOnThem, since: at(1), id: "b",
		},
		{
			name: "member answered my reply",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)},
				{ID: "b", From: me, To: []string{ann}, Labels: sentLbl, Date: at(1)},
				{ID: "c", From: ann, To: []string{me}, Labels: inbox, Date: at(2)},
			},
			group: boat, want: StatusNeedsReply, since: at(2), id: "c",
		},
		{
			name:   "my outgoing with no answer",
			thread: []Msg{{ID: "a", From: me, To: []string{bob}, Labels: sentLbl, Date: at(0)}},
			group:  boat, want: StatusWaitingOnThem, since: at(0), id: "a",
		},
		{
			name:   "my outgoing to member in Cc",
			thread: []Msg{{ID: "a", From: me, To: []string{outsider}, Cc: []string{bob}, Labels: sentLbl, Date: at(0)}},
			group:  boat, want: StatusWaitingOnThem, since: at(0), id: "a",
		},
		{
			name:   "my outgoing to non-members only",
			thread: []Msg{{ID: "a", From: me, To: []string{outsider}, Labels: sentLbl, Date: at(0)}},
			group:  boat, want: StatusDone,
		},
		{
			name: "my outgoing answered by outsider only",
			thread: []Msg{
				{ID: "a", From: me, To: []string{bob}, Labels: sentLbl, Date: at(0)},
				{ID: "b", From: outsider, To: []string{me}, Labels: inbox, Date: at(1)},
			},
			group: boat, want: StatusWaitingOnThem, since: at(0), id: "a",
		},
		{
			name: "mixed group members: second member is latest",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me, bob}, Labels: inbox, Date: at(0)},
				{ID: "b", From: me, To: []string{ann, bob}, Labels: sentLbl, Date: at(1)},
				{ID: "c", From: bob, To: []string{ann}, Cc: []string{me}, Labels: inbox, Date: at(2)},
			},
			group: boat, want: StatusNeedsReply, since: at(2), id: "c",
		},
		{
			name: "mixed group members: member replied to member after me",
			thread: []Msg{
				{ID: "a", From: me, To: []string{ann, bob}, Labels: sentLbl, Date: at(0)},
				{ID: "b", From: bob, To: []string{ann}, Labels: inbox, Date: at(1)},
			},
			group: boat, want: StatusDone,
		},
		{
			name: "out of order input is sorted by date",
			thread: []Msg{
				{ID: "b", From: me, To: []string{ann}, Labels: sentLbl, Date: at(1)},
				{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)},
			},
			group: boat, want: StatusWaitingOnThem, since: at(1), id: "b",
		},
		{
			name: "draft reply is ignored",
			thread: []Msg{
				{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)},
				{ID: "b", From: me, To: []string{ann}, Labels: []string{"DRAFT"}, Date: at(1)},
			},
			group: boat, want: StatusNeedsReply, since: at(0), id: "a",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Classify(c.thread, c.group, ident)
			if got.Status != c.want || !got.AwaitingSince.Equal(c.since) || got.AwaitingID != c.id {
				t.Errorf("Classify = %+v; want status %s since %v id %q", got, c.want, c.since, c.id)
			}
		})
	}
}

func TestClassifyThreadSpanningTwoGroups(t *testing.T) {
	// Lee (Legal) asks me something, I write to Ann (Boat), then Lee
	// follows up to me and Ann.
	thread := []Msg{
		{ID: "a", From: lawyer, To: []string{me}, Cc: []string{ann}, Labels: inbox, Date: at(0)},
		{ID: "b", From: me, To: []string{ann}, Labels: sentLbl, Date: at(1)},
		{ID: "c", From: lawyer, To: []string{me, ann}, Labels: inbox, Date: at(2)},
	}
	if got := Classify(thread, legal, ident); got.Status != StatusNeedsReply || got.AwaitingID != "c" {
		t.Errorf("legal: %+v; want needs_reply on c", got)
	}
	// For Boat, Lee is an outsider: nobody from Boat has answered my
	// message to Ann, so I'm still waiting on them.
	if got := Classify(thread, boat, ident); got.Status != StatusWaitingOnThem || got.AwaitingID != "b" {
		t.Errorf("boat: %+v; want waiting_on_them on b", got)
	}
}

func TestClassifyNeverReturnsDismissed(t *testing.T) {
	thread := []Msg{{ID: "a", From: ann, To: []string{me}, Labels: inbox, Date: at(0)}}
	if got := Classify(thread, boat, ident); got.Status == StatusDismissed {
		t.Fatalf("Classify returned dismissed")
	}
}
