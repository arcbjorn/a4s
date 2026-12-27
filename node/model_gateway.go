package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// ModelGatewayPort is where the containers of a node reach the model gateway.
const ModelGatewayPort = 7470

// ModelGatewayName is its name on every node. No workload can have it, because the name of a
// workload has no dot.
const ModelGatewayName = "models.node." + control.ServiceDomain

// ModelGatewayConfig describes what the gateway needs from the rest of the node.
type ModelGatewayConfig struct {
	Meter *ModelMeter
	// Caller tells which copy on this node has an address.
	Caller func(netip.Addr) (DesiredAllocation, bool)
	// Key reads a value from the secrets of a copy.
	Key func(ctx context.Context, entry DesiredAllocation, name, key string) ([]byte, error)
	// Dial connects a workload to another one, if the network policy of that one lets it.
	Dial func(ctx context.Context, caller, workload string) (net.Conn, error)
	// Inside are the networks of the containers and services of this node. A goal cannot name
	// an address in them, where the policy of a workload would not be asked.
	Inside []netip.Prefix
	Logger *slog.Logger
}

// ModelGateway passes requests of workloads on to language models.
//
// A caller is known by its address. A container has a network of its own and no capability to
// take another address or to write packets itself, and an answer only finds its way to whoever
// has the address, so nobody can speak for another workload. That is why a workload needs no
// key here: what it sends in place of one is thrown away.
//
// Prompts and answers pass through memory. They are not written anywhere, and neither is a
// part of them in an error message of the gateway.
type ModelGateway struct {
	config ModelGatewayConfig
	server *http.Server
	// internet refuses every address that is not on the internet, whatever a name leads to.
	// private is for an address that a goal names itself, and workloads for other workloads.
	internet, private, workloads http.RoundTripper

	// running ends when the gateway is closed, and with it every request under way.
	running context.Context
	stop    context.CancelFunc

	mu sync.Mutex
	// active is the number of requests under way.
	active int
	// buffered is how much of the requests is in memory, by workload and in all.
	buffered    map[string]int64
	allBuffered int64
	reported    map[string]time.Time
	// logged counts the lines about each workload since logging began.
	logged  map[string]int
	logging time.Time
}

const (
	// maxModelBody is the longest request, which is also what providers take. All of them
	// together, and those of one workload, may take as much as the node agent can spare: it
	// shares 400 MB with the rest of a4s.
	maxModelBody       = 32 << 20
	maxModelBuffers    = 96 << 20
	maxWorkloadBuffers = 48 << 20
	// maxModelConnections keeps one container from using up the files of the node agent.
	maxModelConnections = 256
	// maxModelLines is how many requests of one workload are logged per minute.
	maxModelLines = 300
	// modelBodyTimeout is how long a client on the same host may take to send a request, and
	// modelWriteTimeout how long to take a piece of the answer.
	modelBodyTimeout  = 30 * time.Second
	modelWriteTimeout = time.Minute
	// modelPatience is how long a provider may think before it begins to answer, and
	// modelDrain how long an answer is read that nobody waits for.
	modelPatience = 30 * time.Minute
	modelDrain    = 10 * time.Minute
	// Closing waits this long for answers, and then for what is left to be counted.
	modelStopTimeout  = 5 * time.Second
	modelCountTimeout = 2 * time.Second
	// modelReportInterval keeps an agent that asks again and again out of the log.
	modelReportInterval = time.Minute
	maxReportedDetail   = 200
)

func NewModelGateway(config ModelGatewayConfig) *ModelGateway {
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	gateway := &ModelGateway{
		config: config, reported: make(map[string]time.Time), buffered: make(map[string]int64), logged: make(map[string]int),
	}
	gateway.running, gateway.stop = context.WithCancel(context.Background())
	transport := func(control func(network, address string, conn syscall.RawConn) error) *http.Transport {
		dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: control}
		return &http.Transport{
			DialContext: dialer.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: modelPatience, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16,
			// Compressed, a stream would arrive in pieces of the compressor's choosing.
			DisableCompression: true,
		}
	}
	gateway.internet, gateway.private = transport(onlyInternet), transport(gateway.notThisNode)
	gateway.workloads = &http.Transport{
		// A connection is judged when it is opened, so it is used once.
		DisableKeepAlives: true, DisableCompression: true, ResponseHeaderTimeout: modelPatience,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			way, _ := ctx.Value(modelWay{}).(modelWay)
			if gateway.config.Dial == nil || way.workload == "" {
				return nil, errors.New("this node cannot connect to workloads")
			}
			return gateway.config.Dial(ctx, way.caller, way.workload)
		},
	}
	gateway.server = &http.Server{
		Handler: gateway, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		ErrorLog: slog.NewLogLogger(config.Logger.Handler(), slog.LevelDebug),
	}
	return gateway
}

// modelWay says between which workloads a connection is.
type modelWay struct{ caller, workload string }

var errNotInternet = errors.New("its name leads to an address that is not on the internet")

// onlyInternet is asked about every address right before the connection, when no name can
// change its mind any more. The gateway is on the host, so without this a name could lead a
// workload to services that only the host reaches.
func onlyInternet(_, address string, _ syscall.RawConn) error {
	at, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if !onInternet(at.Addr()) {
		return errNotInternet
	}
	return nil
}

// notThisNode is asked about an address that a goal names itself. It can be on a private
// network, and not on this node: every container lets its node in, and so do services that
// listen for nobody else.
func (g *ModelGateway) notThisNode(_, address string, _ syscall.RawConn) error {
	at, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return fmt.Errorf("tell whether %s is on this node: %w", at.Addr(), err)
	}
	inside := slices.ContainsFunc(g.config.Inside, func(network netip.Prefix) bool { return network.Contains(at.Addr()) })
	for _, each := range own {
		if prefix, err := netip.ParsePrefix(each.String()); err == nil && prefix.Addr().Unmap() == at.Addr().Unmap() {
			inside = true
		}
	}
	if inside || at.Addr().IsLoopback() {
		return errThisNode
	}
	return nil
}

var errThisNode = errors.New("the address is on this node; name the workload that serves the models instead")

var notInternetRanges = func() []netip.Prefix {
	var ranges []netip.Prefix
	// The last two are IPv4 addresses in another form.
	for _, each := range append(slices.Clone(notInternet), "64:ff9b::/96", "2002::/16") {
		ranges = append(ranges, netip.MustParsePrefix(each))
	}
	return ranges
}()

func onInternet(address netip.Addr) bool {
	address = address.Unmap()
	return address.IsGlobalUnicast() && !address.IsPrivate() &&
		!slices.ContainsFunc(notInternetRanges, func(inner netip.Prefix) bool { return inner.Contains(address) })
}

// ListenAndServe takes requests on an address until the gateway is closed.
func (g *ModelGateway) ListenAndServe(address string) error {
	// The address is that of the bridge, which comes with the first container.
	config := net.ListenConfig{Control: listenEarly}
	listener, err := config.Listen(context.Background(), "tcp", address)
	if err != nil {
		return fmt.Errorf("listen for model requests: %w", err)
	}
	if err := g.server.Serve(&fairListener{Listener: listener, open: make(map[netip.Addr]int)}); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// fairListener takes a number of connections from each address, and closes more than that.
type fairListener struct {
	net.Listener
	mu   sync.Mutex
	open map[netip.Addr]int
}

func (l *fairListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		from := clientAddress(conn.RemoteAddr())
		l.mu.Lock()
		full := l.open[from] >= maxModelConnections
		if !full {
			l.open[from]++
		}
		l.mu.Unlock()
		if !full {
			return &fairConn{Conn: conn, release: sync.OnceFunc(func() { l.leave(from) })}, nil
		}
		_ = conn.Close()
	}
}

func (l *fairListener) leave(from netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[from]--; l.open[from] <= 0 {
		delete(l.open, from)
	}
}

type fairConn struct {
	net.Conn
	release func()
}

func (c *fairConn) Close() error {
	c.release()
	return c.Conn.Close()
}

// Close lets answers that are nearly there arrive, ends the rest, and writes down what all of
// them used.
func (g *ModelGateway) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), modelStopTimeout)
	defer cancel()
	if err := g.server.Shutdown(ctx); err != nil {
		_ = g.server.Close()
	}
	g.stop()
	for end := time.Now().Add(modelCountTimeout); time.Now().Before(end) && g.enter(0) > 0; {
		time.Sleep(5 * time.Millisecond)
	}
	return g.config.Meter.Save()
}

// enter counts requests under way, and returns how many there are.
func (g *ModelGateway) enter(more int) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active += more
	return g.active
}

func (g *ModelGateway) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	g.enter(1)
	defer g.enter(-1)
	// A client that sends nothing, or takes nothing, does not hold a connection for good.
	connection := http.NewResponseController(writer)
	_ = connection.SetReadDeadline(time.Now().Add(modelBodyTimeout))
	_ = connection.SetWriteDeadline(time.Now().Add(modelWriteTimeout))
	defer func() { _ = connection.SetWriteDeadline(time.Now().Add(modelWriteTimeout)) }()

	format := control.ModelFormatOpenAI
	if request.Header.Get("Anthropic-Version") != "" || strings.Contains(request.URL.Path, "/v1/messages") {
		format = control.ModelFormatAnthropic
	}
	refuse := func(status int, kind, message string) { modelError(writer, format, status, kind, "a4s: "+message) }

	from, err := netip.ParseAddrPort(request.RemoteAddr)
	if err != nil {
		refuse(http.StatusForbidden, "permission_error", "the caller is not known")
		return
	}
	entry, known := g.config.Caller(from.Addr().Unmap())
	if !known {
		refuse(http.StatusForbidden, "permission_error", "only workloads of this node can use its model gateway")
		return
	}
	if entry.Group == nil || entry.Group.Models == nil {
		refuse(http.StatusForbidden, "permission_error", fmt.Sprintf("the goal of workload %s allows no models", entry.Workload))
		return
	}
	name, path, _ := strings.Cut(strings.TrimPrefix(request.URL.Path, "/"), "/")
	path = "/" + path
	provider, allowed := entry.Group.Models.Provider(name)
	if !allowed {
		g.report(entry, "provider", name)
		refuse(http.StatusForbidden, "permission_error",
			fmt.Sprintf("the goal of workload %s does not allow the model provider %q", entry.Workload, short(name)))
		return
	}
	endpoint, err := provider.Endpoint()
	if err != nil {
		refuse(http.StatusInternalServerError, "api_error", err.Error())
		return
	}
	// A path that has to be decoded first could mean another one to the provider.
	call, served := findModelCall(endpoint, request.Method, path)
	if !served || request.URL.RawPath != "" {
		refuse(http.StatusNotFound, "not_found_error",
			fmt.Sprintf("the model gateway does not serve %s %s; it serves chat completions, responses, messages, embeddings and the list of models", request.Method, short(request.URL.Path)))
		return
	}
	format = call.format
	pass := &modelPass{
		gateway: g, entry: entry, provider: provider, endpoint: endpoint, call: call, path: path,
		client: request, writer: &clientWriter{ResponseWriter: writer, connection: connection}, refuse: refuse, begun: time.Now(),
	}
	budget := entry.Group.Models.Budget
	if call.list || call.free {
		budget = nil
	}
	ticket, err := g.config.Meter.begin(entry.Workload, budget)
	if err != nil {
		pass.wait(err)
		return
	}
	defer ticket.end()
	// Only the end of an answer says what it used. So with a budget it is read to its end, also
	// when the client has left. Otherwise leaving early would be a way around the budget.
	ctx, cancel := context.WithCancel(g.running)
	defer cancel()
	defer context.AfterFunc(request.Context(), func() {
		if budget == nil {
			cancel()
			return
		}
		time.AfterFunc(modelDrain, cancel)
	})()
	pass.ctx, pass.writer.drains = ctx, budget != nil
	if call.list {
		pass.list()
		return
	}
	pass.run(ticket)
}

func short(text string) string {
	if len(text) > maxReportedDetail {
		return strings.ToValidUTF8(text[:maxReportedDetail], "") + "..."
	}
	return text
}

// clientWriter passes every piece of an answer on at once. A client that takes nothing for a
// while counts as gone.
type clientWriter struct {
	http.ResponseWriter
	connection *http.ResponseController
	// drains says that the answer is read to its end without the client as well.
	drains, gone bool
}

func (w *clientWriter) Write(data []byte) (int, error) {
	if !w.gone {
		_ = w.connection.SetWriteDeadline(time.Now().Add(modelWriteTimeout))
		_, err := w.ResponseWriter.Write(data)
		if err == nil {
			err = w.connection.Flush()
		}
		w.gone = err != nil
	}
	if w.gone && !w.drains {
		return 0, errClientGone
	}
	return len(data), nil
}

var errClientGone = errors.New("the client has left")

// modelPass is one request on its way.
type modelPass struct {
	gateway  *ModelGateway
	entry    DesiredAllocation
	provider control.ModelProvider
	endpoint control.ModelEndpoint
	call     modelCall
	path     string
	writer   *clientWriter
	client   *http.Request
	// ctx is that of the request to the provider, which can go on without the client.
	ctx    context.Context
	begun  time.Time
	refuse func(status int, kind, message string)
}

// left reports whether the client is gone.
func (p *modelPass) left() bool { return p.writer.gone || p.client.Context().Err() != nil }

// wait tells a client that it can make no request now.
func (p *modelPass) wait(err error) {
	header, kind := p.writer.Header(), "rate_limit_error"
	var reached *BudgetReached
	if errors.As(err, &reached) {
		p.gateway.report(p.entry, "budget", reached.Limit)
		header.Set("Retry-After", strconv.Itoa(int(time.Until(reached.Until).Seconds())+1))
		// Clients try again after a 429 by themselves, and here that is no use.
		header.Set("X-Should-Retry", "false")
		if p.call.format == control.ModelFormatOpenAI {
			kind = "insufficient_quota"
		}
		err = fmt.Errorf("%w; it begins again at %s", err, reached.Until.Format(time.RFC3339))
	} else {
		header.Set("Retry-After", "5")
	}
	p.refuse(http.StatusTooManyRequests, kind, err.Error())
}

// list says which models the workload can call. Only for one that may call all of them is the
// provider asked.
func (p *modelPass) list() {
	var names []string
	_ = p.writer.connection.SetReadDeadline(time.Time{})
	for _, model := range p.provider.Models {
		if model.Name == control.AnyModel {
			response, err := p.send(modelRequest{}, nil)
			if err != nil {
				p.unreachable(err)
				return
			}
			defer response.Body.Close()
			p.answer(response)
			_, _ = io.Copy(p.writer, response.Body)
			return
		}
		names = append(names, model.Name)
	}
	entries := make([]map[string]any, len(names))
	for i, name := range names {
		if p.call.format == control.ModelFormatAnthropic {
			entries[i] = map[string]any{"type": "model", "id": name, "display_name": name, "created_at": "1970-01-01T00:00:00Z"}
		} else {
			entries[i] = map[string]any{"object": "model", "id": name, "created": 0, "owned_by": p.provider.Name}
		}
	}
	content := map[string]any{"object": "list", "data": entries}
	if p.call.format == control.ModelFormatAnthropic {
		content = map[string]any{"data": entries, "has_more": false, "first_id": names[0], "last_id": names[len(names)-1]}
	}
	p.writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(p.writer).Encode(content)
}

func (p *modelPass) run(ticket *modelTicket) {
	g := p.gateway
	raw, held, failure := g.readBody(p.entry.Workload, p.writer.connection, p.client)
	release := sync.OnceFunc(func() { g.buffer(p.entry.Workload, -held) })
	defer release()
	if failure != nil {
		if failure.status == http.StatusServiceUnavailable {
			p.writer.Header().Set("Retry-After", "2")
		}
		p.refuse(failure.status, failure.kind, failure.message)
		return
	}
	asked, err := readModelRequest(raw, p.call, p.endpoint.SilentStreams)
	if err != nil {
		p.refuse(http.StatusBadRequest, "invalid_request_error", short(err.Error()))
		return
	}
	for _, model := range append([]string{asked.model}, asked.others...) {
		if !control.ValidModel(model) {
			p.refuse(http.StatusBadRequest, "invalid_request_error", "the body names a model that cannot be one")
			return
		}
		if _, granted := p.provider.Grant(model); !granted {
			g.report(p.entry, "model", p.provider.Name+"/"+model)
			p.refuse(http.StatusForbidden, "permission_error",
				fmt.Sprintf("the goal of workload %s does not allow model %q of %s", p.entry.Workload, model, p.provider.Name))
			return
		}
	}
	grant, _ := p.provider.Grant(asked.model)
	reserve := control.ModelUsage{Input: estimateInput(raw), Output: asked.output}
	if reserve.Output == 0 {
		reserve.Output = unsaidOutput
	}
	if !p.call.free {
		if err := ticket.hold(reserve.Total(), grant.Price.CostNanos(reserve)); err != nil {
			p.wait(err)
			return
		}
	}

	// Whether the provider can have seen the request, for one that ends without an answer.
	var sent atomic.Bool
	response, err := p.send(asked, &sent)
	raw, asked.parts = nil, nil
	release()
	if err != nil {
		if sent.Load() && !p.call.free {
			ticket.charges = p.charge(asked, nil, reserve.Input, 0, true)
		}
		p.finish(asked.model, 0, ticket.charges, err)
		p.unreachable(err)
		return
	}
	defer response.Body.Close()
	p.answer(response)
	if response.StatusCode/100 != 2 || p.call.free {
		_, err = io.Copy(p.writer, response.Body)
		p.finish(asked.model, response.StatusCode, nil, err)
		return
	}
	stream := &modelStream{format: p.call.format, drop: asked.asked}
	if kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); kind == "text/event-stream" {
		err = stream.copy(p.writer, func() error { return nil }, response.Body)
	} else {
		// Some providers send empty lines while they think, so that the client goes on waiting.
		finder := &usageFinder{}
		stream.bytes, err = io.Copy(io.MultiWriter(finder, p.writer), response.Body)
		stream.usage = finder.usage().count(p.call.format)
	}
	ticket.charges = p.charge(asked, stream.usage, reserve.Input, stream.bytes, err != nil)
	p.finish(asked.model, response.StatusCode, ticket.charges, err)
	if err != nil && !p.left() {
		// The status has been sent. Cutting the connection is what tells the client.
		panic(http.ErrAbortHandler)
	}
}

// charge turns what was reported into what is recorded. What is missing is estimated: all of it
// if nothing was reported, and the output if the answer was cut off.
func (p *modelPass) charge(asked modelRequest, reported map[string]control.ModelUsage, input, streamed int64, cut bool) []modelCharge {
	estimated, output := reported == nil, estimateOutput(asked.output, streamed, time.Since(p.begun))
	if own, single := reported[""]; estimated {
		reported = map[string]control.ModelUsage{"": {Input: input, Output: output}}
	} else if single && len(reported) == 1 && cut {
		own.Output = max(own.Output, output)
		reported, estimated = map[string]control.ModelUsage{"": own}, true
	}
	var charges []modelCharge
	for _, name := range sortedKeys(reported) {
		used, named := reported[name], name
		if named == "" {
			named = asked.model
		}
		grant, granted := p.provider.Grant(named)
		if !granted {
			grant, _ = p.provider.Grant(asked.model)
		}
		charges = append(charges, modelCharge{
			model: p.provider.Name + "/" + named, usage: used, costNanos: grant.Price.CostNanos(used), estimated: estimated,
		})
	}
	return charges
}

// finish writes the line about a request. It has everything that is needed for an account, and
// nothing of what was said.
func (p *modelPass) finish(model string, status int, charges []modelCharge, failure error) {
	var used control.ModelUsage
	var cost int64
	estimated := false
	for _, charge := range charges {
		used, cost, estimated = used.Add(charge.usage), cost+charge.costNanos, estimated || charge.estimated
	}
	if !p.gateway.mayLog(p.entry.Workload) {
		return
	}
	attributes := []any{
		slog.String("allocation", p.entry.ID), slog.String("model", p.provider.Name+"/"+model), slog.Int("status", status),
		slog.Int64("input", used.Input+used.CachedInput+used.CacheWrite), slog.Int64("cached", used.CachedInput),
		slog.Int64("output", used.Output), slog.Int64("took_ms", time.Since(p.begun).Milliseconds()),
	}
	if cost > 0 {
		attributes = append(attributes, slog.String("cost", formatNanos(cost)))
	}
	if estimated {
		attributes = append(attributes, slog.Bool("estimated", true))
	}
	if p.left() {
		attributes = append(attributes, slog.String("ended", "by the client"))
	} else if failure != nil {
		attributes = append(attributes, slog.String("ended", failure.Error()))
	}
	p.gateway.config.Logger.Info("model request", attributes...)
}

func formatNanos(nanos int64) string { return strconv.FormatFloat(float64(nanos)/1e9, 'f', 6, 64) }

// bodyFailure is why a request was not read.
type bodyFailure struct {
	status        int
	kind, message string
}

// readBody reads a request into memory, because the model is anywhere in it. Memory is taken
// for what has arrived and not for what was announced. It returns how much that is.
func (g *ModelGateway) readBody(workload string, connection *http.ResponseController, request *http.Request) ([]byte, int64, *bodyFailure) {
	for _, encoding := range request.Header.Values("Content-Encoding") {
		if encoding != "" && encoding != "identity" {
			return nil, 0, &bodyFailure{http.StatusUnsupportedMediaType, "invalid_request_error", "send the request without compression"}
		}
	}
	tooLong := &bodyFailure{http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("a request can have %d MB", maxModelBody>>20)}
	if request.ContentLength > maxModelBody {
		return nil, 0, tooLong
	}
	var body []byte
	held := int64(0)
	for {
		if len(body) == cap(body) {
			size := int64(min(max(64<<10, 2*cap(body)), maxModelBody+1))
			if !g.buffer(workload, size-held) {
				return nil, held, &bodyFailure{http.StatusServiceUnavailable, "overloaded_error", "too many large requests at the same time"}
			}
			held = size
			body = append(make([]byte, 0, size), body...)
		}
		n, err := request.Body.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if len(body) > maxModelBody {
			return nil, held, tooLong
		}
		if errors.Is(err, io.EOF) {
			// From here on, the end of the connection says that the client has left.
			_ = connection.SetReadDeadline(time.Time{})
			return body, held, nil
		}
		if err != nil {
			return nil, held, &bodyFailure{http.StatusBadRequest, "invalid_request_error", "the request did not arrive in full"}
		}
	}
}

// buffer reserves memory for a workload, or gives it back, and reports whether there is any.
func (g *ModelGateway) buffer(workload string, more int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if more > 0 && (g.allBuffered+more > maxModelBuffers || g.buffered[workload]+more > maxWorkloadBuffers) {
		return false
	}
	g.allBuffered += more
	if g.buffered[workload] += more; g.buffered[workload] <= 0 {
		delete(g.buffered, workload)
	}
	return true
}

// withheldHeaders are not passed on: what identifies a caller to a provider, which the gateway
// does itself, and what is about one connection.
var withheldHeaders = []string{
	"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "Cookie", "Proxy-Authorization",
	"Openai-Organization", "Openai-Project", "Anthropic-Workspace-Id",
	"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	"Accept-Encoding", "Content-Encoding", "Content-Type", "Content-Length", "Host", "Expect", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip",
}

// passedParameters are the ones of an address that are sent on. A key can be one as well.
var passedParameters = []string{"beta", "api-version", "limit", "after_id", "before_id"}

// send asks the provider. It follows no redirect: the key is for this address and no other.
func (p *modelPass) send(asked modelRequest, sent *atomic.Bool) (*http.Response, error) {
	ctx := p.ctx
	if sent != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { sent.Store(info.Err == nil) },
		})
	}
	base, transport := p.endpoint.Base, p.gateway.internet
	switch {
	case p.endpoint.Workload != "":
		base, transport = "http://"+control.ServiceName(p.endpoint.Workload), p.gateway.workloads
		ctx = context.WithValue(ctx, modelWay{}, modelWay{p.entry.Workload, p.endpoint.Workload})
	case leadsInside(base):
		transport = p.gateway.private
	}
	request, err := http.NewRequestWithContext(ctx, p.client.Method, base+p.path, http.NoBody)
	if err != nil {
		return nil, err
	}
	request.Header = p.client.Header.Clone()
	for _, name := range withheldHeaders {
		request.Header.Del(name)
	}
	if asked.parts != nil {
		// Another type would have the provider read the body in another way than it was checked.
		request.Header.Set("Content-Type", "application/json")
		request.ContentLength = asked.length()
		request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(asked.reader()), nil }
		request.Body, _ = request.GetBody()
	}
	given, parameters := p.client.URL.Query(), url.Values{}
	for _, name := range passedParameters {
		if values := given[name]; len(values) > 0 {
			parameters[name] = values[:1]
		}
	}
	request.URL.RawQuery = parameters.Encode()
	if _, says := request.Header["User-Agent"]; !says {
		request.Header.Set("User-Agent", "a4s")
	}
	if p.provider.Key != nil {
		if err := p.sign(request.Header); err != nil {
			return nil, &keyFailure{err}
		}
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 == 3 {
		_ = response.Body.Close()
		return nil, fmt.Errorf("it answered with a redirect (status %d)", response.StatusCode)
	}
	return response, nil
}

type keyFailure struct{ error }

// sign adds the key in the way that the format has it. Anthropic refuses a request with both
// headers, and of the others that speak its format some want the one and some the other.
func (p *modelPass) sign(header http.Header) error {
	raw, err := p.gateway.config.Key(p.ctx, p.entry, p.provider.Key.Name, p.provider.Key.Key)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return fmt.Errorf("the API key in secret %q is empty or has characters that no key has", p.provider.Key.Name)
	}
	if p.call.format == control.ModelFormatAnthropic {
		header.Set("X-Api-Key", key)
		if p.provider.Name == "anthropic" {
			return nil
		}
	}
	header.Set("Authorization", "Bearer "+key)
	return nil
}

func leadsInside(base string) bool {
	_, host, _ := strings.Cut(base, "://")
	if at, err := netip.ParseAddrPort(host); err == nil {
		return !onInternet(at.Addr())
	}
	address, err := netip.ParseAddr(host)
	return err == nil && !onInternet(address)
}

// withheldResponseHeaders are not for the client.
var withheldResponseHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	"Set-Cookie", "Content-Length", "Alt-Svc", "Strict-Transport-Security",
}

func (p *modelPass) answer(response *http.Response) {
	header := p.writer.Header()
	for name, values := range response.Header {
		if !slices.Contains(withheldResponseHeaders, name) {
			header[name] = slices.Clone(values)
		}
	}
	if (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) && p.provider.Key != nil {
		p.gateway.report(p.entry, "key", fmt.Sprintf("%s answered with status %d", p.provider.Name, response.StatusCode))
	}
	p.writer.WriteHeader(response.StatusCode)
}

// unreachable tells the client why there is no answer from the provider.
func (p *modelPass) unreachable(err error) {
	if p.left() {
		return
	}
	var key *keyFailure
	if errors.As(err, &key) {
		p.gateway.report(p.entry, "key", err.Error())
		p.refuse(http.StatusBadGateway, "api_error", fmt.Sprintf("the API key for %s could not be read on this node", p.provider.Name))
		return
	}
	p.gateway.report(p.entry, "provider unreachable", p.provider.Name+": "+err.Error())
	p.refuse(http.StatusBadGateway, "api_error", fmt.Sprintf("%s could not be reached: %v", p.provider.Name, err))
}

// mayLog lets a workload have so many lines per minute, and says once when it has had them.
func (g *ModelGateway) mayLog(workload string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now := time.Now(); now.Sub(g.logging) >= time.Minute {
		g.logging = now
		clear(g.logged)
	}
	g.logged[workload]++
	if g.logged[workload] == maxModelLines+1 {
		g.config.Logger.Warn("model gateway", slog.String("workload", workload), slog.String("problem", "more requests than are logged"))
	}
	return g.logged[workload] <= maxModelLines
}

// report says in the log what was refused, one thing of each kind once in a while. The detail
// can be what a workload made up, so it does not count as another thing.
func (g *ModelGateway) report(entry DesiredAllocation, what, detail string) {
	key := entry.Workload + "\x00" + what
	g.mu.Lock()
	now := time.Now()
	last, before := g.reported[key]
	quiet := before && now.Sub(last) < modelReportInterval
	if !quiet {
		if len(g.reported) > 1000 {
			clear(g.reported)
		}
		g.reported[key] = now
	}
	g.mu.Unlock()
	if !quiet {
		g.config.Logger.Warn("model gateway", slog.String("allocation", entry.ID), slog.String("problem", what), slog.String("detail", short(detail)))
	}
}

// ModelEnvironment is what the containers of a workload are told about the gateway. Clients of
// both formats read these variables, so a program that was written for a provider works as it
// is. The key is a word that is no secret, because the clients refuse to start without one.
func ModelEnvironment(access *control.ModelAccess, gateway string) []string {
	if access == nil {
		return nil
	}
	env := []string{"A4S_MODELS_URL=" + gateway}
	add := func(variable, provider, path string) {
		env = append(env, variable+"_BASE_URL="+gateway+"/"+provider+strings.TrimSuffix(path, "/"), variable+"_API_KEY=a4s")
	}
	var openAI, anthropic, local bool
	var fallback func()
	for _, provider := range access.Providers {
		endpoint, err := provider.Endpoint()
		if err != nil {
			continue
		}
		if endpoint.OpenAI != "" && !openAI {
			add("OPENAI", provider.Name, endpoint.OpenAI)
			openAI = true
		}
		switch {
		case endpoint.Anthropic == "" || anthropic:
		case endpoint.Workload != "":
			// Not every server has this format, so one that is known to have it comes first.
			if !local {
				fallback, local = func() { add("ANTHROPIC", provider.Name, endpoint.Anthropic) }, true
			}
		default:
			add("ANTHROPIC", provider.Name, endpoint.Anthropic)
			anthropic = true
		}
	}
	if !anthropic && local {
		fallback()
	}
	return env
}
