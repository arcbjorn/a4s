package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// settings are which server an operator talks to and as whom, so that not every command has
// to be told. Flags go before them. There is no secret in them, only where the key is.
type settings struct {
	Server      string `json:"server,omitempty"`
	KeyID       string `json:"key_id,omitempty"`
	OperatorKey string `json:"operator_key,omitempty"`
	Operator    string `json:"operator,omitempty"`
}

// settingsVariable names a file with settings, instead of the usual places.
const settingsVariable = "A4S_CONFIG"

// hostSettings is written by scripts/install.sh, for the operator of that host.
const hostSettings = "/etc/a4s/client.json"

func settingsFiles() []string {
	if named := os.Getenv(settingsVariable); named != "" {
		return []string{named}
	}
	var files []string
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".config", "a4s", "client.json"))
	}
	return append(files, hostSettings)
}

// loadSettings reads the first file there is. To have none is no mistake, unless one was named.
func loadSettings() (settings, error) {
	for _, name := range settingsFiles() {
		raw, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) && os.Getenv(settingsVariable) == "" {
			continue
		}
		if err != nil {
			return settings{}, fmt.Errorf("read client settings: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var found settings
		if err := decoder.Decode(&found); err != nil {
			return settings{}, fmt.Errorf("client settings in %s: %w", name, err)
		}
		// A key beside its settings can be moved together with them.
		if found.OperatorKey != "" && !filepath.IsAbs(found.OperatorKey) {
			found.OperatorKey = filepath.Join(filepath.Dir(name), found.OperatorKey)
		}
		return found, nil
	}
	return settings{}, nil
}
