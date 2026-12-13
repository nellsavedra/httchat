package client

import (
	"errors"

	"github.com/zalando/go-keyring"
)

const keyringService = "httchat"

// TokenStore keeps the session of a profile on a server in the system keychain.
// The address is part of the key so that a token is never sent to another
// server.
type TokenStore struct{ account string }

func NewTokenStore(server, profile string) TokenStore {
	return TokenStore{account: server + "#" + profile}
}

// Load returns "" if there is no saved session.
func (t TokenStore) Load() (string, error) {
	token, err := keyring.Get(keyringService, t.account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", nil
	}
	return token, err
}

func (t TokenStore) Save(token string) error {
	return keyring.Set(keyringService, t.account, token)
}

func (t TokenStore) Delete() error {
	err := keyring.Delete(keyringService, t.account)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}
