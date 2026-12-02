//go:build darwin

package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
)

// TestKeychainStore writes to the real login Keychain under a throwaway
// service name and deletes the item afterwards. Set MAILBROKER_KEYCHAIN_TEST=0
// to skip it (for example when the Keychain is locked and would prompt).
func TestKeychainStore(t *testing.T) {
	if os.Getenv("MAILBROKER_KEYCHAIN_TEST") == "0" {
		t.Skip("MAILBROKER_KEYCHAIN_TEST=0")
	}
	b := make([]byte, 6)
	rand.Read(b)
	service := "com.mailbroker.test-" + hex.EncodeToString(b)
	k := NewKeychain(service)
	t.Cleanup(func() {
		for _, n := range []string{"a", "missing", DatabaseKeyName} {
			k.Delete(n)
		}
	})

	exerciseStore(t, k)

	key, err := DatabaseKey(k)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DatabaseKey(k)
	if err != nil || string(again) != string(key) {
		t.Fatalf("DatabaseKey not persisted in Keychain: %v", err)
	}
}
