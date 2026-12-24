//go:build linux

package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/remotes/docker"
)

// A file declared inside a volume has to be mounted after the volume.
func TestBindMountsPutOuterPathsFirst(t *testing.T) {
	mounts := bindMounts(ContainerSpec{
		FileMounts:   []FileMountSpec{{Source: "/f/0", Destination: "/data/conf/app.yaml"}, {Source: "/f/1", Destination: "/etc/hosts"}},
		SecretMounts: []SecretMountSpec{{Source: "/s/db", Destination: "/data/secret"}},
		VolumeMounts: []VolumeMountSpec{{Source: "/v/data", Destination: "/data"}, {Source: "/v/ro", Destination: "/ro", ReadOnly: true}},
	})
	var order []string
	for _, mount := range mounts {
		order = append(order, mount.Destination)
		writable := slices.Contains(mount.Options, "rw")
		if writable != (mount.Destination == "/data") {
			t.Errorf("%s has options %q", mount.Destination, mount.Options)
		}
		for _, option := range []string{"nosuid", "nodev"} {
			if !slices.Contains(mount.Options, option) {
				t.Errorf("%s lacks %s", mount.Destination, option)
			}
		}
	}
	if want := []string{"/data", "/data/conf/app.yaml", "/data/secret", "/etc/hosts", "/ro"}; !slices.Equal(order, want) {
		t.Fatalf("mounted in order %q, want %q", order, want)
	}
}

func TestPrivateRegistryLogin(t *testing.T) {
	const digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != "robot" || password != "registry-pass-91" {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	path := writeLogins(t, map[string]any{host: map[string]string{"secret": "pull", "version": "v1"}})

	resolve := func(logins *RegistryLogins) error {
		_, descriptor, err := registryResolver(context.Background(), logins, docker.WithPlainHTTP(docker.MatchLocalhost)).
			Resolve(context.Background(), host+"/team/app@"+digest)
		if err == nil && descriptor.Digest.String() != digest {
			t.Errorf("resolved to %s", descriptor.Digest)
		}
		return err
	}
	if err := resolve(&RegistryLogins{Path: path, Broker: loginBroker{"pull.v1": registryLogin}}); err != nil {
		t.Errorf("pull with a login: %v", err)
	}
	for name, logins := range map[string]*RegistryLogins{
		"no login":    nil,
		"wrong login": {Path: path, Broker: loginBroker{"pull.v1": `{"username":"robot","password":"old-pass-17"}`}},
		"lost secret": {Path: path, Broker: loginBroker{}},
	} {
		err := resolve(logins)
		if err == nil {
			t.Errorf("%s: the pull worked", name)
		} else if strings.Contains(err.Error(), "old-pass") {
			t.Errorf("%s: the error repeats the password: %v", name, err)
		}
	}
}
