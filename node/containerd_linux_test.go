//go:build linux

package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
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

// The program of the node starts the process, and nothing of the secrets is in the spec.
func TestStarterComesFirst(t *testing.T) {
	spec := &oci.Spec{Process: &specs.Process{Args: []string{"/app", "--serve"}}}
	container := ContainerSpec{Starter: "/opt/a4s", SecretMounts: []SecretMountSpec{
		{Source: "/s/db", Destination: "/run/db"},
		{Source: "/s/web", Destination: secretEnvDir + "/web"}, {Source: "/s/api", Destination: secretEnvDir + "/api"},
	}}
	if err := startWithSecrets(container)(t.Context(), nil, nil, spec); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/.a4s/start", "start-with-secrets", "web,api", "/app", "--serve"}; !slices.Equal(spec.Process.Args, want) {
		t.Fatalf("starts %q", spec.Process.Args)
	}
	mounts := bindMounts(ContainerSpec{Starter: "/opt/a4s",
		SecretMounts: []SecretMountSpec{{Source: "/s/web", Destination: secretEnvDir + "/web"}}})
	if len(mounts) != 2 || mounts[1].Source != "/opt/a4s" || mounts[1].Destination != "/.a4s/start" ||
		!slices.Contains(mounts[1].Options, "ro") || slices.Contains(mounts[1].Options, "noexec") ||
		!slices.Contains(mounts[0].Options, "noexec") {
		t.Fatalf("%+v", mounts)
	}
}

// Files somebody else put into a volume keep their owner, and a link is not followed out of
// it. Needs root, because giving files away does.
func TestVolumeGoesToTheUserOfTheProcess(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	owned, shared := filepath.Join(dir, "owned"), filepath.Join(dir, "shared")
	for _, path := range []string{filepath.Join(owned, "deep"), shared} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{outside, filepath.Join(owned, "deep", "file"), filepath.Join(owned, "foreign")} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink(outside, filepath.Join(owned, "link")),
		os.Chown(filepath.Join(owned, "foreign"), 77, 77)); err != nil {
		t.Fatal(err)
	}
	give := func(uid, gid uint32, container ContainerSpec) {
		t.Helper()
		container.VolumeMounts = []VolumeMountSpec{{Source: owned}, {Source: shared, Shared: true}}
		spec := &oci.Spec{Process: &specs.Process{User: specs.User{UID: uid, GID: gid}}}
		if err := giveVolumes(container)(t.Context(), nil, nil, spec); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, uid, gid uint32) {
		t.Helper()
		for path, id := range map[string][2]uint32{
			owned: {uid, gid}, filepath.Join(owned, "deep"): {uid, gid}, filepath.Join(owned, "deep", "file"): {uid, gid},
			filepath.Join(owned, "link"): {uid, gid}, filepath.Join(owned, "foreign"): {77, 77}, outside: {0, 0}, shared: {0, 0},
		} {
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if stat := info.Sys().(*syscall.Stat_t); stat.Uid != id[0] || stat.Gid != id[1] {
				t.Errorf("%s: %s belongs to %d:%d, not %v", when, path, stat.Uid, stat.Gid, id)
			}
		}
	}
	give(999, 998, ContainerSpec{})
	want("first", 999, 998)
	// An interrupted change leaves the top for last, and is finished the next time.
	if err := os.Chown(filepath.Join(owned, "deep"), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	give(1000, 1000, ContainerSpec{})
	want("another user", 1000, 1000)
	give(0, 0, ContainerSpec{UserNamespace: true, HostUIDBase: 100000, UIDMapSize: 65536})
	want("root of a user namespace", 100000, 100000)
}

// What an image has in /run is there when it starts, and the mounts that containers do
// need are not lost with it.
func TestContainerSeesTheRunDirectoryOfItsImage(t *testing.T) {
	spec, err := oci.GenerateSpec(namespaces.WithNamespace(t.Context(), "a4s"), nil, &containers.Container{ID: "db-0"},
		plainOpts(ContainerSpec{ID: "db-0"})...)
	if err != nil {
		t.Fatal(err)
	}
	var mounted []string
	for _, mount := range spec.Mounts {
		mounted = append(mounted, mount.Destination)
	}
	if slices.Contains(mounted, "/run") || !slices.Contains(mounted, "/dev/shm") || !slices.Contains(mounted, "/proc") {
		t.Fatalf("mounted are %v", mounted)
	}
}

// A database opens more files than containerd's default allows, and nothing inside of a
// container can raise the upper limit.
func TestAProcessMayOpenManyFiles(t *testing.T) {
	spec := &oci.Spec{Process: &specs.Process{Rlimits: []specs.POSIXRlimit{
		{Type: "RLIMIT_NOFILE", Soft: 1024, Hard: 1024}, {Type: "RLIMIT_CORE"},
	}}}
	if err := withOpenFiles(context.Background(), nil, &containers.Container{}, spec); err != nil {
		t.Fatal(err)
	}
	limits := make(map[string]specs.POSIXRlimit)
	for _, limit := range spec.Process.Rlimits {
		if _, twice := limits[limit.Type]; twice {
			t.Errorf("%s is there twice, and runc refuses that", limit.Type)
		}
		limits[limit.Type] = limit
	}
	if got := limits["RLIMIT_NOFILE"]; got.Soft != 1024 || got.Hard != 524288 {
		t.Errorf("open files: %+v", got)
	}
	if _, kept := limits["RLIMIT_CORE"]; !kept {
		t.Error("another limit is gone")
	}

	made, err := oci.GenerateSpec(namespaces.WithNamespace(t.Context(), "a4s"), nil, &containers.Container{ID: "db-0"},
		plainOpts(ContainerSpec{ID: "db-0"})...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(made.Process.Rlimits, func(limit specs.POSIXRlimit) bool {
		return limit.Type == "RLIMIT_NOFILE" && limit.Hard == 524288
	}) {
		t.Errorf("a container gets %+v", made.Process.Rlimits)
	}
}
