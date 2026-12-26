// Package release describes a release of a4s and says whether one is genuine.
//
// A release is more than the a4s binary. A host runs Caddy, containerd, runc and the
// network plugins beside it, and what was tried together should be installed together. So
// a release is a list of all of them, each with its checksum, and one signature over the
// list. Whoever has a valid list needs to trust no server that the files come from.
//
// The public keys are part of the binary. An update is therefore only taken from whoever
// could sign the release before it, however it got here.
//
// The package depends only on the standard library.
package release

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// APIVersion is what a manifest has to say it is. A field that an older a4s does not know
// is ignored, so anything it has to understand needs another version here.
const APIVersion = "a4s.io/release/v1"

// maxManifest bounds what is read before anything is known to be genuine.
const maxManifest = 1 << 20

// Manifest lists what belongs to one release.
type Manifest struct {
	APIVersion string `json:"api_version"`
	Version    string `json:"version"`
	Commit     string `json:"commit"`
	Date       string `json:"date"`
	// From is the oldest version that may be updated to this one in a single step.
	From string `json:"from,omitempty"`
	// Security says that a known hole of an earlier version is closed.
	Security bool   `json:"security,omitempty"`
	Notes    string `json:"notes,omitempty"`
	Parts    []Part `json:"parts"`
}

// Part is one download for one platform.
type Part struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	// Files says where its contents go below the directory of a4s, by their name in the
	// archive. A part that is no archive has one, named ".".
	Files map[string]string `json:"files,omitempty"`
	// AddOn is what a part is for, if not every host needs it. A host gets it by asking, and
	// from then on it is updated like the others.
	AddOn string `json:"add_on,omitempty"`
}

var (
	partName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	// target is where a part may put a file. Nothing in a manifest can name another place,
	// and no directory of the host is reachable from here.
	target = regexp.MustCompile(`^(bin|cni)/[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ParseManifest reads a manifest and checks that it makes sense. It says nothing about
// where the manifest is from: that is what Open is for.
func ParseManifest(raw []byte) (Manifest, error) {
	var manifest Manifest
	if len(raw) > maxManifest {
		return manifest, errors.New("the release manifest is too large")
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, fmt.Errorf("read the release manifest: %w", err)
	}
	if manifest.APIVersion != APIVersion {
		return manifest, fmt.Errorf("the release manifest is %q, and this a4s reads %q", manifest.APIVersion, APIVersion)
	}
	return manifest, manifest.validate()
}

func (m Manifest) validate() error {
	version, err := ParseVersion(m.Version)
	if err != nil {
		return err
	}
	if m.From != "" {
		from, err := ParseVersion(m.From)
		if err != nil {
			return fmt.Errorf("from: %w", err)
		}
		if from.Compare(version) > 0 {
			return fmt.Errorf("release %s cannot be reached from the later %s only", m.Version, m.From)
		}
	}
	if raw, err := hex.DecodeString(m.Commit); err != nil || len(raw) != 20 {
		return fmt.Errorf("release %s names no commit", m.Version)
	}
	if _, err := time.Parse(time.RFC3339, m.Date); err != nil {
		return fmt.Errorf("release %s has no date: %w", m.Version, err)
	}
	if len(m.Parts) == 0 {
		return fmt.Errorf("release %s has no parts", m.Version)
	}
	seen := make(map[string]bool)
	for _, part := range m.Parts {
		if err := part.validate(); err != nil {
			return fmt.Errorf("release %s: %w", m.Version, err)
		}
		key := part.Name + "/" + part.OS + "/" + part.Arch
		if seen[key] {
			return fmt.Errorf("release %s: part %s is there twice", m.Version, key)
		}
		seen[key] = true
	}
	return nil
}

func (p Part) validate() error {
	if !partName.MatchString(p.Name) {
		return fmt.Errorf("a part is named %q", p.Name)
	}
	if p.Version == "" || p.OS == "" || p.Arch == "" {
		return fmt.Errorf("part %s does not say its version and platform", p.Name)
	}
	if raw, err := hex.DecodeString(p.SHA256); err != nil || len(raw) != 32 || strings.ToLower(p.SHA256) != p.SHA256 {
		return fmt.Errorf("part %s has no SHA-256", p.Name)
	}
	if p.Size <= 0 {
		return fmt.Errorf("part %s has no size", p.Name)
	}
	link, err := url.Parse(p.URL)
	if err != nil || link.Scheme != "https" || link.Host == "" || link.User != nil {
		return fmt.Errorf("part %s is not at an https address", p.Name)
	}
	to := make(map[string]bool)
	for from, into := range p.Files {
		if from != "." && (path.Clean(from) != from || path.IsAbs(from) || from == ".." || strings.HasPrefix(from, "../")) {
			return fmt.Errorf("part %s has a file %q", p.Name, from)
		}
		if !target.MatchString(into) || to[into] {
			return fmt.Errorf("part %s puts a file at %q", p.Name, into)
		}
		to[into] = true
	}
	return nil
}

// For returns the parts for one platform that are installed on a host, in the order of
// their names. A part without files is a download for people, such as the converter.
func (m Manifest) For(os, arch string) []Part {
	var parts []Part
	for _, part := range m.Parts {
		if part.OS == os && part.Arch == arch && len(part.Files) > 0 {
			parts = append(parts, part)
		}
	}
	slices.SortFunc(parts, func(a, b Part) int { return cmp.Compare(a.Name, b.Name) })
	return parts
}

// Version is a semantic version without build metadata.
type Version struct {
	Major, Minor, Patch int
	// Pre is what follows a dash, as in 0.3.0-rc.1.
	Pre string
}

var versionForm = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([0-9A-Za-z.-]{1,40}))?(?:\+[0-9A-Za-z.-]*)?$`)

// ParseVersion reads a version such as v0.3.0, with or without the letter.
func ParseVersion(text string) (Version, error) {
	match := versionForm.FindStringSubmatch(text)
	if match == nil {
		return Version{}, fmt.Errorf("%q is not a version like v0.3.0", text)
	}
	number := func(digits string) int {
		value, _ := strconv.Atoi(digits) // the expression lets nothing else through
		return value
	}
	return Version{Major: number(match[1]), Minor: number(match[2]), Patch: number(match[3]), Pre: match[4]}, nil
}

func (v Version) String() string {
	text := fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		text += "-" + v.Pre
	}
	return text
}

// Compare is negative when v is the earlier version, by the rules of semantic versioning:
// 0.3.0-rc.1 comes before 0.3.0.
func (v Version) Compare(other Version) int {
	if c := cmp.Or(cmp.Compare(v.Major, other.Major), cmp.Compare(v.Minor, other.Minor), cmp.Compare(v.Patch, other.Patch)); c != 0 {
		return c
	}
	switch {
	case v.Pre == other.Pre:
		return 0
	case v.Pre == "":
		return 1
	case other.Pre == "":
		return -1
	}
	mine, theirs := strings.Split(v.Pre, "."), strings.Split(other.Pre, ".")
	for i := range min(len(mine), len(theirs)) {
		if c := comparePre(mine[i], theirs[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(mine), len(theirs))
}

func comparePre(a, b string) int {
	x, errX := strconv.Atoi(a)
	y, errY := strconv.Atoi(b)
	switch {
	case errX == nil && errY == nil:
		return cmp.Compare(x, y)
	case errX == nil:
		return -1
	case errY == nil:
		return 1
	}
	return cmp.Compare(a, b)
}

// CheckStep says why running cannot be replaced by this release in one step.
//
// It is what Kubernetes calls the version skew policy, for one host: never back, and no
// minor version left out, because each one may carry the history of the one before it over
// into a new form and only that was tried.
func (m Manifest) CheckStep(running Version) error {
	to, err := ParseVersion(m.Version)
	if err != nil {
		return err
	}
	if c := to.Compare(running); c == 0 {
		return fmt.Errorf("%s runs already", to)
	} else if c < 0 {
		return fmt.Errorf("%s is older than %s, which runs. An older version does not read a newer history: use the saved way back instead", to, running)
	}
	if m.From != "" {
		from, err := ParseVersion(m.From)
		if err != nil {
			return err
		}
		// What was built on the way to a version counts as that version here.
		if (Version{Major: running.Major, Minor: running.Minor, Patch: running.Patch}).Compare(from) < 0 {
			return fmt.Errorf("%s can be reached from %s or later, and %s runs. Update to %s first", to, from, running, from)
		}
		return nil
	}
	if to.Major != running.Major || to.Minor > running.Minor+1 {
		return fmt.Errorf("%s leaves versions out after %s. Update one minor version at a time", to, running)
	}
	return nil
}
