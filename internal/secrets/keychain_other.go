//go:build !darwin

package secrets

// Keychain is unavailable off macOS: every call returns ErrUnsupported.
type Keychain struct{}

// NewKeychain returns a store whose methods all fail with ErrUnsupported.
func NewKeychain(service string) *Keychain { return &Keychain{} }

func (*Keychain) Get(string) ([]byte, error) { return nil, ErrUnsupported }
func (*Keychain) Set(string, []byte) error   { return ErrUnsupported }
func (*Keychain) Delete(string) error        { return ErrUnsupported }
