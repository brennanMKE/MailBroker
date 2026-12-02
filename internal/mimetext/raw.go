package mimetext

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"strings"

	gomessage "github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 parts
	gmail "google.golang.org/api/gmail/v1"
)

// maxParts bounds the MIME parts read from one message.
const maxParts = 500

// ExtractRaw is Extract for a raw RFC 5322 message, as IMAP's BODY.PEEK[]
// returns it: the same body choice, HTML conversion, quote trimming and
// attachment metadata. Transfer encodings and charsets are decoded here.
// An unparsable message yields empty results.
func ExtractRaw(raw []byte) (text string, attachments []Attachment) {
	ent, err := gomessage.Read(bytes.NewReader(raw))
	if ent == nil || (err != nil && !decodable(err)) {
		return "", nil
	}
	n := 0
	payload := toGmailPart(ent, err == nil, &n)
	payload.Headers = append(payload.Headers, &gmail.MessagePartHeader{Name: "Subject", Value: ent.Header.Get("Subject")})
	return Extract(&gmail.Message{Payload: payload})
}

// decodable reports whether a go-message error still left a readable
// entity (an unknown charset or transfer encoding).
func decodable(err error) bool {
	return gomessage.IsUnknownCharset(err) || gomessage.IsUnknownEncoding(err)
}

// toGmailPart converts a parsed MIME entity to the Gmail API's part tree,
// so Extract's logic applies unchanged. converted says whether go-message
// already decoded the part's charset to UTF-8; if so the charset parameter
// is dropped so Extract doesn't decode it twice.
func toGmailPart(e *gomessage.Entity, converted bool, n *int) *gmail.MessagePart {
	*n++
	mt, params, _ := e.Header.ContentType()
	p := &gmail.MessagePart{MimeType: strings.ToLower(mt)}
	ct := e.Header.Get("Content-Type")
	if converted && params["charset"] != "" {
		delete(params, "charset")
		ct = mime.FormatMediaType(mt, params)
	}
	if ct != "" {
		p.Headers = append(p.Headers, &gmail.MessagePartHeader{Name: "Content-Type", Value: ct})
	}
	if cd := e.Header.Get("Content-Disposition"); cd != "" {
		p.Headers = append(p.Headers, &gmail.MessagePartHeader{Name: "Content-Disposition", Value: cd})
	}
	if mr := e.MultipartReader(); mr != nil {
		for *n < maxParts {
			child, err := mr.NextPart()
			if err == io.EOF || child == nil || (err != nil && !decodable(err)) {
				break
			}
			p.Parts = append(p.Parts, toGmailPart(child, err == nil, n))
		}
		return p
	}
	if strings.HasPrefix(p.MimeType, "text/") && !isAttachment(p) {
		body, _ := io.ReadAll(e.Body)
		p.Body = &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString(body), Size: int64(len(body))}
		return p
	}
	size, _ := io.Copy(io.Discard, e.Body)
	p.Body = &gmail.MessagePartBody{Size: size}
	return p
}
