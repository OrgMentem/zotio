// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cliutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

// localWriteKeysFileName holds the write keys that Zotero desktop granted, one
// per Zotero database. It is a file of its own because an older zotio rewrites
// credentials.toml from the fields it knows and would drop them.
const localWriteKeysFileName = "local-write-keys.toml"

type localWriteKeys struct {
	Keys map[string]string `toml:"keys"`
}

// LocalWriteKeysPath is the file that holds the local write keys.
func LocalWriteKeysPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, localWriteKeysFileName), nil
}

// LoadLocalWriteKeys returns the stored keys by Zotero server ID. A missing
// file is an empty set; an unreadable one is an error, because saving over it
// would lose the keys of other databases.
func LoadLocalWriteKeys() (map[string]string, error) {
	path, err := LocalWriteKeysPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading local write keys: %w", err)
	}
	var stored localWriteKeys
	if err := UnmarshalTOML(data, &stored); err != nil {
		return nil, fmt.Errorf("parsing local write keys in %s: %w", path, err)
	}
	if stored.Keys == nil {
		stored.Keys = map[string]string{}
	}
	return stored.Keys, nil
}

// SaveLocalWriteKey stores the key of one Zotero database and keeps the others.
func SaveLocalWriteKey(serverID, key string) error {
	keys, err := LoadLocalWriteKeys()
	if err != nil {
		return err
	}
	path, err := LocalWriteKeysPath()
	if err != nil {
		return err
	}
	keys[serverID] = key
	data, err := toml.Marshal(localWriteKeys{Keys: keys})
	if err != nil {
		return fmt.Errorf("marshaling local write keys: %w", err)
	}
	return AtomicWritePrivateFile(path, data, 0o600, 0o700)
}

// RemoveLocalWriteKeys deletes every stored local write key.
func RemoveLocalWriteKeys() error {
	path, err := LocalWriteKeysPath()
	if err != nil {
		return err
	}
	return removeSecretFile(path)
}
