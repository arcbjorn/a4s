package node

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// An image can be gone although the control plane was told that it is here: this host was
// rebuilt from an archive, which has no images in it, or somebody made room on the disk.
// History cannot know that, and a server that goes by it would never have it pulled again.
//
// So the node gets it back by itself. That needs nobody's permission a second time: what it
// starts was authorized with the digest of this image, and it is this one or none.

// ImageMissing says that a container cannot be built because its image is not on the node
// any more. It is being fetched in the meantime, so trying again later is all there is to do.
type ImageMissing struct {
	Image string
	// Failed counts the attempts to fetch it that failed, and Last is why the last one did.
	Failed int
	Last   error
}

func (e *ImageMissing) Error() string {
	if e.Last != nil {
		return fmt.Sprintf("image %s is not on this node any more, and fetching it failed: %v", e.Image, e.Last)
	}
	return fmt.Sprintf("image %s is not on this node any more, and is being fetched", e.Image)
}

const (
	// refetchLimit is for a large image over a slow line.
	refetchLimit = time.Hour
	// refetchPause is how long a registry is left alone after it failed. It doubles with
	// every failure, up to the longest.
	refetchPause   = 15 * time.Second
	refetchLongest = 10 * time.Minute
)

type refetch struct {
	running bool
	failed  int
	last    error
	next    time.Time
}

// build makes a container, and sees to it that a missing image comes back.
func (r *ContainerRuntime) build(ctx context.Context, spec ContainerSpec) (bool, error) {
	made, err := r.backend.Create(ctx, spec)
	var missing *ImageMissing
	if !errors.As(err, &missing) {
		return made, err
	}
	return made, r.fetchAgain(ctx, missing.Image)
}

// fetchAgain begins to fetch an image unless somebody does already, and says how that stands.
// It does not wait: whoever asks looks after other containers as well.
func (r *ContainerRuntime) fetchAgain(ctx context.Context, image string) *ImageMissing {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fetching == nil {
		r.fetching = make(map[string]*refetch)
	}
	state := r.fetching[image]
	if state == nil {
		state = &refetch{}
		r.fetching[image] = state
	}
	if !state.running && !time.Now().Before(state.next) {
		state.running = true
		go func() {
			// The one who asked is long gone when an image arrives.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refetchLimit)
			defer cancel()
			err := r.pullExactly(ctx, image)
			r.mu.Lock()
			defer r.mu.Unlock()
			if err == nil {
				delete(r.fetching, image)
				return
			}
			state.running, state.last = false, err
			state.next = time.Now().Add(min(refetchPause<<min(state.failed, 10), refetchLongest))
			state.failed++
		}()
	}
	return &ImageMissing{Image: image, Failed: state.failed, Last: state.last}
}

func (r *ContainerRuntime) pullExactly(ctx context.Context, image string) error {
	want, err := imageDigest(image)
	if err != nil {
		return err
	}
	got, err := r.backend.Pull(ctx, image)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("the registry has %s under that name", got)
	}
	return nil
}
