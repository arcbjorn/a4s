package cluster

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/kube"
)

// Names remembers which namespace a goal and a volume belong to.
//
// a4s has one list of names, so pod "db" of namespace "shop-x" and pod "x-db" of namespace "shop" come to
// the same one. While there is a goal, it says whose it is. But an operator deletes a pod and creates it
// again, and data and logs stay when their app is gone. Without this, whoever may create objects in the
// one namespace could wait for that moment, and read what the other one has left behind.
type Names struct {
	// Path is where it is kept, and Logs the directory with the output of the containers.
	Path, Logs string

	mu   sync.Mutex
	held *names
}

type names struct {
	Goals   map[string]goalOwner   `json:"goals"`
	Volumes map[string]volumeOwner `json:"volumes"`
}

type goalOwner struct {
	Namespace string `json:"namespace"`
	Object    string `json:"object,omitempty"`
	// Before is how much was in its logs when it got the name. That is from somebody else.
	Before map[string]int64 `json:"before,omitempty"`
}

type volumeOwner struct {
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

// Goal returns whose goal that was the last time.
func (n *Names) Goal(id string) (namespace, object string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.load() != nil {
		return "", "" // Check says so where it can be read
	}
	return n.held.Goals[id].Namespace, n.held.Goals[id].Object
}

// Check refuses a goal whose name or volumes belong to another namespace.
func (n *Names) Check(goal control.Goal) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.load(); err != nil {
		return err
	}
	own := goal.Kubernetes.Namespace
	if held := n.held.Goals[goal.ID]; held.Namespace != "" && held.Namespace != own {
		return fmt.Errorf("the name %q belongs to %s in namespace %s", goal.ID, cmp.Or(held.Object, "an object"), held.Namespace)
	}
	for _, volume := range goal.Workload.Volumes {
		for _, name := range slices.Sorted(maps.Keys(n.held.Volumes)) {
			if held := n.held.Volumes[name]; held.Namespace != own && overlap(name, held.Each, volume.Name, volume.Each) {
				return fmt.Errorf("volume %q belongs to namespace %s; choose another name for the claim", name, held.Namespace)
			}
		}
	}
	return nil
}

// Before returns how much there is in the logs of a goal by now, for Took.
func (n *Names) Before(id string) map[string]int64 {
	entries, err := os.ReadDir(n.Logs)
	if err != nil {
		return nil
	}
	own := regexp.MustCompile(`^` + regexp.QuoteMeta(id) + `-[0-9]+\.[^.]+\.log$`)
	var before map[string]int64
	for _, entry := range entries {
		if !own.MatchString(entry.Name()) {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Size() > 0 {
			if before == nil {
				before = make(map[string]int64)
			}
			before[entry.Name()] = info.Size()
		}
	}
	return before
}

// Took remembers a goal that a4s has accepted. One that it refused gets no name, or anybody could take
// away those of others.
func (n *Names) Took(goal control.Goal, before map[string]int64) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.load(); err != nil {
		return err
	}
	next := n.held.clone()
	next.take(goal, before)
	return n.keep(next)
}

func (n *names) take(goal control.Goal, before map[string]int64) {
	own := goal.Kubernetes
	held, there := n.Goals[goal.ID]
	if !there || held.Namespace != own.Namespace {
		held = goalOwner{Namespace: own.Namespace, Before: before}
	}
	held.Object = cmp.Or(own.Object, held.Object)
	n.Goals[goal.ID] = held
	for _, volume := range goal.Workload.Volumes {
		if held, there := n.Volumes[volume.Name]; !there {
			n.Volumes[volume.Name] = volumeOwner{Namespace: own.Namespace, Each: volume.Each}
		} else if held.Namespace == own.Namespace && volume.Each {
			held.Each = true
			n.Volumes[volume.Name] = held
		}
	}
}

// Review brings the memory in line with what there is: goals and data from before anybody remembered, and
// names that nobody needs any more. The goals have to be older than the world: a volume is only made for
// a goal.
func (n *Names) Review(goals map[string]control.Goal, world control.World, objects []metav1.Object) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.load(); err != nil {
		return err
	}
	next := n.held.clone()
	needed := make(map[string]bool)
	for _, id := range slices.Sorted(maps.Keys(goals)) {
		goal := goals[id]
		if made := goal.Kubernetes; made == nil || !made.Live || made.Namespace == "" {
			continue
		}
		next.take(goal, nil)
		for _, volume := range goal.Workload.Volumes {
			needed[volume.Name] = true
		}
	}
	there := make(map[string]bool)
	for _, object := range objects {
		if space, is := object.(*corev1.Namespace); is {
			there[space.Name] = true
		}
	}
	for id, held := range next.Goals {
		if _, driven := goals[id]; !driven && !there[held.Namespace] {
			delete(next.Goals, id)
		}
	}
	exists := func(volume string, each bool) bool {
		for name := range world.Volumes {
			if overlap(volume, each, name, false) {
				return true
			}
		}
		return false
	}
	for name, held := range next.Volumes {
		if !needed[name] && !exists(name, held.Each) {
			delete(next.Volumes, name)
		}
	}
	// Data without a goal, as of an app that is scaled to nothing. Of several claims for it, the oldest
	// one is the likeliest to have made it.
	for _, claim := range claims(objects) {
		if exists(claim.volume, claim.each) && !slices.ContainsFunc(slices.Collect(maps.Keys(next.Volumes)), func(name string) bool {
			return overlap(name, next.Volumes[name].Each, claim.volume, claim.each)
		}) {
			next.Volumes[claim.volume] = volumeOwner{Namespace: claim.namespace, Each: claim.each}
		}
	}
	return n.keep(next)
}

type claimed struct {
	namespace, volume string
	each              bool
	made              time.Time
}

// claims lists what is claimed in the API, the oldest first.
func claims(objects []metav1.Object) []claimed {
	var found []claimed
	for _, object := range objects {
		switch typed := object.(type) {
		case *corev1.PersistentVolumeClaim:
			found = append(found, claimed{typed.Namespace, kube.ClaimVolume(typed), false, typed.CreationTimestamp.Time})
		case *appsv1.StatefulSet:
			for _, template := range typed.Spec.VolumeClaimTemplates {
				first := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: template.Name + "-" + typed.Name + "-0", Namespace: typed.Namespace}}
				found = append(found, claimed{typed.Namespace, kube.ClaimVolume(first), true, typed.CreationTimestamp.Time})
			}
		}
	}
	slices.SortStableFunc(found, func(a, b claimed) int { return a.made.Compare(b.made) })
	return found
}

// foreign is how much of a log is from somebody else who had the name before.
func (n *Names) foreign(id, file string) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.load() != nil {
		return 0
	}
	return n.held.Goals[id].Before[file]
}

func (n *names) clone() *names { return &names{maps.Clone(n.Goals), maps.Clone(n.Volumes)} }

func (n *Names) keep(next *names) error {
	raw, err := json.MarshalIndent(next, "", " ")
	if err != nil {
		return err
	}
	if before, err := json.MarshalIndent(n.held, "", " "); err == nil && string(before) == string(raw) {
		return nil
	}
	if err := fsutil.WriteFileAtomic(n.Path, raw, 0o600); err != nil {
		return fmt.Errorf("remember whose names they are: %w", err)
	}
	n.held = next
	return nil
}

func (n *Names) load() error {
	if n.held != nil {
		return nil
	}
	held := &names{}
	raw, err := os.ReadFile(filepath.Clean(n.Path))
	if err == nil {
		err = json.Unmarshal(raw, held)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read whose names they are: %w", err)
	}
	if held.Goals == nil {
		held.Goals = make(map[string]goalOwner)
	}
	if held.Volumes == nil {
		held.Volumes = make(map[string]volumeOwner)
	}
	n.held = held
	return nil
}
