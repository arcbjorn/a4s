package control

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

const (
	maxRoutePath = 128
	// maxBodyKB is one TiB, which is as good as no limit.
	maxBodyKB = 1 << 30
)

// routePathPattern leaves out what a gateway reads as more than a character. There is no
// slash at the end: the path leads to everything below it as well.
var routePathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

// Key identifies a route wherever one is named: in the world, in actions, in evidence and
// in measurements. It is the host, followed by the path if there is one.
func (r RouteSpec) Key() string { return r.Host + r.Path }

// Key is the same for a route that is served.
func (r Route) Key() string { return r.Host + r.Path }

// Key is the same for what a gateway is given.
func (s RouteSnapshot) Key() string { return s.Host + s.Path }

// splitRouteKey takes a key apart. No host has a slash.
func splitRouteKey(key string) (host, path string) {
	if at := strings.IndexByte(key, '/'); at >= 0 {
		return key[:at], key[at:]
	}
	return key, ""
}

func (r RouteSpec) validatePath() error {
	if strings.Contains(r.Host, "/") {
		return fmt.Errorf("route host %q has a slash; what follows the host belongs into path", r.Host)
	}
	if r.Path == "" {
		return nil
	}
	if len(r.Path) > maxRoutePath || !routePathPattern.MatchString(r.Path) || path.Clean(r.Path) != r.Path {
		return fmt.Errorf("route path %q must be plain and absolute, without a slash at its end", r.Path)
	}
	if r.Node == "" {
		// Otherwise a4s could pick another one than the rest of the host is served by,
		// and visitors come to one only.
		return fmt.Errorf("a route with a path must name its node")
	}
	return nil
}

// checkSharedHost makes sure that two goals can be served under one host: by one gateway,
// on one port, for the same visitors.
func checkSharedHost(route, other RouteSpec, owner string) error {
	name, shared := sharedName(route, other)
	if !shared {
		return nil
	}
	if strings.EqualFold(route.Path, other.Path) {
		return ownedError("route host", name+route.Path, owner)
	}
	if route.Port != other.Port || route.Exposure != other.Exposure || route.Node != other.Node {
		return fmt.Errorf("route %q shares its host with goal %q and must have the same port, exposure, and node",
			name+route.Path, owner)
	}
	return nil
}
