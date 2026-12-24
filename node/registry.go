package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/arcbjorn/a4s/control"
)

// RegistryLogins finds the login for a private image registry.
//
// It belongs to the node, not to a goal. A goal names an image and nothing
// else, so the right to pull is never written into the log, never passes an
// agent, and cannot be borrowed by another workload.
//
// The file maps a registry host to a sealed secret on this node:
//
//	{"ghcr.io": {"secret": "ghcr-pull", "version": "v1"}}
//
// and the secret's content is {"username": "...", "password": "..."}. The file
// is read on every pull, so a new version needs no restart.
type RegistryLogins struct {
	Path   string
	Broker SecretBroker
}

// Login returns the user name and password for a registry host. A host the file
// does not name is pulled from anonymously. One it does name, and whose secret
// cannot be read, is an error: falling back to an anonymous pull would report a
// broken login as an image that does not exist.
func (l *RegistryLogins) Login(ctx context.Context, host string) (username, password string, err error) {
	if l == nil || l.Path == "" {
		return "", "", nil
	}
	raw, err := os.ReadFile(l.Path)
	if err != nil {
		return "", "", fmt.Errorf("read registry logins: %w", err)
	}
	var logins map[string]struct {
		Secret  string `json:"secret"`
		Version string `json:"version"`
	}
	if err := decodeStrict(raw, &logins); err != nil {
		// The file holds no secret, so its problem can be named.
		return "", "", fmt.Errorf("decode registry logins: %w", err)
	}
	// Docker Hub answers under another name than the one images are written with.
	if host == "registry-1.docker.io" {
		host = "docker.io"
	}
	login, ok := logins[host]
	if !ok {
		return "", "", nil
	}
	if login.Secret == "" || login.Version == "" {
		return "", "", fmt.Errorf("the login for registry %q must name a secret and a version", host)
	}
	if l.Broker == nil {
		return "", "", fmt.Errorf("the login for registry %q is a secret, and this node has no identity key to open it", host)
	}
	material, err := l.Broker.Fetch(ctx, control.SecretRef{Name: login.Secret, Version: login.Version})
	if err != nil {
		return "", "", fmt.Errorf("login for registry %q: %w", host, err)
	}
	var credentials struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeStrict(material.Bytes(), &credentials); err != nil ||
		credentials.Username == "" || credentials.Password == "" {
		// Without the decoder's words: they can quote the material.
		return "", "", fmt.Errorf("secret %q version %q is not a registry login with a username and a password",
			login.Secret, login.Version)
	}
	return credentials.Username, credentials.Password, nil
}

func decodeStrict(raw []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the document")
	}
	return nil
}
