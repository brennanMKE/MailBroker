package gmailsrc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/api/googleapi"
)

// ErrReauth means the refresh token stopped working. Apps in Google's
// "Testing" status lose consent after 7 days.
var ErrReauth = errors.New("Gmail authorization expired or was revoked: reconnect the account on the Accounts page of the web admin")

// retryBaseDelay is the first backoff delay; it doubles on each retry.
// Tests shorten it.
var retryBaseDelay = 500 * time.Millisecond

// call runs fn, retrying with exponential backoff when Gmail reports a rate
// limit (per-user quota is 6,000 units/minute; a metadata get costs 5).
func call(ctx context.Context, fn func() error) error {
	delay := retryBaseDelay
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "invalid_grant") {
			return fmt.Errorf("%w (%v)", ErrReauth, err)
		}
		if attempt >= 4 || !rateLimited(err) {
			return err
		}
		select {
		case <-time.After(delay):
			delay *= 2
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func rateLimited(err error) bool {
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return false
	}
	if ge.Code == http.StatusTooManyRequests {
		return true
	}
	if ge.Code == http.StatusForbidden {
		for _, e := range ge.Errors {
			if e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded" {
				return true
			}
		}
	}
	return false
}
