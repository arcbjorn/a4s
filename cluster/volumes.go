package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Volumes remembers which namespace a volume belongs to.
//
// a4s has one list of names, so claim "db" of namespace "shop-x" and claim "x-db" of namespace "shop"
// come to the same one. Data stays when its app is gone, and nothing in Kubernetes knows of it any
// more. Without this, whoever may create a claim in the one namespace could read what the other one
// left behind.
type Volumes struct {
	// Path is where it is kept.
	Path string

	mu     sync.Mutex
	owners map[string]owner
}

type owner struct {
	Namespace string `json:"namespace"`
	// Each says that there can be more of them, with a number behind the name.
	Each bool `json:"each,omitempty"`
}

// overlap reports whether two volumes can come to one name.
func overlap(a string, eachA bool, b string, eachB bool) bool {
	numbered := func(first, name string) bool {
		number, is := strings.CutPrefix(name, first+"-")
		_, err := strconv.ParseUint(number, 10, 32)
		return is && err == nil
	}
	return a == b || eachA && numbered(a, b) || eachB && numbered(b, a)
}

// Claim gives volumes to a namespace that nobody had before, and refuses those of another one.
func (v *Volumes) Claim(namespace string, volumes []control.VolumeRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.load(); err != nil {
		return err
	}
	for _, volume := range volumes {
		for _, name := range slices.Sorted(maps.Keys(v.owners)) {
			if held := v.owners[name]; held.Namespace != namespace && overlap(name, held.Each, volume.Name, volume.Each) {
				return fmt.Errorf("volume %q holds data of namespace %s; choose another name for the claim", name, held.Namespace)
			}
		}
	}
	return v.keep(namespace, volumes)
}

// Adopt remembers the volumes of goals that are there already, from before anybody did.
func (v *Volumes) Adopt(goals map[string]control.Goal) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.load() != nil {
		return // Claim says so where it can be read
	}
	for _, goal := range goals {
		if made := goal.Kubernetes; made != nil && made.Live && made.Namespace != "" {
			_ = v.keep(made.Namespace, goal.Workload.Volumes)
		}
	}
}

func (v *Volumes) keep(namespace string, volumes []control.VolumeRef) error {
	owners := maps.Clone(v.owners)
	for _, volume := range volumes {
		if held, there := owners[volume.Name]; !there {
			owners[volume.Name] = owner{Namespace: namespace, Each: volume.Each}
		} else if held.Namespace == namespace && volume.Each {
			held.Each = true
			owners[volume.Name] = held
		}
	}
	if maps.Equal(owners, v.owners) {
		return nil
	}
	raw, err := json.MarshalIndent(owners, "", " ")
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(v.Path, raw, 0o600); err != nil {
		return fmt.Errorf("remember whose volumes they are: %w", err)
	}
	v.owners = owners
	return nil
}

func (v *Volumes) load() error {
	if v.owners != nil {
		return nil
	}
	owners := make(map[string]owner)
	raw, err := os.ReadFile(v.Path)
	if err == nil {
		err = json.Unmarshal(raw, &owners)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read whose volumes they are: %w", err)
	}
	v.owners = owners
	return nil
}
