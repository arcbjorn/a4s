package node

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// VolumeRecord is the node's durable record of one volume and who holds it.
//
// It survives node restart because ownership is the property that must not be
// forgotten: a node that came back believing a volume was free could hand it to
// a second writer while the first is still running.
type VolumeRecord struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// Owner is the allocation currently permitted to write.
	Owner string `json:"owner,omitempty"`
	// Generation is the ownership generation this node last observed. A
	// controller carrying an older generation has been superseded and is
	// refused, which is what fences a writer that was unreachable.
	Generation uint64 `json:"generation"`
}

// Volumes manages durable storage on one node.
//
// It is a separate capability from the container runtime because storage
// outlives every process that uses it, and because the failure mode here is
// permanent data loss rather than a restart.
type Volumes struct {
	root string
	// snapshots holds immutable copies, kept separate from live volumes so a
	// snapshot cannot be mistaken for one and mounted.
	snapshots string
	state     string
	// backups ships verified snapshots off-host. Without it a snapshot dies
	// with the node that holds it.
	backups BackupStore
	// OwnerBase is added to the ids of an owner on a node whose containers have user ids
	// of their own.
	OwnerBase int

	mu      sync.Mutex
	volumes map[string]VolumeRecord
}

func OpenVolumes(root, statePath string) (*Volumes, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(statePath) {
		return nil, fmt.Errorf("volume root and state path must be absolute")
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("create volume root: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o750); err != nil {
		return nil, fmt.Errorf("create volume state directory: %w", err)
	}
	snapshots := filepath.Join(filepath.Dir(root), "snapshots")
	if err := os.MkdirAll(snapshots, 0o750); err != nil {
		return nil, fmt.Errorf("create snapshot root: %w", err)
	}
	volumes := &Volumes{
		root: root, snapshots: snapshots, state: statePath,
		volumes: make(map[string]VolumeRecord),
	}
	if err := volumes.load(); err != nil {
		return nil, err
	}
	return volumes, nil
}

func (v *Volumes) load() error {
	file, err := os.Open(v.state)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open volume state: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	line := 0
	for scanner.Scan() {
		line++
		var record VolumeRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("decode volume state line %d: %w", line, err)
		}
		if record.Name == "" {
			return fmt.Errorf("volume state line %d has no name", line)
		}
		v.volumes[record.Name] = record
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read volume state: %w", err)
	}
	return nil
}

// persist rewrites the whole state file atomically, so a crash leaves either
// the old ownership or the new one and never a mixture.
func (v *Volumes) persist(record VolumeRecord) error {
	volumes := maps.Clone(v.volumes)
	volumes[record.Name] = record
	names := make([]string, 0, len(volumes))
	for name := range volumes {
		names = append(names, name)
	}
	sort.Strings(names)

	var buffer []byte
	for _, name := range names {
		record, err := json.Marshal(volumes[name])
		if err != nil {
			return fmt.Errorf("encode volume record: %w", err)
		}
		buffer = append(append(buffer, record...), '\n')
	}
	if err := writeAtomic(v.state, buffer); err != nil {
		return err
	}
	v.volumes = volumes
	return nil
}

func (v *Volumes) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	if v == nil {
		return control.Evidence{}, fmt.Errorf("node has no volume capability")
	}
	if action.Volume == nil {
		return control.Evidence{}, fmt.Errorf("%s requires a volume reference", action.Kind)
	}
	switch action.Kind {
	case control.ActionCreateVolume:
		return v.create(action)
	case control.ActionAttachVolume:
		return v.attach(action)
	case control.ActionDetachVolume:
		return v.detach(action)
	case control.ActionSnapshotVolume:
		return v.snapshot(ctx, action)
	case control.ActionRestoreSnapshot:
		return v.restore(ctx, action)
	case control.ActionBackupSnapshot:
		return v.backup(ctx, action)
	case control.ActionQuiesceVolume:
		return v.quiesce(action)
	case control.ActionTransferVolume:
		return v.transfer(ctx, action)
	case control.ActionAdoptVolume:
		return v.adopt(ctx, action)
	case control.ActionPruneSnapshots:
		return v.prune(action)
	case control.ActionVerifyBackup:
		return v.verifyBackup(ctx, action)
	default:
		return control.Evidence{}, fmt.Errorf("volumes do not support action kind %q", action.Kind)
	}
}

func (v *Volumes) create(action control.Action) (control.Evidence, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	name := action.Volume.Name
	if existing, ok := v.volumes[name]; ok {
		// Re-creating must never touch the data or the ownership. A create that
		// silently emptied an existing volume would be indistinguishable from
		// data loss.
		return volumeEvidence(control.EvidenceVolumeCreated, name, map[string]string{
			"node": action.Node, "path": existing.Path, "created": "false",
		}), nil
	}
	path := filepath.Join(v.root, name)
	if err := os.MkdirAll(path, 0o750); err != nil {
		return control.Evidence{}, fmt.Errorf("create volume %q: %w", name, err)
	}
	if err := v.give(path, action.Volume.Owner); err != nil {
		return control.Evidence{}, fmt.Errorf("create volume %q: %w", name, err)
	}
	if err := v.persist(VolumeRecord{Name: name, Path: path}); err != nil {
		return control.Evidence{}, err
	}
	return volumeEvidence(control.EvidenceVolumeCreated, name, map[string]string{
		"node": action.Node, "path": path, "created": "true",
	}), nil
}

// give makes the directory of a new volume belong to its owner. It is done before the
// volume is written down, so a volume that exists is one that its workload can use.
func (v *Volumes) give(path string, owner *control.VolumeOwner) error {
	if owner == nil {
		return nil
	}
	mode := uint64(0o750)
	if owner.Mode != "" {
		var err error
		if mode, err = strconv.ParseUint(owner.Mode, 8, 12); err != nil {
			return fmt.Errorf("mode %q is not octal", owner.Mode)
		}
	}
	// The mode comes first. The bit that makes new files keep the group can only be set by
	// somebody in that group, or with a capability that the node does not have. A directory
	// keeps it when it is given away.
	if err := os.Chmod(path, os.FileMode(mode&0o777)|specialBits(mode)); err != nil {
		return err
	}
	return os.Chown(path, v.OwnerBase+owner.UID, v.OwnerBase+owner.GID)
}

// specialBits translates the set-id and sticky bits, which os.FileMode keeps elsewhere.
func specialBits(mode uint64) os.FileMode {
	var bits os.FileMode
	if mode&0o4000 != 0 {
		bits |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		bits |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		bits |= os.ModeSticky
	}
	return bits
}

func (v *Volumes) attach(action control.Action) (control.Evidence, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	name := action.Volume.Name
	record, ok := v.volumes[name]
	if !ok {
		return control.Evidence{}, fmt.Errorf("volume %q does not exist on this node", name)
	}
	if action.Volume.Shared {
		// It is mounted for reading and stays with whoever holds it.
		observed := map[string]string{
			"allocation": action.Target, "path": record.Path, "mount_path": action.Volume.MountPath,
		}
		control.ObserveVolume(observed, *action.Volume)
		return volumeEvidence(control.EvidenceVolumeAttached, name, observed), nil
	}
	// The node's own single-writer check. The kernel enforces this too, but a
	// node that trusted the controller alone would hand a volume to a second
	// writer whenever the controller's view was stale.
	if record.Owner != "" && record.Owner != action.Target {
		return control.Evidence{}, fmt.Errorf("volume %q is held by allocation %q", name, record.Owner)
	}
	if record.Owner != action.Target {
		record.Owner = action.Target
		record.Generation++
		if err := v.persist(record); err != nil {
			return control.Evidence{}, err
		}
	}
	observed := map[string]string{
		"allocation": action.Target,
		"path":       record.Path,
		"mount_path": action.Volume.MountPath,
		"generation": fmt.Sprintf("%d", record.Generation),
	}
	control.ObserveVolume(observed, *action.Volume)
	return volumeEvidence(control.EvidenceVolumeAttached, name, observed), nil
}

func (v *Volumes) detach(action control.Action) (control.Evidence, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	name := action.Volume.Name
	record, ok := v.volumes[name]
	if !ok || record.Owner == "" {
		// A replayed detach must succeed rather than fail on absence.
		return volumeEvidence(control.EvidenceVolumeDetached, name, map[string]string{
			"allocation": action.Target, "released": "false",
		}), nil
	}
	if record.Owner != "" && record.Owner != action.Target {
		// A stale detach from a fenced writer must not release a volume the
		// current owner is actively using.
		return control.Evidence{}, fmt.Errorf("allocation %q does not hold volume %q", action.Target, name)
	}
	record.Owner = ""
	record.Generation++
	if err := v.persist(record); err != nil {
		return control.Evidence{}, err
	}
	return volumeEvidence(control.EvidenceVolumeDetached, name, map[string]string{
		"allocation": action.Target, "released": "true",
		"generation": fmt.Sprintf("%d", record.Generation),
	}), nil
}

func copyTree(source, destination string) error {
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		// Only regular files are copied. A symlink or device node in a snapshot
		// could point outside the volume when restored elsewhere.
		if !info.Mode().IsRegular() {
			return fmt.Errorf("volume contains a non-regular file %q", relative)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		return writeDurable(target, content, info.Mode().Perm())
	})
	if err != nil {
		return err
	}
	// The names of the files are kept by their directories, which are a write of their own.
	return filepath.WalkDir(destination, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return fsutil.SyncDir(path)
	})
}

// writeDurable writes a file and returns once it is on disk. A copy that is reported as made
// and lost with the power afterwards would be taken for a recovery point.
func writeDurable(path string, content []byte, mode fs.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

// checksumTree computes a checksum over a directory's contents and structure.
//
// Paths are included alongside content, so moving a file between names changes
// the checksum. Entries are sorted so the result depends on the tree rather than
// on filesystem iteration order.
func checksumTree(root string) (string, error) {
	var paths []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		paths = append(paths, path)
		return nil
	}); err != nil {
		return "", fmt.Errorf("walk %q: %w", root, err)
	}
	sort.Strings(paths)

	digest := sha256.New()
	for _, path := range paths {
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		digest.Write([]byte(relative))
		digest.Write([]byte{0})
		digest.Write(content)
		digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func volumeEvidence(kind, target string, observed map[string]string) control.Evidence {
	return control.Evidence{Kind: kind, Target: target, Observed: observed}
}

// Mounts reports the volume mounts for an allocation, so the container runtime
// can bind them into the workload.
func (v *Volumes) Mounts(allocation string, refs []control.VolumeRef) []VolumeMountSpec {
	v.mu.Lock()
	defer v.mu.Unlock()
	mounts := make([]VolumeMountSpec, 0, len(refs))
	for _, ref := range refs {
		record, ok := v.volumes[ref.Name]
		if !ok || record.Owner != allocation && !ref.Shared {
			continue
		}
		mounts = append(mounts, VolumeMountSpec{
			Source: record.Path, Destination: ref.MountPath, ReadOnly: ref.ReadOnly || ref.Shared, Shared: ref.Shared,
		})
	}
	return mounts
}

// Path returns where a volume is that an allocation holds, or that it reads.
func (v *Volumes) Path(allocation string, ref control.VolumeRef) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	record, ok := v.volumes[ref.Name]
	if !ok || record.Owner != allocation && !ref.Shared {
		return "", false
	}
	return record.Path, true
}

// Owner reports which allocation holds a volume, which is what lets the node
// refuse a second writer.
func (v *Volumes) Owner(name string) (string, uint64, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	record, ok := v.volumes[name]
	if !ok {
		return "", 0, false
	}
	return record.Owner, record.Generation, true
}

// record returns a copy of a volume's record for read-only use by other
// capabilities on the node, such as the database manager.
func (v *Volumes) record(name string) (VolumeRecord, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	record, ok := v.volumes[name]
	return record, ok
}

func (v *Volumes) Close() error { return nil }
