package secrets

import (
	"errors"
	"fmt"
	"strings"
)

// imapPasswordPrefix starts the secret name of an IMAP account's password.
const imapPasswordPrefix = "imap-password/"

// IMAPPasswordName is the secret name for an IMAP account's app password:
// "imap-password/<email>", with the email trimmed and lower-cased.
func IMAPPasswordName(email string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	if e == "" {
		return "", errors.New("secrets: account email is empty")
	}
	return imapPasswordPrefix + e, nil
}

// SaveIMAPPassword stores an IMAP account's app password. The password is
// kept only here, never in the database, logs or pages.
func SaveIMAPPassword(s Store, email, password string) error {
	if password == "" {
		return errors.New("secrets: IMAP password is empty")
	}
	name, err := IMAPPasswordName(email)
	if err != nil {
		return err
	}
	return s.Set(name, []byte(password))
}

// LoadIMAPPassword returns an IMAP account's app password, or an error
// wrapping ErrNotFound if none is stored.
func LoadIMAPPassword(s Store, email string) (string, error) {
	name, err := IMAPPasswordName(email)
	if err != nil {
		return "", err
	}
	b, err := s.Get(name)
	if err != nil {
		return "", fmt.Errorf("secrets: load IMAP password for %s: %w", email, err)
	}
	return string(b), nil
}

// DeleteIMAPPassword removes an IMAP account's app password.
func DeleteIMAPPassword(s Store, email string) error {
	name, err := IMAPPasswordName(email)
	if err != nil {
		return err
	}
	return s.Delete(name)
}
