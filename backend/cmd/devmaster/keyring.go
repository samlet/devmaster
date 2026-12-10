package main

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/zalando/go-keyring"
)

const (
	keyringService = "devmaster"
	keyringUser    = "credentials"
)

func keyringEnabled() bool {
	return os.Getenv("DEVMASTER_NO_KEYRING") == ""
}

func keyringSave(value credentials) error {
	if !keyringEnabled() {
		return errors.New("keyring disabled")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return keyring.Set(keyringService, keyringUser, string(raw))
}

func keyringLoad() (credentials, error) {
	if !keyringEnabled() {
		return credentials{}, errors.New("keyring disabled")
	}
	raw, err := keyring.Get(keyringService, keyringUser)
	if err != nil {
		return credentials{}, err
	}
	var out credentials
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return credentials{}, err
	}
	return out, nil
}

func keyringDelete() error {
	if !keyringEnabled() {
		return nil
	}
	err := keyring.Delete(keyringService, keyringUser)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}
