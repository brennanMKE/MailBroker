//go:build darwin

package secrets

import (
	"errors"
	"fmt"

	"github.com/keybase/go-keychain"
)

// Keychain is a Store backed by generic passwords in the user's login
// Keychain. The secret name is the item's account attribute.
//
// Keychain access control is tied to the binary's code signature, so an
// unsigned build prompts again after every rebuild.
type Keychain struct {
	service string
}

// NewKeychain returns a Keychain store for service. Use Service in
// production; tests pass their own service name.
func NewKeychain(service string) *Keychain { return &Keychain{service: service} }

func (k *Keychain) query(name string) keychain.Item {
	q := keychain.NewItem()
	q.SetSecClass(keychain.SecClassGenericPassword)
	q.SetService(k.service)
	q.SetAccount(name)
	return q
}

func (k *Keychain) Get(name string) ([]byte, error) {
	q := k.query(name)
	q.SetMatchLimit(keychain.MatchLimitOne)
	q.SetReturnData(true)
	res, err := keychain.QueryItem(q)
	if err != nil {
		return nil, fmt.Errorf("secrets: Keychain read %q: %w", name, err)
	}
	if len(res) == 0 {
		return nil, ErrNotFound
	}
	return res[0].Data, nil
}

func (k *Keychain) Set(name string, value []byte) error {
	item := k.query(name)
	item.SetLabel(k.service + " " + name)
	item.SetSynchronizable(keychain.SynchronizableNo)
	item.SetData(value)
	err := keychain.AddItem(item)
	if errors.Is(err, keychain.ErrorDuplicateItem) {
		upd := keychain.NewItem()
		upd.SetData(value)
		err = keychain.UpdateItem(k.query(name), upd)
	}
	if err != nil {
		return fmt.Errorf("secrets: Keychain write %q: %w", name, err)
	}
	return nil
}

func (k *Keychain) Delete(name string) error {
	err := keychain.DeleteItem(k.query(name))
	if err != nil && !errors.Is(err, keychain.ErrorItemNotFound) {
		return fmt.Errorf("secrets: Keychain delete %q: %w", name, err)
	}
	return nil
}
