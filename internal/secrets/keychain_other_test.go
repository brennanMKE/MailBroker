//go:build !darwin

package secrets

import (
	"errors"
	"testing"
)

func TestKeychainUnsupported(t *testing.T) {
	if _, err := NewKeychain(Service).Get("x"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}
