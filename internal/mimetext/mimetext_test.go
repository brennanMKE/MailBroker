package mimetext

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gmail "google.golang.org/api/gmail/v1"
)

// fixture reads testdata/name.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// leaf builds a Gmail API leaf part holding body as base64url data, the way
// users.messages.get(format=full) returns it.
func leaf(mimeType, charset string, body []byte) *gmail.MessagePart {
	ct := mimeType
	if charset != "" {
		ct += `; charset="` + charset + `"`
	}
	return &gmail.MessagePart{
		MimeType: mimeType,
		Headers:  []*gmail.MessagePartHeader{{Name: "Content-Type", Value: ct}},
		Body:     &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString(body), Size: int64(len(body))},
	}
}

func multipart(subtype string, parts ...*gmail.MessagePart) *gmail.MessagePart {
	return &gmail.MessagePart{MimeType: "multipart/" + subtype, Body: &gmail.MessagePartBody{}, Parts: parts}
}

func message(subject string, payload *gmail.MessagePart) *gmail.Message {
	payload.Headers = append(payload.Headers, &gmail.MessagePartHeader{Name: "Subject", Value: subject})
	return &gmail.Message{Id: "m1", ThreadId: "t1", Payload: payload}
}

func attachmentPart(name, mimeType string, size int64) *gmail.MessagePart {
	return &gmail.MessagePart{
		MimeType: mimeType,
		Filename: name,
		Headers: []*gmail.MessagePartHeader{
			{Name: "Content-Disposition", Value: `attachment; filename="` + name + `"`},
		},
		Body: &gmail.MessagePartBody{AttachmentId: "att-" + name, Size: size},
	}
}

func assertContains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func assertNotContains(t *testing.T, got string, nots ...string) {
	t.Helper()
	for _, n := range nots {
		if strings.Contains(got, n) {
			t.Errorf("unexpected %q in:\n%s", n, got)
		}
	}
}

const gmailReplyWant = "Hi Jane,\n\nThursday works for the haul-out. I'll bring the survey report.\n\nThanks,\nBob"

func TestExtractGmailAPIJSONFixture(t *testing.T) {
	var msg gmail.Message
	if err := json.Unmarshal(fixture(t, "gmail_reply_with_attachment.json"), &msg); err != nil {
		t.Fatal(err)
	}
	text, atts := Extract(&msg)
	if text != gmailReplyWant {
		t.Errorf("text =\n%q\nwant\n%q", text, gmailReplyWant)
	}
	want := []Attachment{{Filename: "Survey Report.pdf", MimeType: "application/pdf", Size: 40960}}
	if len(atts) != 1 || atts[0] != want[0] {
		t.Errorf("attachments = %+v, want %+v", atts, want)
	}
}

func TestExtractGmailHTMLOnlyReplyDropsGmailQuote(t *testing.T) {
	msg := message("Re: Haul-out schedule", leaf("text/html", "UTF-8", fixture(t, "gmail_reply.html")))
	text, _ := Extract(msg)
	assertContains(t, text, "Hi Jane,", "Thursday works for the haul-out.",
		"survey report (https://drive.example.com/survey)", "Bob")
	assertNotContains(t, text, "wrote:", "Can we schedule")
}

func TestExtractOutlookPlainReply(t *testing.T) {
	msg := message("RE: Haul-out schedule", multipart("alternative",
		leaf("text/plain", "us-ascii", fixture(t, "outlook_reply.txt")),
		leaf("text/html", "utf-8", fixture(t, "outlook_reply.html")),
	))
	text, _ := Extract(msg)
	want := "Hi Bob,\n\nConfirmed for Thursday at 8am. The travel lift is booked.\n\nRegards,\nJane Doe\nBoatyard Operations"
	if text != want {
		t.Errorf("text =\n%q\nwant\n%q", text, want)
	}
}

func TestExtractOutlookHTMLReply(t *testing.T) {
	msg := message("RE: Haul-out schedule", leaf("text/html", "utf-8", fixture(t, "outlook_reply.html")))
	text, _ := Extract(msg)
	want := "Hi Bob,\n\nConfirmed for Thursday at 8am. The travel lift is booked."
	if text != want {
		t.Errorf("text =\n%q\nwant\n%q", text, want)
	}
}

func TestExtractAppleMailReply(t *testing.T) {
	want := "Sounds good. See you Thursday.\n\nSent from my iPhone"
	t.Run("plain", func(t *testing.T) {
		msg := message("Re: Haul-out schedule", multipart("alternative",
			leaf("text/plain", "utf-8", fixture(t, "apple_reply.txt")),
			leaf("text/html", "utf-8", fixture(t, "apple_reply.html")),
		))
		if text, _ := Extract(msg); text != want {
			t.Errorf("text =\n%q\nwant\n%q", text, want)
		}
	})
	t.Run("html", func(t *testing.T) {
		msg := message("Re: Haul-out schedule", leaf("text/html", "utf-8", fixture(t, "apple_reply.html")))
		if text, _ := Extract(msg); text != want {
			t.Errorf("text =\n%q\nwant\n%q", text, want)
		}
	})
}

func TestExtractHTMLOnly(t *testing.T) {
	msg := message("Invoice ready", leaf("text/html", "utf-8", fixture(t, "html_only.html")))
	text, atts := Extract(msg)
	assertContains(t, text,
		"Your invoice is ready",
		"Hello Bob,",
		"Invoice #1042 for the bottom paint job is now available. View invoice (https://billing.example.com/inv/1042)",
		"- Bottom paint: $1,200\n- Zinc anodes: $85",
		"Questions? Email billing@example.com.",
		"Total $1,285",
		"Café hours: 9–5",
	)
	assertNotContains(t, text, "track()", "color: #333", "Invoice ready\n", "mailto:")
	if len(atts) != 0 {
		t.Errorf("attachments = %+v, want none", atts)
	}
}

func TestExtractPrefersPlainInAlternative(t *testing.T) {
	msg := message("Hello", multipart("alternative",
		leaf("text/plain", "utf-8", []byte("plain version")),
		leaf("text/html", "utf-8", []byte("<p>html version</p>")),
	))
	if text, _ := Extract(msg); text != "plain version" {
		t.Errorf("text = %q, want plain version", text)
	}
}

func TestExtractFallsBackToHTMLWhenPlainEmpty(t *testing.T) {
	msg := message("Hello", multipart("alternative",
		leaf("text/plain", "utf-8", []byte("  \n")),
		leaf("text/html", "utf-8", []byte("<p>html version</p>")),
	))
	if text, _ := Extract(msg); text != "html version" {
		t.Errorf("text = %q, want html version", text)
	}
}

func TestExtractMixedWithRelatedAndAttachments(t *testing.T) {
	inline := &gmail.MessagePart{
		MimeType: "image/png",
		Filename: "logo.png",
		Headers: []*gmail.MessagePartHeader{
			{Name: "Content-Disposition", Value: `inline; filename="logo.png"`},
			{Name: "Content-ID", Value: "<logo@example.com>"},
		},
		Body: &gmail.MessagePartBody{AttachmentId: "att-logo", Size: 2048},
	}
	msg := message("Quote for rigging", multipart("mixed",
		multipart("alternative",
			leaf("text/plain", "utf-8", []byte("Quote attached.\n")),
			multipart("related",
				leaf("text/html", "utf-8", []byte(`<p>Quote attached.</p><img src="cid:logo@example.com" alt="">`)),
				inline,
			),
		),
		attachmentPart("quote.pdf", "application/pdf", 123456),
		attachmentPart("rigging.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", 7890),
	))
	text, atts := Extract(msg)
	if text != "Quote attached." {
		t.Errorf("text = %q", text)
	}
	want := []Attachment{
		{Filename: "logo.png", MimeType: "image/png", Size: 2048},
		{Filename: "quote.pdf", MimeType: "application/pdf", Size: 123456},
		{Filename: "rigging.xlsx", MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Size: 7890},
	}
	if len(atts) != len(want) {
		t.Fatalf("attachments = %+v, want %+v", atts, want)
	}
	for i := range want {
		if atts[i] != want[i] {
			t.Errorf("attachment %d = %+v, want %+v", i, atts[i], want[i])
		}
	}
}

func TestExtractCharsets(t *testing.T) {
	// "Café – 20 €" in windows-1252 and "Grüße" in ISO-8859-1.
	cp1252 := []byte{'C', 'a', 'f', 0xE9, ' ', 0x96, ' ', '2', '0', ' ', 0x80}
	latin1 := []byte{'G', 'r', 0xFC, 0xDF, 'e'}
	cases := []struct {
		name, charset string
		body          []byte
		want          string
	}{
		{"windows-1252", "windows-1252", cp1252, "Café – 20 €"},
		{"iso-8859-1", "ISO-8859-1", latin1, "Grüße"},
		{"utf-8", "utf-8", []byte("Grüße"), "Grüße"},
		{"missing charset", "", []byte("plain ascii"), "plain ascii"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := message("Hi", leaf("text/plain", c.charset, c.body))
			if text, _ := Extract(msg); text != c.want {
				t.Errorf("text = %q, want %q", text, c.want)
			}
		})
	}
}

func TestExtractBase64Variants(t *testing.T) {
	body := []byte("Ship it?>>") // encodes with URL-alphabet characters and padding
	for name, data := range map[string]string{
		"padded":   base64.URLEncoding.EncodeToString(body),
		"unpadded": base64.RawURLEncoding.EncodeToString(body),
		"standard": base64.StdEncoding.EncodeToString(body),
	} {
		t.Run(name, func(t *testing.T) {
			p := leaf("text/plain", "utf-8", nil)
			p.Body.Data = data
			// Avoid the ">" quote trimmer by checking the raw decode.
			if got := decodePart(p); got != string(body) {
				t.Errorf("decodePart = %q, want %q", got, body)
			}
		})
	}
}

func TestExtractForwardKeepsContent(t *testing.T) {
	body := "FYI, see below.\n\n---------- Forwarded message ---------\nFrom: Jane Doe <jane@boatyard.example.com>\nDate: Mon, Nov 30, 2026 at 9:14 AM\nSubject: Haul-out schedule\nTo: Bob Smith <bob@example.com>\n\nCan we schedule the haul-out for Thursday?\n"
	msg := message("Fwd: Haul-out schedule", leaf("text/plain", "utf-8", []byte(body)))
	text, _ := Extract(msg)
	assertContains(t, text, "FYI, see below.", "From: Jane Doe", "Can we schedule the haul-out for Thursday?")
}

func TestExtractNilAndEmpty(t *testing.T) {
	if text, atts := Extract(nil); text != "" || atts != nil {
		t.Errorf("Extract(nil) = %q, %v", text, atts)
	}
	if text, atts := Extract(&gmail.Message{}); text != "" || atts != nil {
		t.Errorf("Extract(empty) = %q, %v", text, atts)
	}
}

func TestExtractAllQuotedKeepsText(t *testing.T) {
	msg := message("Re: hi", leaf("text/plain", "utf-8", []byte("> only a quote\n> nothing new\n")))
	if text, _ := Extract(msg); !strings.Contains(text, "only a quote") {
		t.Errorf("text = %q, want the untrimmed text when nothing new remains", text)
	}
}

func TestTrimQuotes(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{
			name: "on wrote single line",
			in:   "Yes.\n\nOn Tue, Dec 1, 2026 at 8:00 AM Jane <jane@example.com> wrote:\n> Ok?\n",
			want: "Yes.",
		},
		{
			name: "on wrote wrapped",
			in:   "Yes.\n\nOn Tue, Dec 1, 2026 at 8:00 AM Jane Doe <\njane@example.com> wrote:\n\n> Ok?\n",
			want: "Yes.",
		},
		{
			name: "interleaved quote lines without attribution",
			in:   "> Can you do Thursday?\nYes.\n> And bring the report?\nWill do.",
			want: "Yes.\nWill do.",
		},
		{
			name: "original message separator",
			in:   "Thanks.\n\n-----Original Message-----\nFrom: Jane\nSent: Monday\nTo: Bob\nSubject: Hi\n\nOld text",
			want: "Thanks.",
		},
		{
			name: "outlook bold headers",
			in:   "Done.\n\n*From:* Jane Doe <jane@example.com>\n*Sent:* Monday, November 30, 2026 9:14 AM\n*To:* Bob\n*Subject:* Hi\n\nOld text",
			want: "Done.",
		},
		{
			name: "german attribution",
			in:   "Ja.\n\nAm 30.11.2026 um 09:14 schrieb Jane Doe <jane@example.com>:\n> Ok?",
			want: "Ja.",
		},
		{
			name: "prose ending in wrote is kept",
			in:   "On reflection, here is what I wrote:\nThe plan stands.",
			want: "On reflection, here is what I wrote:\nThe plan stands.",
		},
		{
			name: "lone From line is kept",
			in:   "From: the dock office\nWe open at 8.",
			want: "From: the dock office\nWe open at 8.",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := TrimQuotes(c.in); got != c.want {
				t.Errorf("TrimQuotes =\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

func TestHTMLToTextKeepsQuotes(t *testing.T) {
	got := HTMLToText(string(fixture(t, "gmail_reply.html")))
	assertContains(t, got, "Thursday works", "Can we schedule the haul-out for Thursday?")
}
