package gmailsrc

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestListSendAs(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/settings/sendAs" {
			t.Errorf("path %s", r.URL.Path)
		}
		writeJSON(w, map[string]any{"sendAs": []map[string]any{
			{"sendAsEmail": "me@x.com", "isPrimary": true},
			{"sendAsEmail": "alias@x.com", "verificationStatus": "accepted"},
			{"sendAsEmail": "pending@y.com", "verificationStatus": "pending"},
		}})
	})
	got, err := testClient(t, srv).ListSendAs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].SendAsEmail != "me@x.com" || !got[0].IsPrimary ||
		got[1].SendAsEmail != "alias@x.com" || got[1].VerificationStatus != "accepted" ||
		got[2].VerificationStatus != "pending" {
		t.Fatalf("send-as = %+v", got)
	}
}

func TestListSendAsPermissionDenied(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		gmailError(w, http.StatusForbidden, "insufficientPermissions")
	})
	_, err := testClient(t, srv).ListSendAs(context.Background())
	if !IsPermissionDenied(err) {
		t.Fatalf("IsPermissionDenied(%v) = false", err)
	}
}

func TestIsPermissionDeniedExcludesRateLimits(t *testing.T) {
	shortRetry(t)
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		gmailError(w, http.StatusForbidden, "userRateLimitExceeded")
	})
	_, err := testClient(t, srv).ListSendAs(context.Background())
	if err == nil || IsPermissionDenied(err) {
		t.Fatalf("rate limit err = %v, want a non-permission error", err)
	}
	if IsPermissionDenied(errors.New("other")) {
		t.Fatal("plain error reported as permission denied")
	}
}
