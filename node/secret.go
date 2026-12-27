package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// SecretMaterial is decrypted secret content.
//
// It is a distinct type rather than a plain []byte so that every place material
// crosses a boundary is visible in the type signature, and so it can refuse to
// render itself into a log line.
type SecretMaterial struct {
	value []byte
}

// String deliberately hides the value. Anything that formats a struct with
// %v — a log line, an error, a debug print — would otherwise leak material.
func (m SecretMaterial) String() string { return "[redacted]" }

// GoString hides the value from %#v as well.
func (m SecretMaterial) GoString() string { return "SecretMaterial{[redacted]}" }

// MarshalJSON refuses to serialize material. Evidence, events, and the world
// projection are all JSON, so a secret that could marshal would eventually be
// written to the durable log.
func (m SecretMaterial) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("secret material must never be serialized")
}

// Bytes exposes the material for writing to a mount. It is the single
// deliberate exit point.
func (m SecretMaterial) Bytes() []byte { return m.value }

// Len reports the size, which is safe to log and useful for diagnosis.
func (m SecretMaterial) Len() int { return len(m.value) }

// SecretBroker supplies node-scoped material for a reference.
//
// The broker never receives a goal, a proposal, or agent context: it is given a
// name and version and returns material for this node only. Replacing it with
// Vault or another backend changes nothing above this interface.
type SecretBroker interface {
	// Fetch returns material for a reference, or an error if this node is not
	// authorized for it.
	Fetch(context.Context, control.SecretRef) (SecretMaterial, error)
	Close() error
}

// SecretMount is where material was placed and which version it was.
type SecretMount struct {
	Name    string
	Version string
	// Key and Env say what was taken from an encrypted file.
	Key string
	Env []string
	// Path is where the material sits on the node's tmpfs.
	Path string
	// MountPath is where the goal declared the workload reads it, which is
	// where the container runtime must bind Path.
	MountPath string
	// AlreadyMounted reports an idempotent repeat.
	AlreadyMounted bool
}

// holds reports whether the material is what a reference asks for.
func (m SecretMount) holds(ref control.SecretRef) bool {
	return m.Version == ref.Version && m.Key == ref.Key && slices.Equal(m.Env, ref.Env)
}

// secretEnvDir is where a container finds the secrets it gets as environment variables.
// See StartWithSecrets.
const secretEnvDir = control.NodeDir + "/env"

// mountPath is where the container finds a secret.
func mountPath(ref control.SecretRef) string {
	if len(ref.Env) > 0 {
		return secretEnvDir + "/" + ref.Name
	}
	return ref.MountPath
}

// Secrets handles secret actions on the node. It is a separate capability from
// the container runtime and the network because holding decryption authority is
// the most sensitive thing the node does.
type Secrets struct {
	broker SecretBroker
	// Root is the tmpfs directory under which material is written. Everything
	// beneath it is expected to be memory-backed so material never reaches a
	// disk that could later be imaged or recovered.
	root string

	mu     sync.Mutex
	mounts map[string]map[string]SecretMount
	// reading is held while a secret is opened for a use of the node itself, see Read.
	reading sync.Mutex
}

func NewSecrets(broker SecretBroker, root string) (*Secrets, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("secret root must be an absolute path")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create secret root: %w", err)
	}
	// MkdirAll leaves the mode of an existing directory alone, and this mode is
	// what keeps the material from other users of the host.
	if err := os.Chmod(root, 0o700); err != nil {
		return nil, fmt.Errorf("restrict secret root: %w", err)
	}
	return &Secrets{
		broker: broker, root: root,
		mounts: make(map[string]map[string]SecretMount),
	}, nil
}

func (s *Secrets) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	if s == nil || s.broker == nil {
		return control.Evidence{}, fmt.Errorf("node has no secret capability")
	}
	if action.Kind != control.ActionMountSecret {
		return control.Evidence{}, fmt.Errorf("secrets do not support action kind %q", action.Kind)
	}
	if action.Target == "" || action.Secret == nil {
		return control.Evidence{}, fmt.Errorf("mount secret requires target and reference")
	}
	mount, err := s.Mount(ctx, action.Target, *action.Secret)
	if err != nil {
		return control.Evidence{}, err
	}
	return mountEvidence(action.Target, *action.Secret, mount), nil
}

// Mount puts one secret in place for an allocation.
//
// The server's action goes through here, and so does the node itself after a
// reboot: the material was on a tmpfs, and the sealed file it came from is
// still on this node. Repeating it is safe.
func (s *Secrets) Mount(ctx context.Context, allocation string, ref control.SecretRef) (SecretMount, error) {
	if s == nil || s.broker == nil {
		return SecretMount{}, fmt.Errorf("node has no secret capability")
	}
	s.mu.Lock()
	existing, ok := s.mounts[allocation][ref.Name]
	if ok && existing.holds(ref) {
		// A replayed mount returns the existing one rather than re-fetching,
		// which would ask the broker for material the node already holds. Where
		// the container finds it is not part of the material and may differ.
		existing.MountPath = mountPath(ref)
		s.mounts[allocation][ref.Name] = existing
		s.mu.Unlock()
		existing.AlreadyMounted = true
		return existing, nil
	}
	s.mu.Unlock()

	material, err := s.broker.Fetch(ctx, ref)
	if err != nil {
		// The error deliberately names only the reference. A broker error that
		// echoed material would defeat every other control here.
		return SecretMount{}, fmt.Errorf("fetch secret %q version %q: %w",
			ref.Name, ref.Version, err)
	}
	if material.Len() == 0 {
		return SecretMount{}, fmt.Errorf("secret %q version %q is empty", ref.Name, ref.Version)
	}

	path, err := s.write(allocation, ref, material)
	if err != nil {
		return SecretMount{}, err
	}
	mount := SecretMount{
		Name: ref.Name, Version: ref.Version, Key: ref.Key, Env: slices.Clone(ref.Env),
		Path: path, MountPath: mountPath(ref),
	}

	s.mu.Lock()
	if s.mounts[allocation] == nil {
		s.mounts[allocation] = make(map[string]SecretMount)
	}
	s.mounts[allocation][ref.Name] = mount
	s.mu.Unlock()
	return mount, nil
}

// mountEvidence reports version and location only. Material never appears.
func mountEvidence(allocation string, ref control.SecretRef, mount SecretMount) control.Evidence {
	observed := map[string]string{
		"secret":     mount.Name,
		"version":    mount.Version,
		"mount_path": mount.Path,
		"repeated":   fmt.Sprintf("%t", mount.AlreadyMounted),
	}
	control.ObserveSecret(observed, ref)
	return control.Evidence{
		Kind: control.EvidenceSecretMounted, Target: allocation, Observed: observed,
	}
}

// write places material under the allocation's directory.
//
// The directory is what keeps it from the rest of the host: only root can enter
// it. The file itself is readable, because it is bound into a container whose
// process usually runs as its image's own user. At mode 0400 that process was
// refused its own secret, and the only images that worked were the ones running
// as root.
func (s *Secrets) write(allocation string, ref control.SecretRef, material SecretMaterial) (string, error) {
	directory := filepath.Join(s.root, allocation)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", fmt.Errorf("create secret directory: %w", err)
	}
	// The file is named for the secret, not for its mount path. Two secrets
	// may legitimately mount at /etc/api/token and /run/db/token, and naming
	// files by the path's base name made them the same file: the second
	// overwrote the first, so the workload read the database token where it
	// expected the API one. Names are unique per allocation, which control
	// enforces, and are checked here as one path element so a validation gap
	// upstream still cannot place material outside this directory.
	if ref.Name == "" || ref.Name == "." || ref.Name == ".." || filepath.Base(ref.Name) != ref.Name {
		return "", fmt.Errorf("secret name %q is not a single path element", ref.Name)
	}
	path := filepath.Join(directory, ref.Name)
	// Written atomically: a new version replaces the old file in one step,
	// and replacing works even though the previous file is read-only.
	if err := fsutil.WriteFileAtomic(path, material.Bytes(), 0o444); err != nil {
		return "", fmt.Errorf("write secret %q: %w", ref.Name, err)
	}
	return path, nil
}

// Mounts reports the secret mounts for an allocation, so the container runtime
// can bind them into the workload.
func (s *Secrets) Mounts(allocation string) []SecretMount {
	s.mu.Lock()
	defer s.mu.Unlock()
	mounts := make([]SecretMount, 0, len(s.mounts[allocation]))
	for _, mount := range s.mounts[allocation] {
		mounts = append(mounts, mount)
	}
	// In a fixed order, so the same secrets always make the same container.
	slices.SortFunc(mounts, func(a, b SecretMount) int { return strings.Compare(a.Name, b.Name) })
	return mounts
}

// Release removes an allocation's material. It is called during delete, because
// a deleted workload must not leave credentials readable on the node.
func (s *Secrets) Release(allocation string) error {
	s.mu.Lock()
	delete(s.mounts, allocation)
	s.mu.Unlock()
	directory := filepath.Join(s.root, allocation)
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("remove secret directory for %q: %w", allocation, err)
	}
	return nil
}

func (s *Secrets) Close() error {
	if s == nil || s.broker == nil {
		return nil
	}
	return s.broker.Close()
}

// SealedSecret is material encrypted to one node's identity.
//
// Sealing to the node means the control plane can distribute material it cannot
// itself read, and a stolen file is useless without that node's key.
type SealedSecret struct {
	Name         string `json:"name"`
	Version      string `json:"version"`
	NodeID       string `json:"node_id"`
	EphemeralKey []byte `json:"ephemeral_key"`
	Nonce        []byte `json:"nonce"`
	Ciphertext   []byte `json:"ciphertext"`
}

// FileBroker decrypts secrets that lie on this node: files that sops encrypted, and
// those that were sealed to the node's identity key. Another store satisfies the same
// interface without changing anything above it.
type FileBroker struct {
	// Sops opens the encrypted files. Nil means this node opens none.
	Sops *SopsFiles

	dir    string
	nodeID string
	// secretKey is the X25519 private key derived from the node's Ed25519
	// identity, so a node needs exactly one key rather than two to manage.
	secretKey [32]byte
}

func NewFileBroker(dir, nodeID string, identity ed25519.PrivateKey) (*FileBroker, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("secret directory must be an absolute path")
	}
	if len(identity) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("node identity key is invalid")
	}
	return &FileBroker{dir: dir, nodeID: nodeID, secretKey: x25519FromEd25519(identity)}, nil
}

func (b *FileBroker) Fetch(ctx context.Context, ref control.SecretRef) (SecretMaterial, error) {
	if control.IsSecretFile(ref.Version) {
		return b.Sops.Fetch(ctx, ref)
	}
	path := filepath.Join(b.dir, ref.Name+"."+ref.Version+".sealed")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return SecretMaterial{}, fmt.Errorf("secret %q version %q is not available to this node",
				ref.Name, ref.Version)
		}
		return SecretMaterial{}, fmt.Errorf("read sealed secret: %w", err)
	}
	var sealed SealedSecret
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return SecretMaterial{}, fmt.Errorf("decode sealed secret %q: %w", ref.Name, err)
	}
	// The sealed file names its own identity. Refusing a mismatch stops a
	// misplaced file from being mounted as a secret it is not.
	if sealed.Name != ref.Name || sealed.Version != ref.Version {
		return SecretMaterial{}, fmt.Errorf("sealed secret does not match reference %q version %q",
			ref.Name, ref.Version)
	}
	if sealed.NodeID != b.nodeID {
		return SecretMaterial{}, fmt.Errorf("secret %q is sealed for another node", ref.Name)
	}

	value, err := unseal(sealed, b.secretKey)
	if err != nil {
		return SecretMaterial{}, err
	}
	return SecretMaterial{value: value}, nil
}

func (b *FileBroker) Close() error { return nil }

// Seal encrypts material to a node's public identity. It lives here so the
// sealing and unsealing formats cannot drift apart.
func Seal(name, version, nodeID string, nodeKey ed25519.PublicKey, value []byte) (SealedSecret, error) {
	if len(nodeKey) != ed25519.PublicKeySize {
		return SealedSecret{}, fmt.Errorf("node public key is invalid")
	}
	recipient, err := x25519FromEd25519Public(nodeKey)
	if err != nil {
		return SealedSecret{}, err
	}

	var ephemeralSecret [32]byte
	if _, err := io.ReadFull(rand.Reader, ephemeralSecret[:]); err != nil {
		return SealedSecret{}, fmt.Errorf("generate ephemeral key: %w", err)
	}
	ephemeralPublic, err := curve25519.X25519(ephemeralSecret[:], curve25519.Basepoint)
	if err != nil {
		return SealedSecret{}, fmt.Errorf("derive ephemeral public key: %w", err)
	}
	shared, err := curve25519.X25519(ephemeralSecret[:], recipient[:])
	if err != nil {
		return SealedSecret{}, fmt.Errorf("derive shared key: %w", err)
	}

	aead, err := chacha20poly1305.New(deriveKey(shared, ephemeralPublic, recipient[:]))
	if err != nil {
		return SealedSecret{}, fmt.Errorf("create cipher: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return SealedSecret{}, fmt.Errorf("generate nonce: %w", err)
	}
	// The name, version, and node bind the ciphertext to its identity, so a
	// sealed file cannot be renamed into a different secret.
	associated := []byte(name + "\x00" + version + "\x00" + nodeID)
	return SealedSecret{
		Name: name, Version: version, NodeID: nodeID,
		EphemeralKey: ephemeralPublic, Nonce: nonce,
		Ciphertext: aead.Seal(nil, nonce, value, associated),
	}, nil
}

func unseal(sealed SealedSecret, secretKey [32]byte) ([]byte, error) {
	if len(sealed.EphemeralKey) != 32 {
		return nil, fmt.Errorf("sealed secret has an invalid ephemeral key")
	}
	shared, err := curve25519.X25519(secretKey[:], sealed.EphemeralKey)
	if err != nil {
		return nil, fmt.Errorf("derive shared key: %w", err)
	}
	recipient, err := curve25519.X25519(secretKey[:], curve25519.Basepoint)
	if err != nil {
		return nil, fmt.Errorf("derive recipient key: %w", err)
	}
	aead, err := chacha20poly1305.New(deriveKey(shared, sealed.EphemeralKey, recipient))
	if err != nil {
		return nil, fmt.Errorf("create cipher: %w", err)
	}
	// Open panics on a nonce of the wrong length rather than returning an
	// error, and the node has no recover: one truncated .sealed file would
	// crash the process on every mount. It is refused with the same opaque
	// error a failed decryption gets.
	if len(sealed.Nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("secret %q version %q could not be decrypted", sealed.Name, sealed.Version)
	}
	associated := []byte(sealed.Name + "\x00" + sealed.Version + "\x00" + sealed.NodeID)
	value, err := aead.Open(nil, sealed.Nonce, sealed.Ciphertext, associated)
	if err != nil {
		// The failure is reported without detail. A padding-oracle style error
		// distinction would leak information about the ciphertext.
		return nil, fmt.Errorf("secret %q version %q could not be decrypted", sealed.Name, sealed.Version)
	}
	return value, nil
}

// deriveKey mixes the shared secret with both public keys, so a key is bound to
// the exact pair it was derived for.
func deriveKey(shared, ephemeral, recipient []byte) []byte {
	digest := sha256.New()
	digest.Write(shared)
	digest.Write(ephemeral)
	digest.Write(recipient)
	return digest.Sum(nil)
}
