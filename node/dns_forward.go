package node

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// dnsPatience is how long one name server has before the next is asked as well.
	dnsPatience = time.Second
	// dnsDeadline is when a lookup is given up. libc waits five seconds, and an answer
	// that says so is better than none.
	dnsDeadline = 4 * time.Second
	// dnsAttempts is how often a lookup is sent, so that one lost packet is no failure.
	dnsAttempts = 4
	// dnsIdle is how long a connection may stay open without a question.
	dnsIdle = 10 * time.Second
	// What is being passed on at the same time, together and for one container. Beyond
	// that a question is dropped, and libc asks again.
	maxDNSForwards          = 512
	maxDNSForwardsPerClient = 128
	// maxDNSDatagram is the longest answer that is taken over UDP. No client in use says
	// that it takes a longer one.
	maxDNSDatagram = 4096
	// dnsReportInterval keeps an outage of the name servers to one line in the log at a time.
	dnsReportInterval = time.Minute
)

// beyond decides what becomes of a name that is not in the service zone, and reports whether
// the question is to be passed on.
//
// A container that may not ask for such names is told that there is none. Every libc takes
// that for an answer. After a refusal, that of Alpine waits for another server until it gives
// up, and a program that is locked in would seem to hang.
func (r *Resolver) beyond(response []byte, client netip.Addr) bool {
	if !refused(response) {
		return false
	}
	switch r.passes(response, client) {
	case LookupAll:
		return true
	case LookupAddresses:
		_, _, _, kind, err := parseQuestion(response)
		if err == nil && (kind == 1 || kind == 28) { // A, AAAA
			return true
		}
		// The name is there, and there is nothing of this type. A client that asks for more
		// than an address goes on with the address.
		response[3] &= 0xf0
		return false
	}
	if len(r.Upstreams) > 0 && r.Clients.IsValid() && r.Clients.Contains(client.Unmap()) {
		response[3] = response[3]&0xf0 | 3 // NXDOMAIN
	}
	return false
}

// passes reports what a client may ask about a name outside the service zone. Only the
// containers of this node may, and the node itself: a server that looks names up for
// everybody is used to flood others.
func (r *Resolver) passes(question []byte, client netip.Addr) Verdict {
	client = client.Unmap()
	switch {
	case len(r.Upstreams) == 0:
		return LookupNothing
	case client.IsLoopback():
		return LookupAll
	case !r.Clients.IsValid() || !r.Clients.Contains(client):
		return LookupNothing
	case r.Outside == nil:
		return LookupAll
	}
	_, _, name, _, err := parseQuestion(question)
	if err != nil {
		return LookupNothing
	}
	return r.Outside(client, name)
}

// passOn has a name server of the host answer a query. The query goes out as it came, so
// whatever a client asks for and however it says so keeps working.
//
// Before the client gets an answer, the way to the addresses in it is opened if its policy
// names the host.
func (r *Resolver) passOn(network string, query []byte, client netip.Addr) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), dnsDeadline)
	defer cancel()
	answer, err := r.ask(ctx, network, query)
	if err != nil {
		r.report(err)
		return lookupFailure(query)
	}
	if r.Learn == nil {
		return answer
	}
	if _, _, name, _, err := parseQuestion(query); err == nil {
		if err := r.Learn(ctx, client, name, addressesIn(answer)); err != nil {
			// A container can have this happen as often as it likes.
			if now, last := time.Now().UnixNano(), r.learnReport.Load(); r.Logger != nil && now-last > int64(dnsReportInterval) && r.learnReport.CompareAndSwap(last, now) {
				r.Logger.Warn("cannot open the way to a host", slog.String("host", name), slog.Any("error", err))
			}
			return lookupFailure(query)
		}
	}
	return answer
}

// ask puts a query to the name servers in turn, beginning with the one that answered last.
// The next one is asked when one refuses, and when one is slow. The first answer that says
// something about the name counts.
func (r *Resolver) ask(ctx context.Context, network string, query []byte) ([]byte, error) {
	type reply struct {
		server  int
		message []byte
		err     error
	}
	// Leaving cancels what is still under way.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	attempts, first := max(dnsAttempts, len(r.Upstreams)), int(r.preferred.Load())
	replies := make(chan reply, attempts)
	sent, pending := 0, 0
	send := func() {
		server := (first + sent) % len(r.Upstreams)
		sent++
		pending++
		go func() {
			message, err := askOnce(ctx, network, r.Upstreams[server], query)
			replies <- reply{server, message, err}
		}()
	}
	send()
	timer := time.NewTicker(dnsPatience)
	defer timer.Stop()

	var unhelpful []byte
	var failed []error
	for declined := 0; ; {
		select {
		case got := <-replies:
			pending--
			switch {
			case got.err != nil:
				failed = append(failed, got.err)
			case saysSomething(got.message):
				r.preferred.Store(int32(got.server))
				return got.message, nil
			default:
				unhelpful = got.message
				declined++
			}
			if declined >= len(r.Upstreams) {
				return unhelpful, nil
			}
			if sent < attempts && ctx.Err() == nil {
				send()
				timer.Reset(dnsPatience)
			} else if pending == 0 {
				if unhelpful != nil {
					return unhelpful, nil
				}
				return nil, errors.Join(failed...)
			}
		case <-timer.C:
			if sent < attempts {
				send()
			}
		}
	}
}

// saysSomething tells an answer about the name, "no such name" included, from a server
// that could not or would not look it up.
func saysSomething(message []byte) bool {
	code := message[3] & 0x0f
	return code == 0 || code == 3
}

// askOnce asks one name server once.
func askOnce(ctx context.Context, network string, server netip.AddrPort, query []byte) ([]byte, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, server.String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	// A new id and a new port for each question, and only an answer to it is taken.
	// Otherwise whoever guesses the client's could answer in the server's name.
	message := append([]byte(nil), query...)
	if _, err := rand.Read(message[:2]); err != nil {
		return nil, err
	}
	stream := network == "tcp"
	if stream {
		err = writeDNSFrame(conn, message)
	} else {
		_, err = conn.Write(message)
	}
	if err != nil {
		return nil, fmt.Errorf("ask name server %s: %w", server, err)
	}
	for {
		var reply []byte
		if stream {
			reply, err = readDNSFrame(conn)
		} else {
			buffer := make([]byte, maxDNSDatagram+1)
			var n int
			n, err = conn.Read(buffer)
			reply = buffer[:n]
		}
		if err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return nil, fmt.Errorf("name server %s: %w", server, err)
		}
		if answers(reply, message) {
			copy(reply, query[:2])
			if !stream && len(reply) > maxDNSDatagram {
				return cutShort(reply), nil
			}
			return reply, nil
		}
		if stream {
			return nil, fmt.Errorf("name server %s answered another question", server)
		}
	}
}

// cutShort leaves the question of an answer, and has the client come back for the rest over
// TCP.
func cutShort(reply []byte) []byte {
	_, question, _, _, err := parseQuestion(reply)
	if err != nil {
		return reply
	}
	reply = reply[:12+len(question)]
	reply[2] |= 0x02
	clear(reply[6:12])
	return reply
}

// answers reports whether a message is the reply to a query.
func answers(reply, query []byte) bool {
	if len(reply) < 12 || reply[0] != query[0] || reply[1] != query[1] || reply[2]&0x80 == 0 {
		return false
	}
	_, _, got, gotType, err := parseQuestion(reply)
	if err != nil {
		return false
	}
	_, _, want, wantType, err := parseQuestion(query)
	return err == nil && strings.EqualFold(got, want) && gotType == wantType
}

// lookupFailure says that a name could not be looked up, which is not that there is none.
func lookupFailure(query []byte) []byte {
	header, question, _, _, err := parseQuestion(query)
	if err != nil {
		return nil
	}
	const serverFailure = 0x8000 | 0x0080 | 0x0002 // an answer, recursion available, SERVFAIL
	response := append([]byte(nil), header[:2]...)
	response = binary.BigEndian.AppendUint16(response, serverFailure|uint16(header[2]&0x01)<<8)
	response = append(response, 0, 1, 0, 0, 0, 0, 0, 0)
	return append(response, question...)
}

// report says that no name server answers, once in a while.
func (r *Resolver) report(err error) {
	r.mu.Lock()
	due := time.Since(r.reported) >= dnsReportInterval
	if due {
		r.reported = time.Now()
	}
	r.mu.Unlock()
	if due && r.Logger != nil {
		r.Logger.Warn("no name server answers, so containers cannot look up names outside a4s", slog.Any("error", err))
	}
}

// serveStream answers queries over TCP. A client comes here with a question whose answer
// was too long for a datagram.
func (r *Resolver) serveStream(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			// Out of file descriptors, most likely. Datagrams are answered meanwhile.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		client := clientAddress(conn.RemoteAddr())
		if !r.intake.enter(client) {
			conn.Close()
			continue
		}
		go func() {
			defer r.intake.leave(client)
			defer conn.Close()
			r.converse(conn, client)
		}()
	}
}

func (r *Resolver) converse(conn net.Conn, client netip.Addr) {
	for {
		_ = conn.SetDeadline(time.Now().Add(dnsIdle))
		query, err := readDNSFrame(conn)
		if err != nil {
			return
		}
		response, err := r.reply(query, maxDNSFrame)
		if err != nil {
			return
		}
		if r.beyond(response, client) {
			response = r.passOn("tcp", query, client)
		}
		if writeDNSFrame(conn, response) != nil {
			return
		}
	}
}

// maxDNSFrame is the longest message that fits the length in front of it.
const maxDNSFrame = 65535

func writeDNSFrame(w io.Writer, message []byte) error {
	// In one write, because some servers answer a length that comes alone with a reset.
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(message))), message...))
	return err
}

func readDNSFrame(r io.Reader) ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return nil, err
	}
	message := make([]byte, binary.BigEndian.Uint16(length[:]))
	_, err := io.ReadFull(r, message)
	return message, err
}

// intake bounds what is under way, so that one container that asks without end does not
// keep the others from asking.
type intake struct {
	mu    sync.Mutex
	total int
	by    map[netip.Addr]int
}

func (i *intake) enter(client netip.Addr) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.total >= maxDNSForwards || i.by[client] >= maxDNSForwardsPerClient {
		return false
	}
	if i.by == nil {
		i.by = map[netip.Addr]int{}
	}
	i.total++
	i.by[client]++
	return true
}

func (i *intake) leave(client netip.Addr) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.total--
	if i.by[client]--; i.by[client] == 0 {
		delete(i.by, client)
	}
}

func clientAddress(address net.Addr) netip.Addr {
	switch address := address.(type) {
	case *net.UDPAddr:
		return address.AddrPort().Addr().Unmap()
	case *net.TCPAddr:
		return address.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}
