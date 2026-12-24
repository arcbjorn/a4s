package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

const registryLogin = `{"username":"robot","password":"registry-pass-91"}`

type loginBroker map[string]string

func (b loginBroker) Fetch(_ context.Context, ref control.SecretRef) (SecretMaterial, error) {
	value, ok := b[ref.Name+"."+ref.Version]
	if !ok {
		return SecretMaterial{}, fmt.Errorf("secret %q is not available to this node", ref.Name)
	}
	return SecretMaterial{value: []byte(value)}, nil
}

func (loginBroker) Close() error { return nil }

func writeLogins(t *testing.T, document any) string {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "registries.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRegistryLogin(t *testing.T) {
	entry := func(secret, version string) map[string]string {
		return map[string]string{"secret": secret, "version": version}
	}
	path := writeLogins(t, map[string]any{
		"ghcr.io": entry("pull", "v1"), "docker.io": entry("pull", "v1"), "gone.example": entry("gone", "v1"),
		"bad.example": entry("bad", "v1"), "half.example": entry("half", "v1"), "unnamed.example": entry("", ""),
	})
	logins := &RegistryLogins{Path: path, Broker: loginBroker{
		"pull.v1": registryLogin, "bad.v1": "registry-pass-91", "half.v1": `{"username":"robot"}`,
	}}
	for _, test := range []struct{ host, user, denied string }{
		{"ghcr.io", "robot", ""},
		{"registry-1.docker.io", "robot", ""},
		{"public.example", "", ""},
		{"gone.example", "", "not available"},
		{"bad.example", "", "not a registry login"},
		{"half.example", "", "not a registry login"},
		{"unnamed.example", "", "must name a secret"},
	} {
		user, password, err := logins.Login(context.Background(), test.host)
		if test.denied != "" {
			if err == nil || !strings.Contains(err.Error(), test.denied) {
				t.Errorf("%s: want an error about %q, got %v", test.host, test.denied, err)
			} else if strings.Contains(err.Error(), "registry-pass") {
				t.Errorf("%s: the error repeats the password: %v", test.host, err)
			}
			continue
		}
		if err != nil || user != test.user || (password != "") != (test.user != "") {
			t.Errorf("%s: got user %q, a password %t, and %v", test.host, user, password != "", err)
		}
	}
}

// The file is read again on every pull, so a rotated login needs no restart.
func TestRegistryLoginFollowsItsFile(t *testing.T) {
	path := writeLogins(t, map[string]any{"ghcr.io": map[string]string{"secret": "pull", "version": "v1"}})
	logins := &RegistryLogins{Path: path, Broker: loginBroker{
		"pull.v1": registryLogin, "pull.v2": `{"username":"robot-2","password":"x"}`,
	}}
	if user, _, err := logins.Login(context.Background(), "ghcr.io"); err != nil || user != "robot" {
		t.Fatalf("got %q and %v", user, err)
	}
	if err := os.WriteFile(path, []byte(`{"ghcr.io":{"secret":"pull","version":"v2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if user, _, err := logins.Login(context.Background(), "ghcr.io"); err != nil || user != "robot-2" {
		t.Fatalf("got %q and %v after the change", user, err)
	}
}

func TestRegistryLoginWithoutItsParts(t *testing.T) {
	ctx := context.Background()
	var none *RegistryLogins
	if user, _, err := none.Login(ctx, "ghcr.io"); err != nil || user != "" {
		t.Fatalf("a node without logins must pull anonymously, got %q and %v", user, err)
	}
	if _, _, err := (&RegistryLogins{Path: "/nonexistent/registries.json"}).Login(ctx, "ghcr.io"); err == nil {
		t.Error("a configured file that is missing went unnoticed")
	}
	path := writeLogins(t, map[string]any{"ghcr.io": map[string]string{"secret": "pull", "version": "v1"}})
	if _, _, err := (&RegistryLogins{Path: path}).Login(ctx, "ghcr.io"); err == nil || !strings.Contains(err.Error(), "identity key") {
		t.Errorf("a login nobody can open went unnoticed: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"ghcr.io":{"username":"robot"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&RegistryLogins{Path: path}).Login(ctx, "ghcr.io"); err == nil {
		t.Error("a login written into the file itself was accepted")
	}
}
