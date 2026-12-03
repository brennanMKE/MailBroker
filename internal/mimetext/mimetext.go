// Package mimetext turns a message into readable plain text for agents: it
// picks the best body part, decodes charsets, converts HTML when there is no
// plain-text part, trims quoted replies and lists attachments by metadata
// only. ExtractRaw reads a raw RFC 5322 message (as IMAP returns it);
// Extract works on an already parsed part tree. It has no cgo or Keychain
// dependencies.
package mimetext

import (
	"encoding/base64"
	"io"
	"mime"
	"strings"

	"golang.org/x/text/encoding/htmlindex"
)

// Attachment describes an attachment by metadata only. Its bytes are never
// fetched from the mail server.
type Attachment struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
}

// Message is a parsed message: its MIME part tree. The JSON field names
// are those of the Gmail API's users.messages resource, whose shape this
// tree keeps, so test fixtures in that format still decode.
type Message struct {
	Payload *Part `json:"payload"`
}

// Part is one MIME part. A leaf's Body holds its content; a multipart's
// Parts hold its children.
type Part struct {
	MimeType string    `json:"mimeType"`
	Filename string    `json:"filename"`
	Headers  []*Header `json:"headers"`
	Body     *Body     `json:"body"`
	Parts    []*Part   `json:"parts"`
}

// Header is one MIME header of a part.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Body is a leaf part's content: Data is base64url, with any
// Content-Transfer-Encoding already undone. Size is the decoded size, and a
// non-empty AttachmentID marks content that was not included.
type Body struct {
	Data         string `json:"data"`
	Size         int64  `json:"size"`
	AttachmentID string `json:"attachmentId"`
}

// Extract returns the message's body as plain text with quoted replies
// trimmed, plus the attachments it carries. A nil message or payload yields
// empty results.
//
// Messages whose subject marks them as a forward (Fwd:, Fw:) are not trimmed,
// because the "quoted" part of a forward is the content.
func Extract(msg *Message) (text string, attachments []Attachment) {
	if msg == nil || msg.Payload == nil {
		return "", nil
	}
	attachments = collectAttachments(msg.Payload, nil)

	forward := isForward(header(msg.Payload, "Subject"))
	body, isHTML := bestBody(msg.Payload)
	if isHTML {
		body = htmlToText(body, !forward)
	}
	body = normalize(body)
	if !forward {
		if trimmed := TrimQuotes(body); trimmed != "" {
			body = trimmed
		}
	}
	return body, attachments
}

// bestBody walks the MIME tree and returns the preferred body: text/plain
// when present, otherwise text/html (reported via isHTML).
func bestBody(p *Part) (body string, isHTML bool) {
	if plain := collect(p, "text/plain"); strings.TrimSpace(plain) != "" {
		return plain, false
	}
	if html := collect(p, "text/html"); strings.TrimSpace(html) != "" {
		return html, true
	}
	return "", false
}

// collect gathers the decoded text of every inline part of the wanted type.
// Inside multipart/alternative only the first matching branch is used, so a
// body is never repeated; other multiparts (mixed, related) concatenate.
func collect(p *Part, want string) string {
	if p == nil || isAttachment(p) {
		return ""
	}
	mt := mediaType(p)
	if strings.HasPrefix(mt, "multipart/") {
		var parts []string
		for _, c := range p.Parts {
			s := collect(c, want)
			if strings.TrimSpace(s) == "" {
				continue
			}
			if mt == "multipart/alternative" {
				return s
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, "\n\n")
	}
	if mt != want {
		return ""
	}
	return decodePart(p)
}

// decodePart decodes a leaf part's base64url data and converts its charset
// to UTF-8. Any Content-Transfer-Encoding is already undone.
func decodePart(p *Part) string {
	if p.Body == nil || p.Body.Data == "" {
		return ""
	}
	raw, err := decodeBase64URL(p.Body.Data)
	if err != nil {
		return ""
	}
	return toUTF8(raw, charset(p))
}

func decodeBase64URL(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("\r", "", "\n", "").Replace(s)
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	// Tolerate standard-alphabet data from fixtures or other sources.
	return base64.StdEncoding.DecodeString(s)
}

func toUTF8(raw []byte, cs string) string {
	cs = strings.ToLower(strings.TrimSpace(cs))
	switch cs {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return strings.ToValidUTF8(string(raw), "�")
	}
	enc, err := htmlindex.Get(cs)
	if err != nil {
		return strings.ToValidUTF8(string(raw), "�")
	}
	out, err := io.ReadAll(enc.NewDecoder().Reader(strings.NewReader(string(raw))))
	if err != nil {
		return strings.ToValidUTF8(string(raw), "�")
	}
	return strings.ToValidUTF8(string(out), "�")
}

// collectAttachments lists every part that has a filename or is a
// Content-Disposition: attachment, by metadata only.
func collectAttachments(p *Part, out []Attachment) []Attachment {
	if p == nil {
		return out
	}
	if isAttachment(p) {
		a := Attachment{Filename: filename(p), MimeType: mediaType(p)}
		if p.Body != nil {
			a.Size = p.Body.Size
		}
		out = append(out, a)
	}
	for _, c := range p.Parts {
		out = collectAttachments(c, out)
	}
	return out
}

func isAttachment(p *Part) bool {
	if strings.HasPrefix(mediaType(p), "multipart/") {
		return false
	}
	if filename(p) != "" {
		return true
	}
	if d, _, err := mime.ParseMediaType(header(p, "Content-Disposition")); err == nil && d == "attachment" {
		return true
	}
	return p.Body != nil && p.Body.AttachmentID != "" && !strings.HasPrefix(mediaType(p), "text/")
}

func filename(p *Part) string {
	if p.Filename != "" {
		return p.Filename
	}
	if _, params, err := mime.ParseMediaType(header(p, "Content-Disposition")); err == nil && params["filename"] != "" {
		return params["filename"]
	}
	if _, params, err := mime.ParseMediaType(header(p, "Content-Type")); err == nil && params["name"] != "" {
		return params["name"]
	}
	return ""
}

func mediaType(p *Part) string {
	if p.MimeType != "" {
		return strings.ToLower(p.MimeType)
	}
	if mt, _, err := mime.ParseMediaType(header(p, "Content-Type")); err == nil {
		return mt
	}
	return "text/plain"
}

func charset(p *Part) string {
	if _, params, err := mime.ParseMediaType(header(p, "Content-Type")); err == nil {
		return params["charset"]
	}
	return ""
}

func header(p *Part, name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func isForward(subject string) bool {
	s := strings.ToLower(strings.TrimSpace(subject))
	return strings.HasPrefix(s, "fwd:") || strings.HasPrefix(s, "fw:")
}
