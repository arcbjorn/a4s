package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/pkg/reference"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/arcbjorn/a4s/control"
)

// ImageLookup finds out what a registry has under the rule a goal follows it by.
//
// A node does this and not the server, because the login for a registry is on the nodes
// that pull from it and nowhere else.
type ImageLookup interface {
	Lookup(ctx context.Context, image string, update control.ImageUpdate) (control.ResolvedImage, error)
}

const (
	// lookupLimit has to stay below the time the server waits for the answer.
	lookupLimit = 20 * time.Second
	// maxManifest is what containerd reads of one as well.
	maxManifest = 4 << 20
	maxTagPages = 100
	maxTagPage  = 8 << 20
)

// RegistryImages asks the registries themselves, with the logins this node has.
type RegistryImages struct {
	Logins *RegistryLogins
	// options reach a registry in a test.
	options []docker.RegistryOpt
}

// registryHosts reaches registries over TLS and logs in where the node has a login for
// that host. The password goes to the registry's own token service and nowhere else.
func registryHosts(ctx context.Context, logins *RegistryLogins, more ...docker.RegistryOpt) docker.RegistryHosts {
	authorizer := docker.NewDockerAuthorizer(docker.WithAuthCreds(func(host string) (string, string, error) {
		return logins.Login(ctx, host)
	}))
	return docker.ConfigureDefaultRegistries(append(slices.Clone(more), docker.WithAuthorizer(authorizer))...)
}

func registryResolver(ctx context.Context, logins *RegistryLogins, more ...docker.RegistryOpt) remotes.Resolver {
	return docker.NewResolver(docker.ResolverOptions{Hosts: registryHosts(ctx, logins, more...)})
}

// Lookup returns the image a rule leads to now. One that this machine could not run,
// because the registry has lost a part of it or never had one for its kind of processor,
// is an error: it would otherwise be found out by replacing something that works.
func (r *RegistryImages) Lookup(ctx context.Context, image string, update control.ImageUpdate) (control.ResolvedImage, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	found := control.ResolvedImage{Tag: update.Tag}
	repository := control.ImageRepository(image)
	if found.Tag == "" {
		tags, err := r.tags(ctx, repository)
		if err != nil {
			return control.ResolvedImage{}, fmt.Errorf("list the tags of %s: %w", repository, err)
		}
		chosen, ok := update.Choose(tags)
		if !ok {
			return control.ResolvedImage{}, fmt.Errorf("%s has no release for versions %q among its %d tags",
				repository, update.Versions, len(tags))
		}
		found.Tag = chosen
	}
	name := repository + ":" + found.Tag
	resolver := registryResolver(ctx, r.Logins, r.options...)
	resolved, root, err := resolver.Resolve(ctx, name)
	if err != nil {
		return control.ResolvedImage{}, fmt.Errorf("look up %s: %w", name, err)
	}
	found.Digest = root.Digest.String()
	if repository+"@"+found.Digest == image {
		return found, nil
	}
	fetcher, err := resolver.Fetcher(ctx, resolved)
	if err != nil {
		return control.ResolvedImage{}, fmt.Errorf("look up %s: %w", name, err)
	}
	if err := checkRunnable(ctx, fetcher, root, platforms.Default()); err != nil {
		return control.ResolvedImage{}, fmt.Errorf("%s points at %s, which cannot run here: %w", name, found.Digest, err)
	}
	return found, nil
}

// checkRunnable fetches the manifest a machine would run, through the index if there is
// one, and checks that it lists something to run.
func checkRunnable(ctx context.Context, fetcher remotes.Fetcher, root ocispec.Descriptor, machine platforms.MatchComparer) error {
	_, err := runnableManifest(ctx, fetcher, root, machine)
	return err
}

// runnableManifest is the manifest that checkRunnable has looked at.
func runnableManifest(ctx context.Context, fetcher remotes.Fetcher, root ocispec.Descriptor, machine platforms.MatchComparer) (ocispec.Manifest, error) {
	var manifest ocispec.Manifest
	if !images.IsIndexType(root.MediaType) && !images.IsManifestType(root.MediaType) {
		return manifest, fmt.Errorf("%q is not an image", root.MediaType)
	}
	raw, err := fetchManifest(ctx, fetcher, root)
	if err != nil {
		return manifest, err
	}
	if images.IsIndexType(root.MediaType) {
		var index ocispec.Index
		if err := json.Unmarshal(raw, &index); err != nil {
			return manifest, fmt.Errorf("decode the image index: %w", err)
		}
		fitting := slices.DeleteFunc(index.Manifests, func(entry ocispec.Descriptor) bool {
			return entry.Platform == nil || !machine.Match(*entry.Platform) || !images.IsManifestType(entry.MediaType)
		})
		if len(fitting) == 0 {
			return manifest, errors.New("it has no image for this kind of machine")
		}
		best := slices.MinFunc(fitting, func(a, b ocispec.Descriptor) int {
			switch {
			case machine.Less(*a.Platform, *b.Platform):
				return -1
			case machine.Less(*b.Platform, *a.Platform):
				return 1
			}
			return 0
		})
		if raw, err = fetchManifest(ctx, fetcher, best); err != nil {
			return manifest, fmt.Errorf("the part for this kind of machine: %w", err)
		}
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, fmt.Errorf("decode the image manifest: %w", err)
	}
	if manifest.Config.Digest == "" || len(manifest.Layers) == 0 {
		return manifest, errors.New("its manifest lists nothing to run")
	}
	return manifest, nil
}

// fetchManifest reads a small document of a registry and checks that it is the one asked
// for.
func fetchManifest(ctx context.Context, fetcher remotes.Fetcher, wanted ocispec.Descriptor) ([]byte, error) {
	raw, err := fetchSmall(ctx, fetcher, wanted)
	if errdefs.IsNotFound(err) {
		return nil, fmt.Errorf("the registry does not have %s", wanted.Digest)
	}
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", wanted.Digest, err)
	}
	if got := digest.FromBytes(raw); got != wanted.Digest {
		return nil, fmt.Errorf("the registry sent %s instead of %s", got, wanted.Digest)
	}
	return raw, nil
}

func fetchSmall(ctx context.Context, fetcher remotes.Fetcher, wanted ocispec.Descriptor) ([]byte, error) {
	body, err := fetcher.Fetch(ctx, wanted)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxManifest+1))
	if err == nil && len(raw) > maxManifest {
		err = fmt.Errorf("it is larger than %d bytes", maxManifest)
	}
	return raw, err
}

// tags lists what a repository has. containerd has nothing for it, because pulling an
// image needs no list.
func (r *RegistryImages) tags(ctx context.Context, repository string) ([]string, error) {
	spec, err := reference.Parse(repository)
	if err != nil {
		return nil, err
	}
	hosts, err := registryHosts(ctx, r.Logins, r.options...)(spec.Hostname())
	if err != nil {
		return nil, err
	}
	host := hosts[0]
	next := &url.URL{
		Scheme: host.Scheme, Host: host.Host, RawQuery: "n=1000",
		Path: host.Path + "/" + strings.TrimPrefix(spec.Locator, spec.Hostname()+"/") + "/tags/list",
	}
	var tags []string
	for range maxTagPages {
		page, more, err := tagPage(ctx, host, next)
		if err != nil {
			return nil, err
		}
		tags = append(tags, page...)
		if more == nil {
			return tags, nil
		}
		next = more
	}
	return nil, fmt.Errorf("it has more than %d pages of tags", maxTagPages)
}

// tagPage reads one page of the list, and returns where the next one is.
func tagPage(ctx context.Context, host docker.RegistryHost, page *url.URL) ([]string, *url.URL, error) {
	response, err := askRegistry(ctx, host, page)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("the registry answered %s", response.Status)
	}
	var list struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxTagPage)).Decode(&list); err != nil {
		return nil, nil, fmt.Errorf("decode the list: %w", err)
	}
	target, relation, _ := strings.Cut(response.Header.Get("Link"), ">")
	if !strings.HasPrefix(target, "<") || !strings.Contains(relation, `rel="next"`) {
		return list.Tags, nil, nil
	}
	next, err := page.Parse(strings.TrimPrefix(target, "<"))
	if err != nil {
		return nil, nil, fmt.Errorf("the next page of the list: %w", err)
	}
	// The login goes along, so it does not go anywhere else.
	if next.Scheme != page.Scheme || next.Host != page.Host {
		return nil, nil, fmt.Errorf("the next page of the list is on another host, %s", next.Host)
	}
	return list.Tags, next, nil
}

// askRegistry makes a request, and makes it again once the registry has said what login
// it wants.
func askRegistry(ctx context.Context, host docker.RegistryHost, address *url.URL) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
		if err != nil {
			return nil, err
		}
		if err := host.Authorizer.Authorize(ctx, request); err != nil {
			return nil, err
		}
		response, err := host.Client.Do(request)
		if err != nil || response.StatusCode != http.StatusUnauthorized || attempt > 0 {
			return response, err
		}
		response.Body.Close()
		if err := host.Authorizer.AddResponses(ctx, []*http.Response{response}); err != nil {
			return nil, err
		}
	}
}
