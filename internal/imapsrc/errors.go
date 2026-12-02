package imapsrc

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// Errors the caller can act on. Errors returned by this package wrap one of
// these when the cause is known, so test them with errors.Is.
var (
	// ErrAuth means the server rejected the username or app password. The
	// account needs reconnecting with a new password; retrying won't help.
	ErrAuth = errors.New("IMAP login failed: check the username and app password, then reconnect the account")

	// ErrConnection means the server could not be reached, TLS failed, or
	// the connection dropped. Retrying later may help.
	ErrConnection = errors.New("IMAP connection failed")

	// ErrThrottled means the server asked us to slow down (too many
	// connections, bandwidth or command limits). Retry with backoff.
	ErrThrottled = errors.New("IMAP server is throttling requests: retry later")
)

// throttleCodes are response codes servers use for temporary limits
// (RFC 5530: LIMIT, UNAVAILABLE, INUSE; THROTTLED is used by some servers).
var throttleCodes = map[imap.ResponseCode]bool{
	imap.ResponseCodeLimit:       true,
	imap.ResponseCodeUnavailable: true,
	imap.ResponseCodeInUse:       true,
	"THROTTLED":                  true,
}

// throttleTexts are lower-case fragments of server text that mean the same
// when no response code is sent. Gmail, for example, answers with
// "[ALERT] Too many simultaneous connections" or "Account exceeded command or
// bandwidth limits".
var throttleTexts = []string{
	"too many simultaneous",
	"too many connections",
	"bandwidth limit",
	"command or bandwidth",
	"throttl",
	"rate limit",
	"try again later",
}

func isThrottle(ie *imap.Error) bool {
	if throttleCodes[ie.Code] {
		return true
	}
	text := strings.ToLower(ie.Text)
	for _, t := range throttleTexts {
		if strings.Contains(text, t) {
			return true
		}
	}
	return false
}

func isClassified(err error) bool {
	return errors.Is(err, ErrAuth) || errors.Is(err, ErrConnection) || errors.Is(err, ErrThrottled)
}

// classify wraps err in one of the package's sentinel errors when its cause
// is recognized. Other server errors (e.g. a mailbox that doesn't exist) are
// returned unchanged.
func classify(err error) error {
	if err == nil || isClassified(err) {
		return err
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		if isThrottle(ie) {
			return fmt.Errorf("%w: %v", ErrThrottled, err)
		}
		return err
	}
	if isConnErr(err) {
		return fmt.Errorf("%w: %v", ErrConnection, err)
	}
	return err
}

// classifyAuth is classify for the login step, where any NO or BAD reply
// (other than throttling) means the credentials were refused.
func classifyAuth(err error) error {
	if err == nil || isClassified(err) {
		return err
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		if isThrottle(ie) {
			return fmt.Errorf("%w: %v", ErrThrottled, err)
		}
		return fmt.Errorf("%w: %v", ErrAuth, err)
	}
	return classify(err)
}

func isConnErr(err error) bool {
	var (
		netErr       net.Error
		opErr        *net.OpError
		recordErr    tls.RecordHeaderError
		certErr      *tls.CertificateVerificationError
		unknownAuth  x509.UnknownAuthorityError
		hostnameErr  x509.HostnameError
		certInvalid  x509.CertificateInvalidError
		alertErr     tls.AlertError
		echRejectErr *tls.ECHRejectionError
	)
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		return true
	case errors.As(err, &netErr), errors.As(err, &opErr),
		errors.As(err, &recordErr), errors.As(err, &certErr),
		errors.As(err, &unknownAuth), errors.As(err, &hostnameErr),
		errors.As(err, &certInvalid), errors.As(err, &alertErr),
		errors.As(err, &echRejectErr):
		return true
	}
	return false
}
