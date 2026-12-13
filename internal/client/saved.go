package client

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ServerStore remembers which server a profile uses, in a file with just its address.
type ServerStore struct{ path string }

func NewServerStore(profile string) (ServerStore, error) {
	dir, err := os.UserConfigDir()
	return ServerStore{filepath.Join(dir, "httchat", profile+".server")}, err
}

// Load returns "" if there is no saved server.
func (s ServerStore) Load() (string, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

func (s ServerStore) Save(server string) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(s.path, []byte(server+"\n"), 0o600)
}
