package mimetext

import (
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// HTMLToText converts an HTML body to readable plain text. Links are kept as
// "text (url)". Quoted-reply containers are left in place; use TrimQuotes on
// the result, or Extract, to remove them.
func HTMLToText(s string) string {
	return normalize(htmlToText(s, false))
}

// htmlToText renders HTML as text. When dropQuotes is set it skips the
// containers mail clients wrap quoted history in: Gmail's gmail_quote div,
// Apple Mail's <blockquote type="cite">, and everything from Outlook's
// divRplyFwdMsg / appendonsend marker onward.
func htmlToText(s string, dropQuotes bool) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return s
	}
	r := &renderer{dropQuotes: dropQuotes}
	r.walk(doc)
	return r.b.String()
}

type renderer struct {
	b          strings.Builder
	dropQuotes bool
	stopped    bool // an Outlook reply marker was seen; ignore the rest
	pre        int  // depth inside <pre>
	listDepth  int
}

var skipped = map[atom.Atom]bool{
	atom.Head: true, atom.Script: true, atom.Style: true, atom.Title: true,
	atom.Noscript: true, atom.Template: true,
}

var blocks = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Section: true, atom.Article: true,
	atom.Header: true, atom.Footer: true, atom.Blockquote: true, atom.Table: true,
	atom.Tr: true, atom.Ul: true, atom.Ol: true, atom.Li: true, atom.Pre: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true,
	atom.H6: true, atom.Hr: true, atom.Address: true, atom.Dl: true, atom.Dt: true,
	atom.Dd: true, atom.Center: true,
}

func (r *renderer) walk(n *html.Node) {
	if r.stopped {
		return
	}
	switch n.Type {
	case html.TextNode:
		r.text(n.Data)
		return
	case html.CommentNode, html.DoctypeNode:
		return
	case html.ElementNode:
		if skipped[n.DataAtom] {
			return
		}
		if r.dropQuotes && r.isQuote(n) {
			if isOutlookMarker(n) {
				r.stopped = true
			}
			return
		}
		r.element(n)
		return
	}
	r.children(n)
}

func (r *renderer) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.walk(c)
	}
}

func (r *renderer) element(n *html.Node) {
	switch n.DataAtom {
	case atom.Br:
		r.b.WriteString("\n")
		return
	case atom.Hr:
		r.newline()
		r.b.WriteString("---")
		r.newline()
		return
	case atom.Td, atom.Th:
		r.children(n)
		r.b.WriteString(" ")
		return
	case atom.A:
		r.link(n)
		return
	case atom.Img:
		if alt := strings.TrimSpace(attr(n, "alt")); alt != "" {
			r.text(alt)
		}
		return
	case atom.Pre:
		r.newline()
		r.pre++
		r.children(n)
		r.pre--
		r.newline()
		return
	case atom.Ul, atom.Ol:
		r.newline()
		r.listDepth++
		r.children(n)
		r.listDepth--
		r.newline()
		return
	case atom.Li:
		r.newline()
		r.b.WriteString(strings.Repeat("  ", max(r.listDepth-1, 0)) + "- ")
		r.children(n)
		r.newline()
		return
	}
	if blocks[n.DataAtom] {
		r.newline()
		r.children(n)
		r.newline()
		if n.DataAtom == atom.P || isHeading(n.DataAtom) {
			r.b.WriteString("\n")
		}
		return
	}
	r.children(n)
}

func (r *renderer) link(n *html.Node) {
	href := strings.TrimSpace(attr(n, "href"))
	start := r.b.Len()
	r.children(n)
	label := strings.TrimSpace(r.b.String()[start:])
	if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
		return
	}
	target := strings.TrimPrefix(href, "mailto:")
	if label == "" {
		r.b.WriteString(target)
		return
	}
	if label == href || label == target || strings.TrimSuffix(label, "/") == strings.TrimSuffix(target, "/") {
		return
	}
	r.b.WriteString(" (" + href + ")")
}

// text appends a text node, collapsing whitespace outside <pre>.
func (r *renderer) text(s string) {
	if r.pre > 0 {
		r.b.WriteString(s)
		return
	}
	s = strings.Map(func(c rune) rune {
		if c == ' ' {
			return ' '
		}
		return c
	}, s)
	fields := strings.Fields(s)
	if len(fields) == 0 {
		if s != "" && !r.atSpace() {
			r.b.WriteString(" ")
		}
		return
	}
	if isSpace(rune(s[0])) && !r.atSpace() {
		r.b.WriteString(" ")
	}
	r.b.WriteString(strings.Join(fields, " "))
	if isSpace(rune(s[len(s)-1])) {
		r.b.WriteString(" ")
	}
}

func (r *renderer) atSpace() bool {
	out := r.b.String()
	return out == "" || strings.HasSuffix(out, " ") || strings.HasSuffix(out, "\n")
}

func (r *renderer) newline() {
	out := r.b.String()
	if out != "" && !strings.HasSuffix(out, "\n") {
		r.b.WriteString("\n")
	}
}

// isQuote reports whether n wraps quoted history. Gmail forwards also use a
// gmail_quote div; those are kept because the forwarded text is the content.
func (r *renderer) isQuote(n *html.Node) bool {
	if isOutlookMarker(n) {
		return true
	}
	if n.DataAtom == atom.Blockquote && strings.EqualFold(attr(n, "type"), "cite") {
		return true
	}
	if hasClass(n, "gmail_quote") || hasClass(n, "gmail_quote_container") {
		return !strings.Contains(textContent(n), "Forwarded message")
	}
	return false
}

func isOutlookMarker(n *html.Node) bool {
	id := attr(n, "id")
	return id == "divRplyFwdMsg" || id == "appendonsend"
}

func isHeading(a atom.Atom) bool {
	switch a {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	}
	return false
}

func isSpace(c rune) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func textContent(n *html.Node) string {
	var b strings.Builder
	var f func(*html.Node)
	f = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			f(c)
		}
	}
	f(n)
	return b.String()
}
