package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// upstreamFiles keeps the address of every copy a route leads to in a file of its
// own, which Caddy reads for each request.
//
// Every change of Caddy's configuration makes it open new listeners and close the
// old ones, and a connection that arrives in between can be closed without an
// answer. With the addresses outside of it, the configuration stays the same while
// copies are replaced, and Caddy skips one it already runs. The files need nobody to
// serve them, so a node that is down changes nothing for the gateway.
//
// The files hold what the server authorized and nothing else, as the configuration
// does. Only the node writes them.
type upstreamFiles struct {
	dir string
	// unused is since when no route has needed a file that is still there.
	unused map[string]time.Time
	now    func() time.Time
}

// upstreamGrace is for how long a file stays that no route needs any more. Caddy goes on
// with the requests it has when it is given another configuration, and those read the
// address only when they are passed on.
const upstreamGrace = 30 * time.Second

// upstreamDirectory is what may be named inside a placeholder of Caddy's.
var upstreamDirectory = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)

// upstreamHost is a host that can be part of a file name as it is.
var upstreamHost = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9*._-]*$`)

func openUpstreamFiles(dir string) (*upstreamFiles, error) {
	if !upstreamDirectory.MatchString(dir) || filepath.Clean(dir) != dir {
		return nil, fmt.Errorf("the gateway's upstream directory must be a plain absolute path, not %q", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create upstream directory: %w", err)
	}
	// Caddy runs as another user, whatever the umask of this process says.
	if err := os.Chmod(dir, 0o755); err != nil {
		return nil, fmt.Errorf("open upstream directory to the gateway: %w", err)
	}
	return &upstreamFiles{dir: dir, now: time.Now}, nil
}

// serves reports whether a route's addresses can be kept in files. The weights of a
// canary belong to positions in the configuration, so its addresses stay there too.
func (u *upstreamFiles) serves(snapshot control.RouteSnapshot) bool {
	return u != nil && len(snapshot.Endpoints) > 0 && len(weightedUpstreams(snapshot)) == 0 &&
		upstreamHost.MatchString(snapshot.Host)
}

func (u *upstreamFiles) path(snapshot control.RouteSnapshot, slot int) string {
	name := snapshot.Host
	if snapshot.Path != "" {
		path := sha256.Sum256([]byte(snapshot.Path))
		name += "_" + hex.EncodeToString(path[:8])
	}
	return filepath.Join(u.dir, fmt.Sprintf("%s_%d.%d", name, snapshot.Port, slot))
}

// slots is how many upstreams the configuration has for a route. It never shrinks
// while the route is there: an update of several copies stops one before the next
// starts, and that must not change the configuration. What is known about it is the
// files, so a restarted node goes on with the same number.
func (u *upstreamFiles) slots(snapshot control.RouteSnapshot) (int, error) {
	count := len(snapshot.Endpoints)
	for ; ; count++ {
		if _, err := os.Lstat(u.path(snapshot, count)); errors.Is(err, fs.ErrNotExist) {
			return count, nil
		} else if err != nil {
			return 0, fmt.Errorf("read upstream directory: %w", err)
		}
	}
}

// dials are the addresses for the configuration: placeholders which Caddy replaces
// by what the files say, again for every attempt.
func (u *upstreamFiles) dials(snapshot control.RouteSnapshot) ([]string, error) {
	count, err := u.slots(snapshot)
	if err != nil {
		return nil, err
	}
	dials := make([]string, count)
	for slot := range dials {
		dials[slot] = "{file." + u.path(snapshot, slot) + "}"
	}
	return dials, nil
}

// wanted is the content of every file. Slots beyond the number of copies repeat
// them, so each leads somewhere.
func (u *upstreamFiles) wanted(snapshots []control.RouteSnapshot,
	dial func(control.RouteSnapshot, control.Endpoint) string) (map[string]string, error) {

	files := map[string]string{}
	if u == nil {
		return files, nil
	}
	for _, snapshot := range snapshots {
		if !u.serves(snapshot) {
			continue
		}
		count, err := u.slots(snapshot)
		if err != nil {
			return nil, err
		}
		for slot := range count {
			files[u.path(snapshot, slot)] = dial(snapshot, snapshot.Endpoints[slot%len(snapshot.Endpoints)])
		}
	}
	return files, nil
}

// write puts the addresses in place, each in one step. One that is right already is
// not touched.
func (u *upstreamFiles) write(files map[string]string) error {
	for path, address := range files {
		if held, err := os.ReadFile(path); err == nil && string(held) == address {
			continue
		}
		if err := fsutil.WriteFileAtomic(path, []byte(address), 0o644); err != nil {
			return fmt.Errorf("write upstream: %w", err)
		}
	}
	return nil
}

// same reports whether every file says what it should.
func (u *upstreamFiles) same(files map[string]string) (bool, error) {
	for path, address := range files {
		held, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read upstream: %w", err)
		}
		if string(held) != address {
			return false, nil
		}
	}
	return true, nil
}

// prune removes what no route has used for a while. It comes after the configuration
// that stopped naming those files, and again whenever that is compared.
func (u *upstreamFiles) prune(files map[string]string) error {
	if u == nil {
		return nil
	}
	entries, err := os.ReadDir(u.dir)
	if err != nil {
		return fmt.Errorf("read upstream directory: %w", err)
	}
	before, now := u.unused, u.now()
	u.unused = map[string]time.Time{}
	for _, entry := range entries {
		path := filepath.Join(u.dir, entry.Name())
		if _, used := files[path]; used || !upstreamName(entry.Name()) {
			continue
		}
		since, known := before[path]
		if !known {
			since = now
		}
		if now.Sub(since) < upstreamGrace {
			u.unused[path] = since
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove upstream: %w", err)
		}
	}
	return nil
}

// upstreamName tells the files made here, finished or not, from anything else that
// an operator may have put into the directory.
func upstreamName(name string) bool { return upstreamFile.MatchString(name) }

var upstreamFile = regexp.MustCompile(`^\.?[A-Za-z0-9*][A-Za-z0-9*._-]*_[0-9]+\.[0-9]+(\.tmp-[0-9]+)?$`)

// failDuration is for how long Caddy avoids an upstream that it could not reach.
//
// It counts per position, not per address. Positions can lead to the same copy, and
// one that is avoided may lead to a healthy copy a moment later. So it has to end
// while a request is still being tried.
const failDuration = "2s"
