package control

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// NodeDir is where a4s keeps its own files inside of a container.
const NodeDir = "/.a4s"

var (
	secretFilePattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// secretKeyPattern is what Kubernetes allows as a key of a Secret, too.
	secretKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`)
)

// IsSecretFile reports whether a version pins an encrypted file by its digest. Such a
// file is safe to pass around and the digest is safe to write down: only the nodes it
// was encrypted for can open it. The digest is also what vouches for it, because
// anybody can encrypt a file for a node.
func IsSecretFile(version string) bool { return secretFilePattern.MatchString(version) }

// SecretFileVersion is the version that pins a file.
func SecretFileVersion(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// SecretFiles lists the encrypted files a workload needs, each one once.
func (w WorkloadSpec) SecretFiles() []string {
	var versions []string
	for _, ref := range w.Secrets {
		if IsSecretFile(ref.Version) && !slices.Contains(versions, ref.Version) {
			versions = append(versions, ref.Version)
		}
	}
	return versions
}

// validateSecretFile enforces what a reference says about the file it pins: one entry
// as a file, or some as environment variables.
func validateSecretFile(ref SecretRef) error {
	if !IsSecretFile(ref.Version) {
		if ref.Key != "" || len(ref.Env) > 0 {
			return fmt.Errorf("secret %q takes entries of an encrypted file, so its version must be that file's sha256 digest", ref.Name)
		}
		return nil
	}
	if len(ref.Env) == 0 {
		if !secretKeyPattern.MatchString(ref.Key) {
			return fmt.Errorf("secret %q must name the key to mount, or the env variables to set", ref.Name)
		}
		return nil
	}
	if ref.Key != "" || ref.MountPath != "" {
		return fmt.Errorf("secret %q is for env variables, so it has no key and no mount path", ref.Name)
	}
	if len(ref.Env) > maxLaunchEntries {
		return fmt.Errorf("secret %q sets more than %d env variables", ref.Name, maxLaunchEntries)
	}
	for _, name := range ref.Env {
		if !envNamePattern.MatchString(name) {
			return fmt.Errorf("secret %q: env name %q must be letters, digits, and underscores", ref.Name, name)
		}
	}
	return nil
}

// validateSecretEnv refuses a variable that is set twice, since only one of the values
// could reach the process.
func validateSecretEnv(w WorkloadSpec) error {
	set := make(map[string]bool)
	for _, variable := range w.Env {
		set[variable.Name] = true
	}
	for _, ref := range w.Secrets {
		for _, name := range ref.Env {
			if set[name] {
				return fmt.Errorf("env %q is set twice", name)
			}
			set[name] = true
		}
	}
	return nil
}

// reservedForNode reports whether a path inside of a container belongs to a4s.
func reservedForNode(name string) bool {
	name = path.Clean(name)
	return name == NodeDir || strings.HasPrefix(name, NodeDir+"/")
}
