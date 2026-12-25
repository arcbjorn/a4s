package node

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/arcbjorn/a4s/control"
)

// fakeRegistry has one repository, team/app. It wants a login, hands out the list of
// tags in pages of two, and forgets a manifest that is deleted from it.
type fakeRegistry struct {
	manifests map[string][]byte // by digest
	types     map[string]string
	tags      map[string]string
	names     []string
	next      string // where the list goes on, instead of here
	asked     []string
}

func newFakeRegistry(t *testing.T) (*fakeRegistry, *RegistryImages, string) {
	t.Helper()
	f := &fakeRegistry{manifests: map[string][]byte{}, types: map[string]string{}, tags: map[string]string{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")
	path := writeLogins(t, map[string]any{host: map[string]string{"secret": "pull", "version": "v1"}})
	images := &RegistryImages{
		Logins:  &RegistryLogins{Path: path, Broker: loginBroker{"pull.v1": registryLogin}},
		options: []docker.RegistryOpt{docker.WithPlainHTTP(docker.MatchLocalhost)},
	}
	return f, images, host + "/team/app"
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if user, password, ok := r.BasicAuth(); !ok || user != "robot" || password != "registry-pass-91" {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.asked = append(f.asked, r.Method+" "+r.URL.Path)
	if r.URL.Path == "/v2/team/app/tags/list" {
		start := 0
		fmt.Sscan(r.URL.Query().Get("last"), &start)
		end := min(start+2, len(f.names))
		if end < len(f.names) {
			next := f.next
			if next == "" {
				next = fmt.Sprintf("/v2/team/app/tags/list?n=2&last=%d", end)
			}
			w.Header().Set("Link", "<"+next+`>; rel="next"`)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "team/app", "tags": f.names[start:end]})
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/v2/team/app/manifests/")
	if tagged, held := f.tags[name]; held {
		name = tagged
	}
	raw, held := f.manifests[name]
	if !ok || !held {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", f.types[name])
	w.Header().Set("Docker-Content-Digest", name)
	w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
	if r.Method == http.MethodGet {
		_, _ = w.Write(raw)
	}
}

func (f *fakeRegistry) put(t *testing.T, kind string, document any) ocispec.Descriptor {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	sum := digest.FromBytes(raw)
	f.manifests[sum.String()], f.types[sum.String()] = raw, kind
	return ocispec.Descriptor{MediaType: kind, Digest: sum, Size: int64(len(raw))}
}

func (f *fakeRegistry) tag(name string, image ocispec.Descriptor) {
	f.tags[name] = image.Digest.String()
	f.names = append(f.names, name)
}

func (f *fakeRegistry) manifest(t *testing.T, note string) ocispec.Descriptor {
	t.Helper()
	return f.put(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config:      ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.FromString(note), Size: 2},
		Layers:      []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("layer " + note), Size: 3}},
		Annotations: map[string]string{"note": note},
	})
}

// index lists one manifest for each machine, and a statement about the build that is
// for none.
func (f *fakeRegistry) index(t *testing.T, note string, machines ...string) (ocispec.Descriptor, []ocispec.Descriptor) {
	t.Helper()
	var entries []ocispec.Descriptor
	for _, machine := range append(machines, "unknown") {
		entry := f.manifest(t, note+" "+machine)
		entry.Platform = &ocispec.Platform{OS: runtime.GOOS, Architecture: machine}
		if machine == "unknown" {
			entry.Platform.OS = "unknown"
		}
		entries = append(entries, entry)
	}
	return f.put(t, ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: entries,
	}), entries
}

func foreignMachine() string {
	if runtime.GOARCH == "s390x" {
		return "ppc64le"
	}
	return "s390x"
}

const runs = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func TestLookupFollowsATagAndVersions(t *testing.T) {
	registry, images, repository := newFakeRegistry(t)
	single := registry.manifest(t, "single")
	many, _ := registry.index(t, "many", foreignMachine(), runtime.GOARCH)
	registry.tag("latest", many)
	registry.tag("v1.0.0", single)
	registry.tag("v1.2.0", many)
	registry.tag("sha-1", single)
	registry.tag("v2.0.0", single)

	for _, test := range []struct {
		update control.ImageUpdate
		want   control.ResolvedImage
		wrong  string
	}{
		{update: control.ImageUpdate{Tag: "latest"}, want: control.ResolvedImage{Digest: many.Digest.String(), Tag: "latest"}},
		{update: control.ImageUpdate{Tag: "sha-1"}, want: control.ResolvedImage{Digest: single.Digest.String(), Tag: "sha-1"}},
		{update: control.ImageUpdate{Versions: "1"}, want: control.ResolvedImage{Digest: many.Digest.String(), Tag: "v1.2.0"}},
		{update: control.ImageUpdate{Versions: "*"}, want: control.ResolvedImage{Digest: single.Digest.String(), Tag: "v2.0.0"}},
		{update: control.ImageUpdate{Versions: "3"}, wrong: "no release"},
		{update: control.ImageUpdate{Tag: "gone"}, wrong: "not found"},
	} {
		got, err := images.Lookup(context.Background(), repository+"@"+runs, test.update)
		if test.wrong != "" {
			if err == nil || !strings.Contains(err.Error(), test.wrong) {
				t.Errorf("%+v: want an error about %q, got %v", test.update, test.wrong, err)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Errorf("%+v: got %+v and %v, want %+v", test.update, got, err, test.want)
		}
	}
}

// GitHub's registry once lost the manifests behind an index, and went on listing the tag.
// Nothing that runs may be replaced by an image like that.
func TestLookupRefusesAnImageThatCannotRunHere(t *testing.T) {
	for name, test := range map[string]struct {
		publish func(*fakeRegistry) ocispec.Descriptor
		wrong   string
	}{
		"a part is lost": {func(f *fakeRegistry) ocispec.Descriptor {
			image, parts := f.index(t, "lost", runtime.GOARCH)
			delete(f.manifests, parts[0].Digest.String())
			return image
		}, "does not have"},
		"another machine": {func(f *fakeRegistry) ocispec.Descriptor {
			image, _ := f.index(t, "other", foreignMachine())
			return image
		}, "this kind of machine"},
		"something else": {func(f *fakeRegistry) ocispec.Descriptor {
			return f.put(t, "application/vnd.example.chart+json", map[string]string{"a": "b"})
		}, "is not an image"},
		"nothing in it": {func(f *fakeRegistry) ocispec.Descriptor {
			return f.put(t, ocispec.MediaTypeImageManifest, map[string]any{"schemaVersion": 2})
		}, "nothing to run"},
		"another content": {func(f *fakeRegistry) ocispec.Descriptor {
			image := f.manifest(t, "swapped")
			f.manifests[image.Digest.String()] = f.manifests[f.manifest(t, "evil").Digest.String()]
			return image
		}, "instead of"},
	} {
		t.Run(name, func(t *testing.T) {
			registry, images, repository := newFakeRegistry(t)
			image := test.publish(registry)
			registry.tag("latest", image)
			_, err := images.Lookup(context.Background(), repository+"@"+runs, control.ImageUpdate{Tag: "latest"})
			if err == nil || !strings.Contains(err.Error(), test.wrong) {
				t.Fatalf("want an error about %q, got %v", test.wrong, err)
			}
			// What runs already was fetched once and is not judged again.
			if _, err := images.Lookup(context.Background(), repository+"@"+image.Digest.String(), control.ImageUpdate{Tag: "latest"}); err != nil {
				t.Fatalf("about the image that runs: %v", err)
			}
		})
	}
}

func TestLookupKeepsTheLoginToItself(t *testing.T) {
	registry, images, repository := newFakeRegistry(t)
	registry.tag("v1.0.0", registry.manifest(t, "a"))
	registry.tag("v1.1.0", registry.manifest(t, "b"))
	registry.tag("v1.2.0", registry.manifest(t, "c"))
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	registry.next = elsewhere.URL + "/v2/team/app/tags/list"
	_, err := images.Lookup(context.Background(), repository+"@"+runs, control.ImageUpdate{Versions: "1"})
	if err == nil || !strings.Contains(err.Error(), "another host") || reached {
		t.Fatalf("got %v, asked elsewhere: %v", err, reached)
	}
	registry.next = ""
	images.Logins.Broker = loginBroker{"pull.v1": `{"username":"robot","password":"old-pass-17"}`}
	for _, update := range []control.ImageUpdate{{Versions: "1"}, {Tag: "v1.0.0"}} {
		_, err := images.Lookup(context.Background(), repository+"@"+runs, update)
		if err == nil || strings.Contains(err.Error(), "old-pass") {
			t.Errorf("with a wrong login: %v", err)
		}
	}
}

func TestLookupEndsWithAnEndlessList(t *testing.T) {
	registry, images, repository := newFakeRegistry(t)
	for n := range 3 {
		registry.tag(fmt.Sprintf("v1.0.%d", n), registry.manifest(t, fmt.Sprint(n)))
	}
	registry.next = "/v2/team/app/tags/list?n=2"
	_, err := images.Lookup(context.Background(), repository+"@"+runs, control.ImageUpdate{Versions: "1"})
	if err == nil || !strings.Contains(err.Error(), "pages") || len(registry.asked) > maxTagPages+1 {
		t.Fatalf("asked %d times, %v", len(registry.asked), err)
	}
	if lookupLimit >= answerLimit(control.ActionLookupImage) ||
		answerLimit(control.ActionLookupImage) != answerLimit(control.ActionProbeReadiness) {
		t.Fatal("the server gives up before the node does, which ends the session")
	}
}

type fixedImages struct {
	mu    sync.Mutex
	found control.ResolvedImage
	err   error
	asked int
}

func (f *fixedImages) Lookup(context.Context, string, control.ImageUpdate) (control.ResolvedImage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	return f.found, f.err
}

func (f *fixedImages) times() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func imageObserver(t *testing.T, images ImageLookup) *RegistryObserver {
	t.Helper()
	fixture := newEnrollFixture(t)
	fixture.dispatcher.Images, fixture.dispatcher.IdentityKey = images, fixture.nodeKey
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); fixture.stop() })
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	observer := NewRegistryObserver(fixture.registry, "control-1", fixture.serverKey)
	observer.NodeKeys = map[string]ed25519.PublicKey{"base": fixture.nodeKey.Public().(ed25519.PublicKey)}
	observer.RequireAttestation = true
	return observer
}

// The server gets the answer over the same signed session as everything else, asks
// again instead of remembering, and hears why when there is none.
func TestServerLooksUpAnImageThroughANode(t *testing.T) {
	images := &fixedImages{found: control.ResolvedImage{Digest: runs, Tag: "latest"}}
	observer := imageObserver(t, images)
	goal := control.Goal{ID: "web", Workload: control.WorkloadSpec{Name: "web", Image: "registry.example/web@" + runs},
		Update: &control.ImageUpdate{Tag: "latest"}}
	for range 2 {
		got, err := observer.LookupImage("base", goal)
		if err != nil || got != images.found {
			t.Fatalf("got %+v and %v", got, err)
		}
	}
	if images.times() != 2 {
		t.Fatalf("the node asked %d times", images.times())
	}
	images.mu.Lock()
	images.err = fmt.Errorf("the registry is on fire")
	images.mu.Unlock()
	if _, err := observer.LookupImage("base", goal); err == nil || !strings.Contains(err.Error(), "on fire") {
		t.Fatalf("got %v", err)
	}
	goal.Update = &control.ImageUpdate{Tag: "latest", Versions: "1"}
	if _, err := observer.LookupImage("base", goal); err == nil || images.times() != 3 {
		t.Fatalf("a rule that is none was followed: %v", err)
	}
	if _, err := observer.LookupImage("elsewhere", goal); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("got %v", err)
	}
	goal.Update = &control.ImageUpdate{Tag: "latest"}
	if _, err := imageObserver(t, nil).LookupImage("base", goal); err == nil || !strings.Contains(err.Error(), "asks no registries") {
		t.Fatalf("a node without it: %v", err)
	}
}
