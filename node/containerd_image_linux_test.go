//go:build linux

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	introspectionapi "github.com/containerd/containerd/api/services/introspection/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/introspection"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// namedImages is what containerd has under which name.
type namedImages struct {
	images.Store
	held map[string]ocispec.Descriptor
}

func (n namedImages) Get(_ context.Context, name string) (images.Image, error) {
	target, ok := n.held[name]
	if !ok {
		return images.Image{}, errdefs.ErrNotFound
	}
	return images.Image{Name: name, Target: target}, nil
}

// unpackedLayers knows which file systems are there, by the digest of their layers.
type unpackedLayers struct {
	snapshots.Snapshotter
	held map[string]bool
}

func (u unpackedLayers) Stat(_ context.Context, key string) (snapshots.Info, error) {
	if !u.held[key] {
		return snapshots.Info{}, errdefs.ErrNotFound
	}
	return snapshots.Info{Kind: snapshots.KindCommitted, Name: key}, nil
}

// An image that is on the node is used without its registry, which may have lost it. One
// that is not there as a whole, or is another one under that name, is asked for.
func TestImageOnTheNodeNeedsNoRegistry(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "a4s")
	var asked atomic.Int32
	registry := httptest.NewUnstartedServer(http.NotFoundHandler())
	registry.Config.ErrorLog = log.New(io.Discard, "", 0)
	registry.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			asked.Add(1)
		}
	}
	registry.Start()
	defer registry.Close()
	repository := strings.TrimPrefix(registry.URL, "http://") + "/team/app"

	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(kind string, value any) ocispec.Descriptor {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		found := ocispec.Descriptor{MediaType: kind, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
		if err := content.WriteBlob(ctx, store, found.Digest.String(), bytes.NewReader(raw), found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	machine := ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH}
	layer := digest.FromString("a layer")
	image := func(name string, layers ...digest.Digest) ocispec.Descriptor {
		config := write(ocispec.MediaTypeImageConfig, ocispec.Image{Platform: machine, Author: name,
			RootFS: ocispec.RootFS{Type: "layers", DiffIDs: layers}})
		manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config}
		for _, one := range layers {
			// The layer itself is not stored: it was dropped after unpacking, or never came.
			manifest.Layers = append(manifest.Layers, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: one, Size: 7})
		}
		manifest.SchemaVersion = 2
		one := write(ocispec.MediaTypeImageManifest, manifest)
		one.Platform = &machine
		index := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{one}}
		index.SchemaVersion = 2
		return write(ocispec.MediaTypeImageIndex, index)
	}
	whole, halfway := image("whole", layer), image("halfway", digest.FromString("a layer that never came"))
	lost := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageIndex, Digest: digest.FromString("lost"), Size: 4}
	name := func(target ocispec.Descriptor) string { return repository + "@" + target.Digest.String() }
	other := repository + "@" + digest.FromString("other").String()

	client, err := containerd.New("", containerd.WithServices(
		containerd.WithImageStore(namedImages{held: map[string]ocispec.Descriptor{
			name(whole): whole, name(halfway): halfway, name(lost): lost, other: whole}}),
		containerd.WithContentStore(store),
		containerd.WithLeasesService(noLeases{}),
		containerd.WithIntrospectionService(testSnapshotter{}),
		containerd.WithSnapshotters(map[string]snapshots.Snapshotter{
			"test": unpackedLayers{held: map[string]bool{identity.ChainID([]digest.Digest{layer}).String(): true}}}),
	))
	if err != nil {
		t.Fatal(err)
	}
	backend := &containerdBackend{client: client, snapshotter: "test"}

	if got, err := backend.Pull(ctx, name(whole)); err != nil || got != whole.Digest.String() || asked.Load() != 0 {
		t.Errorf("an image that is there: %q, %v, and the registry was asked %d times", got, err, asked.Load())
	}
	for what, reference := range map[string]string{
		"an image that is not there":  repository + "@" + digest.FromString("nowhere").String(),
		"one without its content":     name(lost),
		"one whose layer never came":  name(halfway),
		"another one under that name": other,
	} {
		before := asked.Load()
		if got, err := backend.Pull(ctx, reference); err == nil || asked.Load() == before {
			t.Errorf("%s: %q, %v, and the registry was asked %d times", what, got, err, asked.Load()-before)
		}
	}
}

// noLeases keeps nothing from being cleaned up, which nothing here does.
type noLeases struct{ leases.Manager }

func (noLeases) Create(context.Context, ...leases.Opt) (leases.Lease, error) {
	return leases.Lease{ID: "test"}, nil
}
func (noLeases) Delete(context.Context, leases.Lease, ...leases.DeleteOpt) error { return nil }

// testSnapshotter tells the client that there is a snapshotter with nothing special to it.
type testSnapshotter struct{ introspection.Service }

func (testSnapshotter) Plugins(context.Context, ...string) (*introspectionapi.PluginsResponse, error) {
	return &introspectionapi.PluginsResponse{Plugins: []*introspectionapi.Plugin{{ID: "test"}}}, nil
}
