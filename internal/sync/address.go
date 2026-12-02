package sync

import (
	"net/mail"
	"strings"
)

// AddressList splits an address header value (From, To or Cc) into its
// addresses. It uses RFC 5322 parsing and falls back to splitting on commas
// for headers net/mail rejects, so a malformed header still matches.
func AddressList(h string) []string {
	h = strings.TrimSpace(h)
	if h == "" {
		return nil
	}
	if list, err := mail.ParseAddressList(h); err == nil {
		out := make([]string, 0, len(list))
		for _, a := range list {
			out = append(out, a.Address)
		}
		return out
	}
	var out []string
	for _, part := range strings.Split(h, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
