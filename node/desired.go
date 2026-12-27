package node

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// DesiredAllocation is what the node believes should be running locally. It is
// recorded when the server authorizes an allocation and removed when the server
// authorizes its deletion.
//
// It holds everything needed to build and start the container again, because a
// restart after a crash or a reboot has nobody to ask. It names secrets and
// never holds one.
type DesiredAllocation struct {
	ID        string            `json:"id"`
	Workload  string            `json:"workload"`
	Image     string            `json:"image"`
	Resources control.Resources `json:"resources"`
	// Running is the last server-authorized intent for this allocation. A node
	// restarts a crashed task only while this is true.
	Running bool                `json:"running"`
	Probe   control.ProbeTarget `json:"probe"`
	// Launch is how the process starts. It never changes for an allocation: a
	// changed goal gets a new one.
	Launch *control.LaunchSpec `json:"launch,omitempty"`
	// Volumes and Secrets record what the server authorized for this
	// allocation, so a restarted node mounts exactly what it was told to and
	// refuses to start without one of them.
	Volumes []control.VolumeRef `json:"volumes,omitempty"`
	Secrets []control.SecretRef `json:"secrets,omitempty"`
	// Address is the allocation's IP. The server, the resolvers, and the
	// firewall rules all hold it, so a reboot has to bring it back.
	Address  string `json:"address,omitempty"`
	Restarts int    `json:"restarts"`
	// Job marks a copy that runs once. Its exit is its result, so nothing here
	// ever starts it a second time.
	Job bool `json:"job,omitempty"`
	// Generation names the run a job belongs to, see control.JobTerms.
	Generation string `json:"generation,omitempty"`
	// Launched says that the process of a job was started, or may have been. It
	// is recorded before the start, because afterwards can be too late.
	Launched bool `json:"launched,omitempty"`
	// Exit is how the job ended, once that is known.
	Exit *JobExit `json:"exit,omitempty"`
	// UpdatedAt records when intent last changed, for operator diagnosis.
	UpdatedAt time.Time `json:"updated_at"`
	// UID says which copy this is. The ID passes to the one that replaces it. It is
	// empty for a copy from before copies had one.
	UID string `json:"uid,omitempty"`
	// Digest and Group describe a copy with several containers.
	Digest string                  `json:"digest,omitempty"`
	Group  *control.ContainerGroup `json:"group,omitempty"`
	// GPU is what the copy asked for in GPUs, and Devices the ones it has.
	GPU     *control.GPURequest `json:"gpu,omitempty"`
	Devices []string            `json:"devices,omitempty"`
}

// DesiredState is the node's durable record of server-authorized intent.
//
// It exists so the node can keep workloads running while the server is
// unreachable. Without it a node is purely reactive: a container that dies
// during a control-plane outage stays dead until the server returns. The node
// never invents intent, it only remembers what it was last told, which keeps
// authority with the control plane while making the data plane survivable.
type DesiredState struct {
	mu      sync.Mutex
	path    string
	entries map[string]DesiredAllocation
}

func OpenDesiredState(path string) (*DesiredState, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("desired state path must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create desired state directory: %w", err)
	}
	state := &DesiredState{path: path, entries: make(map[string]DesiredAllocation)}
	if err := state.load(); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *DesiredState) load() error {
	file, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open desired state: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		var entry DesiredAllocation
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return fmt.Errorf("decode desired state line %d: %w", line, err)
		}
		if entry.ID == "" {
			return fmt.Errorf("desired state line %d has no allocation id", line)
		}
		s.entries[entry.ID] = entry
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		return fmt.Errorf("read desired state: %w", err)
	}
	return nil
}

// persist rewrites the whole file atomically. Desired state is small and
// rewriting it keeps recovery trivial: the file is either the old state or the
// new one, never a partial mixture.
func (s *DesiredState) persist(entries map[string]DesiredAllocation) error {
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Written through fsutil so the rename itself is durable: syncing only the
	// file left a crash able to lose the directory entry, and with it the
	// node's record of what the server authorized.
	err := fsutil.WriteAtomic(s.path, 0o600, func(w io.Writer) error {
		writer := bufio.NewWriter(w)
		for _, id := range ids {
			record, err := json.Marshal(entries[id])
			if err != nil {
				return fmt.Errorf("encode desired state: %w", err)
			}
			if _, err := writer.Write(append(record, '\n')); err != nil {
				return err
			}
		}
		return writer.Flush()
	})
	if err != nil {
		return fmt.Errorf("persist desired state: %w", err)
	}
	s.entries = entries
	return nil
}

// saveLocked publishes intent only after the new file is durable.
func (s *DesiredState) saveLocked(entry DesiredAllocation) error {
	entries := maps.Clone(s.entries)
	entries[entry.ID] = entry
	return s.persist(entries)
}

// Record stores server-authorized intent for an allocation.
func (s *DesiredState) Record(entry DesiredAllocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.ID == "" {
		return fmt.Errorf("desired allocation requires an id")
	}
	if existing, ok := s.entries[entry.ID]; ok {
		entry.Restarts = existing.Restarts
	}
	return s.saveLocked(entry.clone())
}

// clone copies what a caller could otherwise change behind the store's back.
func (d DesiredAllocation) clone() DesiredAllocation {
	d.Volumes, d.Secrets = slices.Clone(d.Volumes), slices.Clone(d.Secrets)
	if d.Launch != nil {
		launch := d.Launch.Clone()
		d.Launch = &launch
	}
	if d.Exit != nil {
		exit := *d.Exit
		d.Exit = &exit
	}
	d.Group = d.Group.Clone()
	if d.GPU != nil {
		gpu := *d.GPU
		d.GPU = &gpu
	}
	d.Devices = slices.Clone(d.Devices)
	return d
}

// At returns the allocation that has an address on this node. It has the address before its
// containers start, for its init steps, and until it is deleted, while it is being stopped.
func (s *DesiredState) At(address netip.Addr) (DesiredAllocation, bool) {
	at := address.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	var found DesiredAllocation
	for _, entry := range s.entries {
		if entry.Address == at && (found.ID == "" || entry.Running) {
			found = entry
		}
	}
	return found.clone(), found.ID != ""
}

// Forget removes an allocation from desired state, which stops supervision.
func (s *DesiredState) Forget(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return nil
	}
	entries := maps.Clone(s.entries)
	delete(entries, id)
	return s.persist(entries)
}

// update changes a copy of one record and saves it. An allocation the node was
// never told about is left alone: only a server's create adds one.
func (s *DesiredState) update(id string, change func(*DesiredAllocation)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return nil
	}
	entry = entry.clone()
	change(&entry)
	entry.UpdatedAt = time.Now().UTC()
	return s.saveLocked(entry)
}

// SetRunning updates only the running intent, leaving the rest of the record.
func (s *DesiredState) SetRunning(id string, running bool) error {
	return s.update(id, func(entry *DesiredAllocation) { entry.Running = running })
}

// SetLaunched records that the process of a job is about to be started, or that
// it was not after all.
func (s *DesiredState) SetLaunched(id string, launched bool) error {
	return s.update(id, func(entry *DesiredAllocation) { entry.Launched = launched })
}

// SetExit records how a job ended.
func (s *DesiredState) SetExit(id string, exit JobExit) error {
	return s.update(id, func(entry *DesiredAllocation) { entry.Exit = &exit })
}

// SetAddress records the address the allocation was given.
func (s *DesiredState) SetAddress(id, address string) error {
	return s.update(id, func(entry *DesiredAllocation) { entry.Address = address })
}

// AddVolume records that the server authorized a volume for an allocation.
func (s *DesiredState) AddVolume(id string, ref control.VolumeRef) error {
	return s.update(id, func(entry *DesiredAllocation) {
		entry.Volumes = slices.DeleteFunc(entry.Volumes, func(v control.VolumeRef) bool { return v.Name == ref.Name })
		entry.Volumes = append(entry.Volumes, ref)
	})
}

// AddSecret records that the server authorized a secret for an allocation. A
// new version replaces the old one.
func (s *DesiredState) AddSecret(id string, ref control.SecretRef) error {
	return s.update(id, func(entry *DesiredAllocation) {
		entry.Secrets = slices.DeleteFunc(entry.Secrets, func(r control.SecretRef) bool { return r.Name == ref.Name })
		entry.Secrets = append(entry.Secrets, ref)
	})
}

func (s *DesiredState) recordRestart(id string) error {
	return s.update(id, func(entry *DesiredAllocation) { entry.Restarts++ })
}

// List returns desired allocations in stable order.
func (s *DesiredState) List() []DesiredAllocation {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	entries := make([]DesiredAllocation, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, s.entries[id].clone())
	}
	return entries
}

func (s *DesiredState) Get(id string) (DesiredAllocation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	return entry.clone(), ok
}
