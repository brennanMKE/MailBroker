package mimetext

import (
	"regexp"
	"strings"
)

var (
	// "On Mon, Nov 30, 2026 at 9:14 AM Jane <jane@example.com> wrote:" and
	// common localized forms. Gmail wraps long attributions over two or three
	// lines, so the pattern is matched against short runs of joined lines.
	attributionRE = regexp.MustCompile(`(?is)^(on\s.+\swrote|am\s.+\sschrieb\s.*|le\s.+\sa\s+écrit\s*|el\s.+\sescribió)\s*:$`)

	outlookFromRE   = regexp.MustCompile(`(?i)^\*?(from|von|de)\s*:\*?\s*\S`)
	outlookSentRE   = regexp.MustCompile(`(?i)^\*?(sent|date|gesendet|envoyé|enviado)\s*:\*?\s*\S`)
	outlookToSubjRE = regexp.MustCompile(`(?i)^\*?(to|subject|an|betreff|à|objet|para|asunto)\s*:\*?`)

	originalMessageRE = regexp.MustCompile(`(?i)^-{2,}\s*original message\s*-{2,}$`)
	separatorRE       = regexp.MustCompile(`^(_{5,}|-{5,})$`)
	forwardMarkerRE   = regexp.MustCompile(`(?i)(-{2,}\s*forwarded message\s*-{2,}|^begin forwarded message:)`)
)

// TrimQuotes removes quoted history from a plain-text reply and keeps the
// new content. It cuts at the first "On … wrote:" attribution, Outlook
// "From:/Sent:" header block or "-----Original Message-----" line, then drops
// any remaining ">"-quoted lines. It may return "" when the text is entirely
// quoted.
func TrimQuotes(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if cut := quoteStart(lines); cut >= 0 {
		lines = lines[:cut]
	}

	kept := lines[:0]
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), ">") {
			continue
		}
		kept = append(kept, l)
	}

	// Drop trailing blank lines and separators left above the quote.
	for len(kept) > 0 {
		last := strings.TrimSpace(kept[len(kept)-1])
		if last == "" || separatorRE.MatchString(last) {
			kept = kept[:len(kept)-1]
			continue
		}
		break
	}
	return normalize(strings.Join(kept, "\n"))
}

// quoteStart returns the index of the first line of quoted history, or -1.
func quoteStart(lines []string) int {
	for i := range lines {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if originalMessageRE.MatchString(line) {
			return i
		}
		if isAttribution(lines, i) {
			return i
		}
		if isOutlookHeader(lines, i) && !afterForwardMarker(lines, i) {
			return i
		}
	}
	return -1
}

func isAttribution(lines []string, i int) bool {
	first := strings.TrimSpace(strings.TrimLeft(lines[i], "> "))
	if first == "" {
		return false
	}
	joined := first
	for j := i; j < len(lines) && j < i+3; j++ {
		if j > i {
			next := strings.TrimSpace(lines[j])
			if next == "" {
				return false
			}
			joined += " " + next
		}
		// Real attributions carry a date or an address; this keeps prose
		// such as "On reflection, here is what I wrote:" intact.
		if attributionRE.MatchString(joined) && strings.ContainsAny(joined, "0123456789@") {
			return true
		}
	}
	return false
}

// isOutlookHeader matches a "From:" line followed within a few lines by a
// "Sent:" (or "Date:") line and a "To:" or "Subject:" line.
func isOutlookHeader(lines []string, i int) bool {
	if !outlookFromRE.MatchString(strings.TrimSpace(lines[i])) {
		return false
	}
	var sent, toSubj bool
	for j := i + 1; j < len(lines) && j <= i+5; j++ {
		l := strings.TrimSpace(lines[j])
		if outlookSentRE.MatchString(l) {
			sent = true
		}
		if outlookToSubjRE.MatchString(l) {
			toSubj = true
		}
	}
	return sent && toSubj
}

// afterForwardMarker reports whether the nearest non-blank line above i is a
// forwarded-message marker, in which case the header block is the forwarded
// content rather than quoted history.
func afterForwardMarker(lines []string, i int) bool {
	for j := i - 1; j >= 0; j-- {
		l := strings.TrimSpace(lines[j])
		if l == "" {
			continue
		}
		return forwardMarkerRE.MatchString(l)
	}
	return false
}

var blankRunRE = regexp.MustCompile(`\n{3,}`)

// normalize uses \n line endings, strips trailing spaces from each line,
// collapses runs of blank lines to one and trims the ends.
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t ")
	}
	s = strings.Join(lines, "\n")
	s = blankRunRE.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}
