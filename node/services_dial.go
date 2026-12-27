package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	"github.com/arcbjorn/a4s/control"
)

// Dial connects a workload of this node to a service, wherever its copies are. It is for what
// the node does in the name of a workload, and the policy of the service is asked about that
// workload.
func (s *Services) Dial(ctx context.Context, caller, workload string) (net.Conn, error) {
	s.mu.Lock()
	records := s.zone.Records[control.ServiceName(workload)]
	callee, _, _ := control.SplitReplicaName(workload)
	_, port := s.remote(workload)
	s.next++
	turn := s.next
	s.mu.Unlock()

	var local []control.ResolvedEndpoint
	for _, endpoint := range records {
		if endpoint.Local {
			local = append(local, endpoint)
		}
	}
	var failures []error
	for i := range local {
		endpoint := local[(i+turn)%len(local)]
		if s.config.Admits != nil {
			// A copy here sees the node, which its own rules let through.
			if err := s.config.Admits(caller, "", callee, endpoint.Port); err != nil {
				return nil, err
			}
		}
		dialer := net.Dialer{Timeout: serviceDialTimeout}
		conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(endpoint.Address, strconv.Itoa(endpoint.Port)))
		if err == nil {
			return conn, nil
		}
		failures = append(failures, err)
	}
	if port > 0 {
		call := s.callFor(workload, caller)
		for _, id := range s.candidates(workload) {
			near, far := net.Pipe()
			// The stream outlives this call, and ends when the connection is closed.
			stream, err := s.open(context.WithoutCancel(ctx), id, call, far)
			if err != nil {
				_, _ = near.Close(), far.Close()
				failures = append(failures, fmt.Errorf("node %q: %w", id, err))
				continue
			}
			end := func() { _, _ = stream.Close(), far.Close() }
			go func() {
				defer end()
				_, _ = io.Copy(far, stream)
			}()
			return &streamConn{Conn: near, end: end}, nil
		}
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("workload %s has no replica that is ready", workload)
	}
	return nil, errors.Join(failures...)
}

// streamConn ends the stream to the other node as soon as nobody wants it, and not when the next
// bytes arrive from there.
type streamConn struct {
	net.Conn
	end func()
}

func (c *streamConn) Close() error {
	err := c.Conn.Close()
	c.end()
	return err
}
