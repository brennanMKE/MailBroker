package localauth

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestReasonRequired(t *testing.T) {
	if err := New().Authenticate(context.Background(), ""); err == nil {
		t.Fatal("Authenticate with no reason succeeded")
	}
}

// TestManualPrompt shows a real Touch ID or password prompt. It is skipped
// unless MAILBROKER_LOCALAUTH_MANUAL=1, and must be run by a person at the
// Mac:
//
//	MAILBROKER_LOCALAUTH_MANUAL=1 go test -run TestManualPrompt -v ./internal/localauth
func TestManualPrompt(t *testing.T) {
	if os.Getenv("MAILBROKER_LOCALAUTH_MANUAL") != "1" {
		t.Skip("set MAILBROKER_LOCALAUTH_MANUAL=1 to show a real prompt")
	}
	a := &Authenticator{Timeout: 30 * time.Second}
	err := a.Authenticate(context.Background(),
		"test the MailBroker login prompt. Approve or cancel; nothing is unlocked")
	t.Logf("Authenticate: %v", err)
}
