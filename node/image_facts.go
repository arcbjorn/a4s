package node

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/remotes"
	remoteerrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/containerd/platforms"
	"github.com/klauspost/compress/zstd"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ImageFacts are what has to be known about an image before a goal can name it.
type ImageFacts struct {
	Digest string `json:"digest"`
	// UID and GID are who it starts as if nobody says otherwise.
	UID int64 `json:"uid"`
	GID int64 `json:"gid"`
}

const (
	// inspectLimit is for an image whose user has to be looked up in its files.
	inspectLimit = 5 * time.Minute
	maxPasswd    = 1 << 20
)

// Inspect finds out what a tag stands for now and who the image runs as. An image can name its
// user, and what number that is only stands in one of its files. So the layers are read for
// those, from the last one down, and no more of them than needed.
//
// Somebody waits for the answer, so a registry that fails for a moment is asked again.
func (r *RegistryImages) Inspect(ctx context.Context, image string) (facts ImageFacts, err error) {
	ctx, cancel := context.WithTimeout(ctx, inspectLimit)
	defer cancel()
	err = untilItHolds(ctx, inspectWaits, func() error {
		facts, err = r.inspect(ctx, image)
		return err
	})
	return facts, err
}

// inspectWaits is for how long a registry is left alone after each failure.
var inspectWaits = []time.Duration{time.Second, 4 * time.Second}

// untilItHolds repeats what fails for a reason that may be gone soon, once after each wait.
func untilItHolds(ctx context.Context, waits []time.Duration, try func() error) error {
	err := try()
	for _, wait := range waits {
		if !passing(err) {
			break
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		err = try()
	}
	return err
}

// passing reports whether a registry may answer differently in a moment: it is overloaded, or
// the connection to it broke. A name that does not exist is not such a reason.
func passing(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var status remoteerrors.ErrUnexpectedStatus
	if errors.As(err, &status) {
		return status.StatusCode >= 500 || status.StatusCode == http.StatusTooManyRequests || status.StatusCode == http.StatusRequestTimeout
	}
	var name *net.DNSError
	if errors.As(err, &name) && name.IsNotFound {
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (r *RegistryImages) inspect(ctx context.Context, image string) (ImageFacts, error) {
	resolver := registryResolver(ctx, r.Logins, r.options...)
	resolved, root, err := resolver.Resolve(ctx, image)
	if err != nil {
		return ImageFacts{}, fmt.Errorf("look up %s: %w", image, err)
	}
	facts := ImageFacts{Digest: root.Digest.String()}
	fetcher, err := resolver.Fetcher(ctx, resolved)
	if err != nil {
		return facts, fmt.Errorf("look up %s: %w", image, err)
	}
	manifest, err := runnableManifest(ctx, fetcher, root, platforms.Default())
	if err != nil {
		return facts, fmt.Errorf("%s cannot run here: %w", image, err)
	}
	raw, err := fetchManifest(ctx, fetcher, manifest.Config)
	if err != nil {
		return facts, fmt.Errorf("settings of %s: %w", image, err)
	}
	var settings ocispec.Image
	if err := json.Unmarshal(raw, &settings); err != nil {
		return facts, fmt.Errorf("decode the settings of %s: %w", image, err)
	}
	facts.UID, facts.GID, err = imageUser(settings.Config.User, func(name string) ([]byte, error) {
		return lastFile(ctx, fetcher, manifest.Layers, name)
	})
	if err != nil {
		return facts, fmt.Errorf("%s runs as %q: %w", image, settings.Config.User, err)
	}
	return facts, nil
}

// imageUser turns the user of an image into numbers, the way container runtimes do.
func imageUser(named string, read func(name string) ([]byte, error)) (uid, gid int64, err error) {
	if named == "" {
		return 0, 0, nil
	}
	user, group, grouped := strings.Cut(named, ":")
	uid, notNumber := strconv.ParseInt(user, 10, 32)
	known := false
	if notNumber != nil || !grouped {
		accounts, err := read("etc/passwd")
		if err != nil && notNumber != nil {
			return 0, 0, err
		}
		for fields := range entries(accounts, 4) {
			if fields[0] == user || notNumber == nil && fields[2] == user {
				number, errUID := strconv.ParseInt(fields[2], 10, 32)
				first, errGID := strconv.ParseInt(fields[3], 10, 32)
				if errUID == nil && errGID == nil {
					uid, gid, known = number, first, true
					break
				}
			}
		}
		if notNumber != nil && !known {
			return 0, 0, errors.New("its /etc/passwd does not have that user")
		}
	}
	if !grouped {
		// A number without an account has the group 0.
		return uid, gid, nil
	}
	if gid, err = strconv.ParseInt(group, 10, 32); err == nil {
		return uid, gid, nil
	}
	groups, err := read("etc/group")
	if err != nil {
		return 0, 0, err
	}
	for fields := range entries(groups, 3) {
		if fields[0] == group {
			if gid, err = strconv.ParseInt(fields[2], 10, 32); err == nil {
				return uid, gid, nil
			}
		}
	}
	return 0, 0, errors.New("its /etc/group does not have that group")
}

// entries goes through a file like /etc/passwd.
func entries(raw []byte, least int) func(func([]string) bool) {
	return func(yield func([]string) bool) {
		for line := range strings.Lines(string(raw)) {
			if fields := strings.Split(strings.TrimSpace(line), ":"); len(fields) >= least && !yield(fields) {
				return
			}
		}
	}
}

// lastFile returns a file as it is with all layers on top of each other.
func lastFile(ctx context.Context, fetcher remotes.Fetcher, layers []ocispec.Descriptor, name string) ([]byte, error) {
	for _, layer := range slices.Backward(layers) {
		content, found, err := fileInLayer(ctx, fetcher, layer, name)
		if err != nil {
			return nil, fmt.Errorf("read layer %s: %w", layer.Digest, err)
		}
		if found {
			return content, nil
		}
	}
	return nil, fmt.Errorf("it has no /%s", name)
}

func fileInLayer(ctx context.Context, fetcher remotes.Fetcher, layer ocispec.Descriptor, name string) ([]byte, bool, error) {
	body, err := fetcher.Fetch(ctx, layer)
	if err != nil {
		return nil, false, err
	}
	defer body.Close()
	// What is read here decides who a process runs as, so it has to be what the manifest
	// names. That is only known at the end.
	verified := layer.Digest.Verifier()
	unpacked, err := decompressed(bufio.NewReader(io.TeeReader(io.LimitReader(body, layer.Size), verified)))
	if err != nil {
		return nil, false, err
	}
	var content []byte
	found := false
	archive := tar.NewReader(unpacked)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if strings.TrimPrefix(path.Clean("/"+header.Name), "/") == name && header.Typeflag == tar.TypeReg {
			if content, err = io.ReadAll(io.LimitReader(archive, maxPasswd)); err != nil {
				return nil, false, err
			}
			found = true
		}
	}
	if _, err := io.Copy(io.Discard, unpacked); err != nil {
		return nil, false, err
	}
	if !verified.Verified() {
		// A few bytes behind the end of the archive can be left over.
		if _, err := io.Copy(verified, body); err != nil || !verified.Verified() {
			return nil, false, errors.New("it is not what the manifest names")
		}
	}
	return content, found, nil
}

func decompressed(from *bufio.Reader) (io.Reader, error) {
	begin, err := from.Peek(4)
	if err != nil && len(begin) < 4 {
		return nil, err
	}
	switch {
	case begin[0] == 0x1f && begin[1] == 0x8b:
		return gzip.NewReader(from)
	case begin[0] == 0x28 && begin[1] == 0xb5 && begin[2] == 0x2f && begin[3] == 0xfd:
		reader, err := zstd.NewReader(from, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		return reader.IOReadCloser(), nil
	}
	return from, nil
}
