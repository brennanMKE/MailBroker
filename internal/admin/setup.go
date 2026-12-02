package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"math/big"
	"strings"
	"sync"
)

// setupAlphabet avoids look-alike characters (0/O, 1/I/L).
const setupAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// maxSetupFailures wrong codes invalidate the setup code until restart.
const maxSetupFailures = 10

// setupCode is the one-time code that authorizes registering the first
// passkey. It lives only in memory: a restart with no passkey makes a new one.
type setupCode struct {
	mu       sync.Mutex
	code     string // "" when there is none
	failures int
}

func (s *setupCode) generate() error {
	var b strings.Builder
	for i := 0; i < 16; i++ {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(setupAlphabet))))
		if err != nil {
			return err
		}
		b.WriteByte(setupAlphabet[n.Int64()])
	}
	s.mu.Lock()
	s.code, s.failures = b.String(), 0
	s.mu.Unlock()
	return nil
}

func (s *setupCode) current() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code, s.code != ""
}

// normalizeSetupCode accepts lower case, spaces and missing dashes.
func normalizeSetupCode(in string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(in) {
		if strings.ContainsRune(setupAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// matchLocked compares in with the code, counting failures. s.mu must be held.
func (s *setupCode) matchLocked(in string) bool {
	if s.code == "" {
		return false
	}
	want := normalizeSetupCode(s.code)
	if subtle.ConstantTimeCompare([]byte(normalizeSetupCode(in)), []byte(want)) == 1 {
		return true
	}
	s.failures++
	if s.failures >= maxSetupFailures {
		s.code = ""
	}
	return false
}

// check reports whether in is the current code, without using it up.
func (s *setupCode) check(in string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matchLocked(in)
}

// consume runs register while holding the lock if in is the current code,
// and invalidates the code when register succeeds. Holding the lock means two
// concurrent registrations can't both use the code.
func (s *setupCode) consume(in string, register func() error) (matched bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matchLocked(in) {
		return false, nil
	}
	if err := register(); err != nil {
		return true, err
	}
	s.code = ""
	return true, nil
}

// invalidate drops the code (a passkey now exists).
func (s *setupCode) invalidate() {
	s.mu.Lock()
	s.code = ""
	s.mu.Unlock()
}
