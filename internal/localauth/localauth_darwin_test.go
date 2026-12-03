//go:build darwin && cgo

package localauth

import (
	"errors"
	"testing"
)

func TestMapError(t *testing.T) {
	for _, tc := range []struct {
		code int
		want error
	}{
		{laAuthenticationFailed, ErrDenied},
		{laBiometryLockout, ErrDenied},
		{laUserCancel, ErrCanceled},
		{laSystemCancel, ErrCanceled},
		{laAppCancel, ErrCanceled},
		{laUserFallback, ErrCanceled},
		{laNotInteractive, ErrNoUI},
		{laPasscodeNotSet, ErrUnavailable},
		{-9999, ErrUnavailable},
	} {
		if err := mapError(tc.code, 1, "x"); !errors.Is(err, tc.want) {
			t.Errorf("code %d: %v, want %v", tc.code, err, tc.want)
		}
	}
	if err := mapError(0, 1, ""); err != nil {
		t.Errorf("code 0: %v", err)
	}
	if err := mapError(laNotInteractive, 0, ""); !errors.Is(err, ErrNoUI) {
		t.Errorf("canEvaluate not interactive: %v", err)
	}
}
