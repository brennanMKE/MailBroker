// Package localauth asks the person at this Mac to confirm an action with
// Touch ID, or with their Mac password when Touch ID isn't available, through
// macOS LocalAuthentication (LAPolicyDeviceOwnerAuthentication). The web
// admin uses it to log in (docs/design.md, "Trust boundary").
//
// The real implementation is darwin-only cgo (localauth_darwin.go). On other
// systems Authenticate always fails with ErrUnsupported. Tests use a fake
// (internal/admin/admintest) and never show a prompt.
//
// The prompt reads `"<process name>" is trying to <reason>.`, so a reason
// starts with a lowercase verb: "open the MailBroker admin".
package localauth

import (
	"context"
	"errors"
	"time"
)

// The errors Authenticate returns. Each wraps more detail (the
// LocalAuthentication error code and message) when there is any; test with
// errors.Is.
var (
	// ErrDenied: the person failed to authenticate (wrong finger or
	// password too many times).
	ErrDenied = errors.New("authentication failed")
	// ErrCanceled: the person, the system or the caller cancelled the
	// prompt, or it timed out.
	ErrCanceled = errors.New("authentication cancelled")
	// ErrNoUI: the prompt could not be shown, e.g. the process isn't in a
	// logged-in GUI (Aqua) session or interaction isn't allowed.
	ErrNoUI = errors.New("no user interface available for the Touch ID or password prompt")
	// ErrUnavailable: this Mac can't authenticate its owner (no password
	// set, LocalAuthentication unavailable).
	ErrUnavailable = errors.New("device owner authentication is unavailable")
	// ErrUnsupported: not macOS.
	ErrUnsupported = errors.New("admin login needs macOS (Touch ID or the Mac password through LocalAuthentication)")
)

// DefaultTimeout bounds one prompt when the caller's context has no earlier
// deadline. When it passes, the prompt is dismissed and Authenticate returns
// ErrCanceled.
const DefaultTimeout = 60 * time.Second

// Authenticator authenticates the device owner with Touch ID or the Mac
// password. The zero value is ready to use.
type Authenticator struct {
	// Timeout overrides DefaultTimeout.
	Timeout time.Duration
}

// New returns an Authenticator with the default timeout.
func New() *Authenticator { return &Authenticator{} }

// Authenticate shows the system prompt with reason and blocks until the
// person approves (nil), fails, cancels, or ctx ends.
func (a *Authenticator) Authenticate(ctx context.Context, reason string) error {
	if reason == "" {
		return errors.New("localauth: a reason is required")
	}
	timeout := DefaultTimeout
	if a != nil && a.Timeout > 0 {
		timeout = a.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return evaluate(ctx, reason)
}
