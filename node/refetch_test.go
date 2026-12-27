package node

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// bareBackend is a host that has lost its images.
type bareBackend struct {
	supervisedBackend
	mu     sync.Mutex
	images map[string]bool
	pulls  int
	fails  error
	gate   chan struct{}
	digest string
}

func (b *bareBackend) Create(ctx context.Context, spec ContainerSpec) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.images[spec.Image] {
		return false, &ImageMissing{Image: spec.Image}
	}
	return b.supervisedBackend.Create(ctx, spec)
}

func (b *bareBackend) Pull(_ context.Context, image string) (string, error) {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pulls++
	if b.fails != nil {
		return "", b.fails
	}
	if b.digest != "" {
		return b.digest, nil
	}
	b.images[image] = true
	_, digest, _ := strings.Cut(image, "@")
	return digest, nil
}

func (b *bareBackend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pulls
}

func newBareSupervisor(t *testing.T) (*Supervisor, *bareBackend, *[]control.Evidence) {
	t.Helper()
	supervisor, _, desired := newSupervisorFixture(t)
	backend := &bareBackend{images: map[string]bool{}, gate: make(chan struct{}),
		supervisedBackend: supervisedBackend{states: map[string]BackendState{}}}
	supervisor.Runtime = NewContainerRuntime(backend)
	said := &[]control.Evidence{}
	supervisor.Evidence = func(evidence control.Evidence) { *said = append(*said, evidence) }
	if err := desired.Record(DesiredAllocation{ID: "web-0", Workload: "web", Running: true,
		Image: "example.com/web@sha256:" + strings.Repeat("a", 64), Resources: control.Resources{CPUMillis: 10, MemoryMB: 16}}); err != nil {
		t.Fatal(err)
	}
	return supervisor, backend, said
}

func soon(t *testing.T, what string, is func() bool) {
	t.Helper()
	for range 500 {
		if is() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("not in time: %s", what)
}

// A host that was rebuilt has what it should run and not the images for it.
func TestAMissingImageComesBackByItself(t *testing.T) {
	supervisor, backend, said := newBareSupervisor(t)
	for range 10 {
		if _, err := supervisor.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(*said) != 0 || backend.starts != 0 {
		t.Fatalf("while it is fetched: %d starts, %+v", backend.starts, *said)
	}
	close(backend.gate)
	soon(t, "the copy runs", func() bool {
		if _, err := supervisor.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		return backend.starts == 1
	})
	if got := backend.count(); got != 1 {
		t.Errorf("it was fetched %d times", got)
	}
	if last := (*said)[len(*said)-1]; last.Kind != control.EvidenceAllocationRunning {
		t.Errorf("the last word is %+v", last)
	}
}

func TestAnImageThatCannotBeFetchedIsToldOnce(t *testing.T) {
	supervisor, backend, said := newBareSupervisor(t)
	backend.fails = errors.New("the registry does not have it")
	close(backend.gate)
	soon(t, "it is told", func() bool {
		if _, err := supervisor.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(*said) > 0
	})
	for range 20 {
		if _, err := supervisor.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(*said) != 1 || (*said)[0].Kind != control.EvidenceAllocationFailed || !strings.Contains((*said)[0].Observed["reason"], "does not have it") {
		t.Errorf("it said %+v", *said)
	}
	// The registry gets a pause, and no restart was used up.
	if got := backend.count(); got != 1 {
		t.Errorf("it was asked %d times", got)
	}
	if allowed, spent := supervisor.allowRestart("web-0", time.Now()); !allowed || spent {
		t.Error("the copy has no restart left")
	}
}

func TestAnotherImageIsNotTaken(t *testing.T) {
	supervisor, backend, said := newBareSupervisor(t)
	backend.digest = "sha256:" + strings.Repeat("b", 64)
	close(backend.gate)
	soon(t, "it is refused", func() bool {
		if _, err := supervisor.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(*said) > 0
	})
	if backend.starts != 0 || !strings.Contains((*said)[0].Observed["reason"], "under that name") {
		t.Errorf("%d starts, %+v", backend.starts, *said)
	}
}
