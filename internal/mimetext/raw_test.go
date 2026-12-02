package mimetext

import (
	"strings"
	"testing"
)

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

func TestExtractRawMultipart(t *testing.T) {
	raw := crlf(`From: Amy <amy@client.com>
To: me@example.com
Subject: Specs
Message-ID: <a1@client.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="mix"

--mix
Content-Type: multipart/alternative; boundary="alt"

--alt
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Caf=E9 at noon?

On Thu, Nov 19, 2026 at 10:00 AM Me <me@example.com> wrote:
> Lunch?
--alt
Content-Type: text/html; charset=utf-8

<p>HTML version</p>
--alt--
--mix
Content-Type: application/pdf; name="specs.pdf"
Content-Disposition: attachment; filename="specs.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--mix--
`)
	text, atts := ExtractRaw(raw)
	if text != "Café at noon?" {
		t.Errorf("text = %q", text)
	}
	if len(atts) != 1 || atts[0].Filename != "specs.pdf" || atts[0].MimeType != "application/pdf" || atts[0].Size != 9 {
		t.Errorf("attachments = %+v", atts)
	}
}

func TestExtractRawHTMLOnlyAndForward(t *testing.T) {
	html := crlf(`Subject: Hello
Content-Type: text/html; charset=utf-8

<div>Hi <b>there</b></div>
`)
	if text, _ := ExtractRaw(html); text != "Hi there" {
		t.Errorf("html text = %q", text)
	}
	fwd := crlf(`Subject: Fwd: Plan
Content-Type: text/plain

See below.

On Thu, Nov 19, 2026 at 10:00 AM Bob <bob@x.com> wrote:
> The plan.
`)
	if text, _ := ExtractRaw(fwd); !strings.Contains(text, "The plan.") {
		t.Errorf("forward was trimmed: %q", text)
	}
	if text, atts := ExtractRaw([]byte("not a message")); text != "not a message" && text != "" || len(atts) != 0 {
		t.Errorf("garbage: %q %v", text, atts)
	}
}
