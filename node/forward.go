package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// DefaultGatewaySockets is where the gateway finds copies on other nodes, unless the
// addresses of all copies have a directory anyway.
const DefaultGatewaySockets = "/run/a4s-gateway"

// gatewaySocket is where the gateway reaches a copy on another node. Restarting this
// process changes nothing about it. A copy that is replaced has a new address and so a
// new socket: the gateway keeps connections for later, and one that leads to the old
// copy must not be taken for the new one.
func gatewaySocket(dir string, route control.RouteSnapshot, copy control.Endpoint) string {
	name := sha256.Sum256(fmt.Appendf(nil, "%q %d %q %q %s", route.Key(), route.Port, copy.Node, copy.Allocation, copy.HostPort()))
	return filepath.Join(dir, "copy-"+hex.EncodeToString(name[:12])+".sock")
}

var gatewaySocketName = regexp.MustCompile(`^copy-[0-9a-f]{24}\.sock$`)

// maxSocketPath is what fits into a socket address on Linux.
const maxSocketPath = 107

// Forwarder passes requests of this node's gateway on to copies on other nodes.
//
// The gateway sees a socket per copy and balances between them and the copies here.
// Behind it, this node opens a connection to the node of that copy, and says for
// which route. That node lets it in if it was told that the route is served here.
//
// If the copy cannot be reached, the next one of the same route is asked. Nothing of
// the request was read by then, so this is safe for one that must not be repeated,
// where the gateway itself would have to give up.
type Forwarder struct {
	services *Services
	dir      string
	now      func() time.Time

	mu      sync.Mutex
	sockets map[string]*forwardSocket
	swept   bool
}

type forwardSocket struct {
	*net.UnixListener
	// route and copies are what to do with a connection: the first of the copies is
	// the one the gateway meant.
	route  string
	copies []control.Endpoint
	// workload is what they are copies of.
	workload string
	// unused is since when no route leads here. Requests the gateway has already
	// taken may still come.
	unused time.Time
}

// NewForwarder uses the connections between nodes. The directory has to be one that
// the gateway can read.
func NewForwarder(services *Services, dir string) (*Forwarder, error) {
	if !upstreamDirectory.MatchString(dir) || filepath.Clean(dir) != dir {
		return nil, fmt.Errorf("the gateway's sockets need a plain absolute path, not %q", dir)
	}
	if path := gatewaySocket(dir, control.RouteSnapshot{}, control.Endpoint{}); len(path) > maxSocketPath {
		return nil, fmt.Errorf("the path %q is too long for a socket", path)
	}
	return &Forwarder{services: services, dir: dir, now: time.Now, sockets: map[string]*forwardSocket{}}, nil
}

// Carries reports whether a copy is one this node forwards to.
func (f *Forwarder) Carries(copy control.Endpoint) bool {
	return f != nil && copy.Node != "" && copy.Node != f.services.config.NodeID && copy.Allocation != ""
}

// Apply opens a socket for every copy on another node that these routes lead to. The
// others are closed after a while. Doing it again repairs what is missing.
func (f *Forwarder) Apply(routes []control.RouteSnapshot) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	wanted := map[string]*forwardSocket{}
	for _, route := range routes {
		for i, copy := range route.Endpoints {
			if f.Carries(copy) {
				// Whoever stands in is a different one for each copy, so that no
				// single one gets all requests of a node that is gone.
				wanted[gatewaySocket(f.dir, route, copy)] = &forwardSocket{
					route: route.Key(), workload: route.Workload,
					copies: slices.Concat(route.Endpoints[i:], route.Endpoints[:i]),
				}
			}
		}
	}
	if err := f.sweep(len(wanted) > 0); err != nil {
		return err
	}
	for path, socket := range f.sockets {
		if wanted[path] != nil {
			socket.unused = time.Time{}
			continue
		}
		if socket.unused.IsZero() {
			socket.unused = f.now()
		}
		if f.now().Sub(socket.unused) >= upstreamGrace {
			_ = socket.Close()
			delete(f.sockets, path)
		}
	}
	for path, next := range wanted {
		socket := f.sockets[path]
		if _, err := os.Lstat(path); socket != nil && errors.Is(err, fs.ErrNotExist) {
			// Somebody cleaned up.
			_ = socket.Close()
			socket = nil
		}
		if socket != nil {
			socket.route, socket.workload, socket.copies = next.route, next.workload, next.copies
			continue
		}
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			return fmt.Errorf("open a way to a copy on another node: %w", err)
		}
		// The gateway runs as another user. Whoever is on this host reaches the
		// copies on it as well.
		if err := os.Chmod(path, 0o666); err != nil {
			_ = listener.Close()
			return fmt.Errorf("open a way to a copy on another node: %w", err)
		}
		next.UnixListener = listener
		f.sockets[path] = next
		go f.accept(next)
	}
	return nil
}

// sweep prepares the directory, and once removes the sockets of a process before
// this one, which nobody answers at.
func (f *Forwarder) sweep(create bool) error {
	if create {
		if err := os.MkdirAll(f.dir, 0o755); err != nil {
			return fmt.Errorf("create the directory for the gateway's sockets: %w", err)
		}
		if err := os.Chmod(f.dir, 0o755); err != nil {
			return fmt.Errorf("open the directory for the gateway's sockets: %w", err)
		}
	}
	if f.swept {
		return nil
	}
	entries, err := os.ReadDir(f.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the directory for the gateway's sockets: %w", err)
	}
	for _, entry := range entries {
		if !gatewaySocketName.MatchString(entry.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(f.dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove an old socket of the gateway: %w", err)
		}
	}
	f.swept = true
	return nil
}

// Close stops taking requests. The ones under way end with the connections between
// the nodes.
func (f *Forwarder) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for path, socket := range f.sockets {
		_ = socket.Close()
		delete(f.sockets, path)
	}
	return nil
}

func (f *Forwarder) accept(socket *forwardSocket) {
	for {
		conn, err := socket.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go f.carry(conn, socket)
	}
}

// carry connects the gateway to the copy it meant, or else to another one.
func (f *Forwarder) carry(conn *net.UnixConn, socket *forwardSocket) {
	defer conn.Close()
	f.mu.Lock()
	route, workload, copies := socket.route, socket.workload, socket.copies
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var failures []error
	for _, copy := range f.services.inOrder(copies) {
		var from callerConn = conn
		if copy != copies[0] {
			from = &lastRequest{UnixConn: conn}
		}
		var err error
		if f.Carries(copy) {
			err = f.services.forward(ctx, conn, from, copy, serviceCall{
				workload: workload, port: copy.Port, route: route, allocation: copy.Allocation,
			})
		} else {
			err = f.services.passLocally(ctx, conn, from, workload, copy)
		}
		if err == nil {
			return
		}
		failures = append(failures, fmt.Errorf("%s on node %q: %w", copy.Allocation, copy.Node, err))
	}
	f.services.mu.Lock()
	f.services.report("a request for "+route+" could not be passed on", errors.Join(failures...))
	f.services.mu.Unlock()
}

// inOrder puts the copies on nodes that did not answer lately last. When the pause of
// such a node is over, one connection tries it, and the others go on without it.
func (s *Services) inOrder(copies []control.Endpoint) []control.Endpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ready, failed []control.Endpoint
	for i, copy := range copies {
		peer := s.beyond[copy.Node]
		switch {
		case peer == nil || peer.failedAt.IsZero():
			ready = append(ready, copy)
		case i == 0 && time.Since(peer.failedAt) >= servicePeerPause:
			peer.failedAt = time.Now()
			ready = append(ready, copy)
		default:
			failed = append(failed, copy)
		}
	}
	return append(ready, failed...)
}

// forward connects the gateway to a copy on another node, and returns when that
// connection has ended. An error means that nothing was sent and another copy can be
// asked.
func (s *Services) forward(ctx context.Context, conn *net.UnixConn, from callerConn, copy control.Endpoint,
	call serviceCall) error {

	stream, err := s.open(ctx, copy.Node, call, from)
	if err != nil {
		return err
	}
	defer stream.Close()
	_, _ = io.Copy(conn, stream)
	return nil
}

// passLocally connects the gateway to a copy on this node, in place of one elsewhere.
func (s *Services) passLocally(ctx context.Context, conn *net.UnixConn, from callerConn, workload string,
	copy control.Endpoint) error {

	if !slices.ContainsFunc(s.config.Allocations(), func(held FilteredAllocation) bool {
		return held.ID == copy.Allocation && held.Workload == workload && held.Address == copy.Address
	}) {
		return errors.New("it is not here any more")
	}
	dialer := net.Dialer{Timeout: serviceDialTimeout / 2}
	dialed, err := dialer.DialContext(ctx, "tcp4", copy.HostPort())
	if err != nil {
		return err
	}
	defer dialed.Close()
	go func() {
		if _, err := io.Copy(dialed, from); err == nil {
			_ = dialed.(*net.TCPConn).CloseWrite()
		} else {
			_ = dialed.Close()
		}
	}()
	_, _ = io.Copy(conn, dialed)
	return nil
}

// lastRequest asks a copy that stands in for another to end the connection with its
// answer. The gateway keeps a connection for its next requests otherwise, and those
// would go on to the wrong copy long after the right one is back.
//
// What the gateway sends is HTTP/1.1. The header is added to the first request, and no
// other follows. One that names a Connection itself, as a WebSocket does, is left
// alone: its connection is not used again either.
type lastRequest struct {
	*net.UnixConn
	rest io.Reader
}

func (r *lastRequest) Read(buffer []byte) (int, error) {
	if r.rest == nil {
		r.rest = closing(bufio.NewReaderSize(r.UnixConn, 64<<10))
	}
	return r.rest.Read(buffer)
}

func closing(request *bufio.Reader) io.Reader {
	for {
		head, _ := request.Peek(request.Buffered())
		if end := bytes.Index(head, []byte("\r\n\r\n")); end >= 0 {
			if bytes.Contains(bytes.ToLower(head[:end]), []byte("\r\nconnection:")) {
				return request
			}
			line, _ := request.ReadBytes('\n')
			return io.MultiReader(bytes.NewReader(line), strings.NewReader("Connection: close\r\n"), request)
		}
		if _, err := request.Peek(len(head) + 1); err != nil {
			// It ended, or its head is longer than anybody accepts.
			return request
		}
	}
}
