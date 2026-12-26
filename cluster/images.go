package cluster

import (
	"context"
	"encoding/json"
	"errors"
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
type Images struct {
	// Path is where it is kept, so that a restart of this program updates no app.
	Path   string
	Lookup func(ctx context.Context, image string) (node.ImageFacts, error)
	Log    *slog.Logger

	mu     sync.Mutex
	known  map[string]node.ImageFacts
	failed map[string]failure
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
	if i.known == nil {
		i.known, i.failed = make(map[string]node.ImageFacts), make(map[string]failure)
		raw, err := os.ReadFile(i.Path)
		if err == nil {
			err = json.Unmarshal(raw, &i.known)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			i.Log.Warn("images are looked up anew", slog.Any("error", err))
		}
	}
	if facts, there := i.known[image]; there {
		return kube.ImageFacts(facts), nil
	}
	if last, there := i.failed[image]; there && time.Since(last.at) < again {
		return kube.ImageFacts{}, last.err
	}
	facts, err := i.Lookup(context.Background(), image)
	if err != nil {
		i.failed[image] = failure{err, time.Now()}
		return kube.ImageFacts{}, err
	}
	i.known[image] = facts
	raw, err := json.MarshalIndent(i.known, "", " ")
	if err == nil {
		err = fsutil.WriteFileAtomic(i.Path, raw, 0o600)
	}
	if err != nil {
		i.Log.Warn("cannot keep what a registry said", slog.Any("error", err))
	}
	return kube.ImageFacts(facts), nil
}
