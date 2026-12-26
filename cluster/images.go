package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/node"
)

// Images remembers what a registry has said about an image.
//
// A tag can stand for another image tomorrow. Kubernetes finds that out whenever it starts a
// pod; here nothing changes until somebody asks for it. So a tag means what it meant when it
// was first seen, until its manifest names another one. Two pods of one Deployment that run
// different programs under one name are not possible.
//
// Asking can take minutes, for an image whose user has to be looked up in its files. All other
// apps go on in the meantime.
type Images struct {
	// Path is where it is kept, so that a restart of this program updates no app.
	Path   string
	Lookup func(ctx context.Context, image string) (node.ImageFacts, error)
	Log    *slog.Logger
	// Told is called when there is an answer that somebody was waiting for.
	Told func()

	mu     sync.Mutex
	known  map[string]node.ImageFacts
	failed map[string]failure
	asked  map[string]bool
	// asking bounds how many registries are asked at the same time.
	asking chan struct{}
}

type failure struct {
	err error
	at  time.Time
}

// again is how long a registry is left alone about an image that it could not tell about.
const again = 30 * time.Second

func (i *Images) Facts(image string) (kube.ImageFacts, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.load()
	if facts, there := i.known[image]; there {
		return kube.ImageFacts(facts), nil
	}
	waits := fmt.Errorf("%w: its registry is being asked about %s", kube.ErrWaiting, image)
	if i.asked[image] {
		return kube.ImageFacts{}, waits
	}
	last, before := i.failed[image]
	if before && time.Since(last.at) < again {
		return kube.ImageFacts{}, last.err
	}
	i.asked[image] = true
	go i.ask(image)
	if before {
		// It failed the last time, and that stands until there is a better answer.
		return kube.ImageFacts{}, last.err
	}
	return kube.ImageFacts{}, waits
}

func (i *Images) load() {
	if i.known != nil {
		return
	}
	i.known, i.failed, i.asked, i.asking = make(map[string]node.ImageFacts), make(map[string]failure), make(map[string]bool), make(chan struct{}, 4)
	raw, err := os.ReadFile(i.Path)
	if err == nil {
		err = json.Unmarshal(raw, &i.known)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		i.Log.Warn("images are looked up anew", slog.Any("error", err))
	}
}

func (i *Images) ask(image string) {
	i.asking <- struct{}{}
	facts, err := i.Lookup(context.Background(), image)
	<-i.asking
	i.mu.Lock()
	delete(i.asked, image)
	if err != nil {
		i.failed[image] = failure{err, time.Now()}
	} else {
		delete(i.failed, image)
		i.known[image] = facts
		raw, err := json.MarshalIndent(i.known, "", " ")
		if err == nil {
			err = fsutil.WriteFileAtomic(i.Path, raw, 0o600)
		}
		if err != nil {
			i.Log.Warn("cannot keep what a registry said", slog.Any("error", err))
		}
	}
	i.mu.Unlock()
	if i.Told != nil {
		i.Told()
	}
}
