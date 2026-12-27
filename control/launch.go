package control

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// LaunchSpec is how a workload's process starts: its command line, its
// environment, and the configuration files it finds.
//
// Everything here is part of the goal, so it is written in plain text to a
// durable, hash-chained log that cannot be edited afterwards. A credential
// never belongs in it. A SecretRef names it instead, and validateLaunch refuses
// the usual ways a value slips in here.
type LaunchSpec struct {
	// Replaces the entrypoint of the image and drops its default arguments. At most 128
	// entries. Command, Args, Env and Files are limited to 64 KiB together.
	Command []string `json:"command,omitempty"`
	// Replaces the default arguments of the image. At most 128 entries.
	Args []string `json:"args,omitempty"`
	// Environment variables, at most 128. They extend and override those of the image.
	Env []EnvVar `json:"env,omitempty"`
	// Text files to mount read-only in the container, at most 128.
	Files []ConfigFile `json:"files,omitempty"`
	// Numeric user ID that the process runs as, optionally with a group ID, as in
	// `1000:1000`. Default: the user of the image. Required in production, where root needs a
	// grant. A node that runs with `--run-as` overrides it.
	User string `json:"user,omitempty"`
}

// EnvVar is an environment variable with a value that is not secret.
type EnvVar struct {
	// Required. Letters, digits and underscores, not starting with a digit, at most 128
	// characters. A name that indicates a credential, such as `DB_PASSWORD`, is rejected: use
	// `secrets`.
	Name string `json:"name"`
	// Literal value. Stored in plain text in the goal and the event log.
	Value string `json:"value"`
}

// ConfigFile is a text file in the container with content that is not secret.
type ConfigFile struct {
	// Required. Absolute path in the container. Rejected: `/`, `/etc/hosts`,
	// `/etc/resolv.conf`, and paths in `/proc`, `/sys`, `/dev` and `/.a4s`.
	Path string `json:"path"`
	// Text of the file. Stored in plain text in the goal and the event log.
	Content string `json:"content"`
	// File beside the goal document that holds the text, as a path relative to the document.
	// Replaces Content, see Goal.Inlined.
	From string `json:"from,omitempty"`
}

// IsZero reports whether the image starts exactly as it was built to.
func (l LaunchSpec) IsZero() bool {
	return len(l.Command) == 0 && len(l.Args) == 0 && len(l.Env) == 0 && len(l.Files) == 0 && l.User == ""
}

// Equal reports whether two specs start a process identically. An absent list
// and an empty one mean the same thing.
func (l LaunchSpec) Equal(other LaunchSpec) bool {
	return slices.Equal(l.Command, other.Command) && slices.Equal(l.Args, other.Args) &&
		slices.Equal(l.Env, other.Env) && slices.Equal(l.Files, other.Files) && l.User == other.User
}

// Clone copies the spec, so a caller editing its goal cannot change an action
// that was already authorized.
func (l LaunchSpec) Clone() LaunchSpec {
	return LaunchSpec{
		Command: slices.Clone(l.Command), Args: slices.Clone(l.Args),
		Env: slices.Clone(l.Env), Files: slices.Clone(l.Files), User: l.User,
	}
}

// Fingerprint identifies the spec, so an allocation can record what it was
// started with and a later goal can be compared against it. It is empty for a
// workload that changes nothing about its image.
func (l LaunchSpec) Fingerprint() string {
	if l.IsZero() {
		return ""
	}
	// Strings and slices of strings always marshal.
	raw, _ := json.Marshal(l)
	return digestOf(string(raw))
}

// action returns the spec as a create action carries it, and nil when there is
// nothing to carry.
func (l LaunchSpec) action() *LaunchSpec {
	if l.IsZero() {
		return nil
	}
	clone := l.Clone()
	return &clone
}

// ObserveLaunch adds the port, the launch fingerprint, and the terms of a job to
// the evidence that answers a create action. Only the fingerprint is reported:
// the content is in the goal already.
func ObserveLaunch(observed map[string]string, action Action) {
	if action.Port > 0 {
		observed["port"] = fmt.Sprint(action.Port)
	}
	if action.Launch != nil && !action.Launch.IsZero() {
		observed["launch"] = action.Launch.Fingerprint()
	}
	observeJobTerms(observed, action.Job)
	observeGPUs(observed, action)
	if action.UID != "" {
		observed["uid"] = action.UID
	}
	if action.Digest != "" {
		observed["digest"] = action.Digest
	}
	if action.Group != nil {
		images := WorkloadSpec{ContainerGroup: *action.Group}.images()
		observed["images"] = strings.Join(slices.DeleteFunc(images, func(image string) bool { return image == action.Image }), "\n")
	}
}

// Bounds on what one goal may carry. A launch spec travels in a signed
// envelope and is kept by the node, so it stays far below both limits even
// after JSON escaping. Anything larger belongs in the image or on a volume.
const (
	maxLaunchEntries = 128
	maxLaunchBytes   = 64 << 10
)

// userPattern takes numbers only. A name means whatever the image says it does.
var userPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(:(0|[1-9][0-9]{0,8}))?$`)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// validateLaunch enforces what a goal may say about how its process starts.
func validateLaunch(l LaunchSpec) error {
	size := 0
	for _, list := range []struct {
		name    string
		entries []string
	}{{"command", l.Command}, {"args", l.Args}} {
		if len(list.entries) > maxLaunchEntries {
			return fmt.Errorf("workload %s has more than %d entries", list.name, maxLaunchEntries)
		}
		for i, entry := range list.entries {
			if err := plainText(entry); err != nil {
				return fmt.Errorf("workload %s entry %d %w", list.name, i, err)
			}
			size += len(entry)
		}
	}
	if l.User != "" && !userPattern.MatchString(l.User) {
		return fmt.Errorf("workload user %q must be a user id, or a user id and a group id like 1000:1000", l.User)
	}
	if len(l.Command) > 0 && l.Command[0] == "" {
		return fmt.Errorf("workload command must name a program")
	}

	if len(l.Env) > maxLaunchEntries {
		return fmt.Errorf("workload env has more than %d entries", maxLaunchEntries)
	}
	names := make(map[string]bool, len(l.Env))
	for _, variable := range l.Env {
		if !envNamePattern.MatchString(variable.Name) {
			return fmt.Errorf("env name %q must be letters, digits, and underscores", variable.Name)
		}
		if names[variable.Name] {
			return fmt.Errorf("env %q is set twice", variable.Name)
		}
		names[variable.Name] = true
		if namesCredential(variable.Name) && variable.Value != "" {
			return fmt.Errorf("env %q looks like a credential, and goals are kept in plain text; "+
				"name it in the env of a secret, or mount that and pass the path, for example in %s_FILE",
				variable.Name, variable.Name)
		}
		if err := plainText(variable.Value); err != nil {
			return fmt.Errorf("env %q %w", variable.Name, err)
		}
		size += len(variable.Name) + len(variable.Value)
	}

	if len(l.Files) > maxLaunchEntries {
		return fmt.Errorf("workload has more than %d files", maxLaunchEntries)
	}
	for _, file := range l.Files {
		if err := validateFilePath(file.Path); err != nil {
			return err
		}
		if err := plainText(file.Content); err != nil {
			return fmt.Errorf("file %q %w", file.Path, err)
		}
		size += len(file.Path) + len(file.Content)
	}
	if size > maxLaunchBytes {
		return fmt.Errorf("workload command, args, env, and files hold %d bytes together; the limit is %d",
			size, maxLaunchBytes)
	}
	return nil
}

// validateFilePath keeps a file away from what the kernel, the runtime, and the
// node put into a container themselves.
func validateFilePath(name string) error {
	if !strings.HasPrefix(name, "/") || path.Clean(name) != name || name == "/" {
		return fmt.Errorf("file path %q must be absolute and clean", name)
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("file path %q must not contain a NUL byte", name)
	}
	for _, reserved := range []string{"/proc", "/sys", "/dev"} {
		if name == reserved || strings.HasPrefix(name, reserved+"/") {
			return fmt.Errorf("file path %q is reserved for the kernel", name)
		}
	}
	if name == "/etc/resolv.conf" || name == "/etc/hosts" {
		return fmt.Errorf("file path %q is written by the node", name)
	}
	return nil
}

// credentialSuffixes are the endings that name a credential rather than
// describe one. The match is on the whole last word, so TOKEN_TTL and
// SECRET_NAME stay usable.
var credentialSuffixes = []string{
	"PASSWORD", "PASSWD", "PASSPHRASE", "SECRET", "TOKEN", "CREDENTIAL", "CREDENTIALS",
	"API_KEY", "APIKEY", "SECRET_KEY", "PRIVATE_KEY", "ACCESS_KEY", "ENCRYPTION_KEY", "SIGNING_KEY",
}

// LooksSecret reports whether a goal would be refused for this variable, because it reads
// like a password. Whoever makes goals from something else can keep it out of them.
func LooksSecret(name, value string) bool { return namesCredential(name) || plainText(value) != nil }

func namesCredential(name string) bool {
	upper := strings.ToUpper(name)
	for _, suffix := range credentialSuffixes {
		if upper == suffix || strings.HasSuffix(upper, "_"+suffix) {
			return true
		}
	}
	return false
}

var (
	// credentialURL matches a URL that carries a password, such as a database
	// connection string.
	credentialURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^/\s:@'"]*:[^/\s@'"]+@`)
	privateKey    = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
)

// plainText refuses a value that cannot reach a process, or that carries a
// credential nobody could take back out of the log.
//
// It recognizes shapes, not secrets: a bare token looks like any other string.
// It is a guard against the common accident and not a proof of absence. The
// errors never repeat the value.
func plainText(value string) error {
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("must not contain a NUL byte")
	}
	if credentialURL.MatchString(value) {
		return fmt.Errorf("contains a URL with a password; goals are kept in plain text, so mount it as a secret")
	}
	if privateKey.MatchString(value) {
		return fmt.Errorf("contains a private key; goals are kept in plain text, so mount it as a secret")
	}
	return nil
}

// validateMountPaths refuses two things mounted at one path. Each list already
// refuses its own duplicates; across lists one mount would silently hide the
// other.
//
// A workload with containers has paths in each of them, which validateGroup has checked.
func validateMountPaths(w WorkloadSpec) error {
	if w.Grouped() {
		return nil
	}
	owner := make(map[string]string)
	claim := func(name, what string) error {
		name = path.Clean(name)
		if reservedForNode(name) {
			return fmt.Errorf("%s is mounted at %q, which belongs to a4s", what, name)
		}
		if other, taken := owner[name]; taken {
			return fmt.Errorf("%s and %s share mount path %q", other, what, name)
		}
		owner[name] = what
		return nil
	}
	for _, ref := range w.Volumes {
		if err := claim(ref.MountPath, fmt.Sprintf("volume %q", ref.Name)); err != nil {
			return err
		}
	}
	for _, ref := range w.Secrets {
		if len(ref.Env) > 0 {
			continue
		}
		if err := claim(ref.MountPath, fmt.Sprintf("secret %q", ref.Name)); err != nil {
			return err
		}
	}
	for _, file := range w.Files {
		if err := claim(file.Path, "a file"); err != nil {
			return err
		}
	}
	return nil
}
