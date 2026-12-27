package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"time"

	"github.com/arcbjorn/a4s/release"
)

// DefaultReleases is where releases are looked for.
const DefaultReleases = "https://github.com/arcbjorn/a4s/releases"

// Source gets releases. It is not trusted: a manifest counts by its signature, and a part
// by the checksum in the manifest.
type Source struct {
	Base   string
	Keys   release.Keys
	Client *http.Client
}

// NewSource gets releases from an address with the keys of this build.
func NewSource(base string) (Source, error) {
	keys, err := release.BuiltInKeys()
	if err != nil {
		return Source{}, err
	}
	return Source{Base: base, Keys: keys, Client: &http.Client{
		Timeout: 30 * time.Minute,
		// The files are at another host than the page of the release. Wherever that is, nobody
		// on the way may read along or hold an old release up as the newest one.
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme != "https" {
				return fmt.Errorf("%s leads to an address that is not https", via[0].URL)
			}
			if len(via) > 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}}, nil
}

// Newest returns the newest release that is not a preview.
func (s Source) Newest(ctx context.Context) (release.Manifest, error) {
	manifest, err := s.manifest(ctx, s.Base+"/latest/download/release.dsse")
	if err != nil {
		return manifest, err
	}
	// Which one is the newest is up to the place it comes from. That it is no preview is not.
	if version, err := release.ParseVersion(manifest.Version); err != nil || version.Pre != "" {
		return release.Manifest{}, fmt.Errorf("%s is held up as the newest release and is a preview; name it to get it", manifest.Version)
	}
	return manifest, nil
}

// Version returns one release.
func (s Source) Version(ctx context.Context, version string) (release.Manifest, error) {
	manifest, err := s.manifest(ctx, s.Base+"/download/"+version+"/release.dsse")
	if err == nil && manifest.Version != version {
		return manifest, fmt.Errorf("the release file of %s is that of %s", version, manifest.Version)
	}
	return manifest, err
}

func (s Source) manifest(ctx context.Context, address string) (release.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := s.get(ctx, address)
	if err != nil {
		return release.Manifest{}, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 4<<20))
	if err != nil {
		return release.Manifest{}, fmt.Errorf("read %s: %w", address, err)
	}
	return release.Open(raw, s.Keys)
}

func (s Source) get(ctx context.Context, address string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "a4s-update")
	response, err := s.Client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("%s answers %s", address, response.Status)
	}
	return response.Body, nil
}

// Fetch puts the files of a part below a directory, by the names they have there. What was
// downloaded before is in the cache under its checksum, and is checked again.
func (s Source) Fetch(ctx context.Context, part release.Part, cache, into string) error {
	name := filepath.Join(cache, part.SHA256)
	if err := verify(name, part); err != nil {
		if err := s.download(ctx, part, name); err != nil {
			return fmt.Errorf("get %s %s: %w", part.Name, part.Version, err)
		}
	}
	if err := unpack(name, part, into); err != nil {
		return fmt.Errorf("unpack %s %s: %w", part.Name, part.Version, err)
	}
	return nil
}

// FetchAll puts everything of a release for this machine into a directory, for a host that
// is set up. With the name of an add-on it is what that one consists of, and nothing else.
func (s Source) FetchAll(ctx context.Context, manifest release.Manifest, addOn, into string) error {
	cache, err := os.MkdirTemp(into, ".parts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	found := false
	for _, part := range manifest.For(runtime.GOOS, runtime.GOARCH) {
		if len(part.Files) == 0 || part.AddOn != addOn {
			continue
		}
		found = true
		if err := s.Fetch(ctx, part, cache, into); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("the release has nothing for %q", addOn)
	}
	return nil
}

func (s Source) download(ctx context.Context, part release.Part, name string) error {
	body, err := s.get(ctx, part.URL)
	if err != nil {
		return err
	}
	defer body.Close()
	file, err := os.CreateTemp(filepath.Dir(name), ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	// One byte more than there should be, so that more is noticed and not cut off.
	_, err = io.Copy(file, io.LimitReader(body, part.Size+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := verify(file.Name(), part); err != nil {
		return err
	}
	return os.Rename(file.Name(), name)
}

func verify(name string, part release.Part) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if info.Size() != part.Size {
		return fmt.Errorf("it has %d bytes and should have %d", info.Size(), part.Size)
	}
	sum, err := fileSum(name)
	if err != nil {
		return err
	}
	if sum != part.SHA256 {
		return errors.New("its checksum is not that of the release")
	}
	return nil
}

func fileSum(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// unpack takes the files that the manifest names out of a part, and nothing else.
func unpack(name string, part release.Part, into string) error {
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	if target, plain := part.Files["."]; plain {
		return writeProgram(filepath.Join(into, target), file)
	}
	zipped, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	left := make(map[string]string, len(part.Files))
	for from, target := range part.Files {
		left[from] = target
	}
	archive := tar.NewReader(zipped)
	for len(left) > 0 {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("the archive does not have %v", left)
		}
		if err != nil {
			return err
		}
		from := path.Clean(header.Name)
		target, wanted := left[from]
		if !wanted || header.Typeflag != tar.TypeReg {
			continue
		}
		if err := writeProgram(filepath.Join(into, target), archive); err != nil {
			return err
		}
		delete(left, from)
	}
	return nil
}

func writeProgram(name string, content io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, content)
	return errors.Join(err, file.Chmod(0o755), file.Sync(), file.Close())
}
