package node

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// DefaultProbeTimeout bounds a single readiness measurement so a hung service
// cannot stall the control loop.
const DefaultProbeTimeout = 3 * time.Second

// CompositeObserver routes each probe kind to the capability that owns it.
//
// Readiness means something different per workload kind, and only the owning
// subsystem can establish it. A database is ready when its engine accepts a
// query; an agent when it can reach its provider with budget left. Routing here
// mirrors CompositeRuntime: the node exposes narrow capabilities rather than
// one observer that pretends to understand every workload.
type CompositeObserver struct {
	// Runtime measures process, TCP, and HTTP readiness.
	Runtime *RuntimeObserver
	// Databases measures engine readiness by connection.
	Databases *DatabaseManager
	// Agents measures provider reachability and remaining budget.
	Agents *Agents
	// Init says how the steps before a start are doing.
	Init *InitSteps
	// Routes measures whether the gateway answers for a host.
	Routes *Router
	// Jobs finds out whether a copy of a job has finished.
	Jobs *Jobs
}

func (c *CompositeObserver) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	switch target.Kind {
	case control.ProbeRoute:
		if c.Routes == nil {
			return false, nil, fmt.Errorf("node has no gateway to ask for host %q", target.Host)
		}
		return c.Routes.ObserveReadiness(target)
	case control.ProbeJob:
		if c.Jobs == nil {
			return false, nil, fmt.Errorf("node cannot run jobs, and was asked about %q", target.Allocation)
		}
		return c.Jobs.ObserveReadiness(target)
	case control.ProbeInit:
		if c.Init == nil {
			return false, nil, fmt.Errorf("node cannot run init steps, and was asked about %q", target.Allocation)
		}
		return c.Init.ObserveReadiness(target)
	case control.ProbeDatabase:
		if c.Databases == nil {
			return false, nil, fmt.Errorf("node has no database capability for probe %q", target.Allocation)
		}
		return c.Databases.ObserveReadiness(target)
	case control.ProbeAgent:
		if c.Agents == nil {
			return false, nil, fmt.Errorf("node has no agent capability for probe %q", target.Allocation)
		}
		// Provider reach and remaining budget are necessary but not sufficient:
		// an agent whose container died satisfies both while running nothing.
		// Every other probe kind establishes liveness first, and an agent must
		// not be the exception.
		if c.Runtime != nil {
			alive, observed, err := c.Runtime.ObserveReadiness(control.ProbeTarget{
				Allocation: target.Allocation, Kind: control.ProbeProcess,
			})
			if err != nil {
				return false, observed, err
			}
			if !alive {
				return false, observed, nil
			}
		}
		return c.Agents.ObserveReadiness(target)
	default:
		if c.Runtime == nil {
			return false, nil, fmt.Errorf("node has no runtime observer for probe %q", target.Allocation)
		}
		return c.Runtime.ObserveReadiness(target)
	}
}

// RuntimeObserver measures readiness on the node where the allocation runs.
// It is the real replacement for assuming that a started container is serving.
//
// It reports readiness only from a measurement it actually performed. A failed
// measurement returns an error rather than a negative result, because "could
// not measure" and "measured as unhealthy" are different facts and only the
// latter should look like a definite answer.
type RuntimeObserver struct {
	Runtime   *ContainerRuntime
	Endpoints map[string]string
	// Network resolves an allocation's CNI address when the probe target does
	// not already carry one.
	Network *Network
	Timeout time.Duration
	Client  *http.Client

	// streaks counts the probes in a row that ended the same way, for the allocations
	// whose goal wants more than one before it believes them.
	mu      sync.Mutex
	streaks map[string]probeStreak
}

// probeStreak is what the last probes of an allocation found.
type probeStreak struct {
	// process is the one that was asked. Another one starts from nothing.
	process          string
	ready            bool
	failed, answered int
}

// judge turns what one probe found into whether the allocation is ready.
//
// A copy that was ready goes on being so until enough probes in a row have failed. A busy
// machine misses one now and then, and taking a copy out of service for that would leave a
// workload with one copy without any. A process that is not there is another matter, and
// needs no second look.
func (o *RuntimeObserver) judge(target control.ProbeTarget, answered bool, observed map[string]string) bool {
	if target.Failures <= 1 && target.Successes <= 1 {
		return answered
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.streaks == nil {
		o.streaks = make(map[string]probeStreak)
	}
	streak := o.streaks[target.Allocation]
	if streak.process != observed["pid"] || observed["running"] != "true" {
		streak = probeStreak{process: observed["pid"]}
	}
	if answered {
		streak.failed, streak.answered = 0, streak.answered+1
		streak.ready = streak.ready || streak.answered >= target.Successes
	} else {
		streak.failed, streak.answered = streak.failed+1, 0
		streak.ready = streak.ready && streak.failed < target.Failures
		observed["failed_in_a_row"] = strconv.Itoa(streak.failed)
	}
	if observed["running"] != "true" {
		delete(o.streaks, target.Allocation)
		return false
	}
	o.streaks[target.Allocation] = streak
	return streak.ready
}

func NewRuntimeObserver(runtime *ContainerRuntime) *RuntimeObserver {
	timeout := DefaultProbeTimeout
	return &RuntimeObserver{
		Runtime: runtime, Endpoints: map[string]string{}, Timeout: timeout,
		Client: &http.Client{Timeout: timeout},
	}
}

func (o *RuntimeObserver) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	if o == nil || o.Runtime == nil {
		return false, nil, fmt.Errorf("runtime observer is not initialized")
	}
	answered, observed, err := o.ask(target)
	if err != nil {
		// Nothing was found out, which counts neither way.
		return false, observed, err
	}
	return o.judge(target, answered, observed), observed, nil
}

// ask makes one probe.
func (o *RuntimeObserver) ask(target control.ProbeTarget) (bool, map[string]string, error) {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	if target.TimeoutSeconds > 0 {
		timeout = time.Duration(target.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Every probe kind first requires the process to actually be running. A TCP
	// or HTTP success against a dead container would mean something else is
	// listening on that address.
	state, err := o.Runtime.Inspect(ctx, target.Allocation)
	if err != nil {
		return false, nil, fmt.Errorf("inspect %q: %w", target.Allocation, err)
	}
	observed := map[string]string{
		"exists":  strconv.FormatBool(state.Exists),
		"running": strconv.FormatBool(state.Running),
	}
	if state.Exists {
		observed["pid"] = strconv.FormatUint(uint64(state.PID), 10)
	}
	if !state.Exists || !state.Running {
		observed["reason"] = "task is not running"
		return false, observed, nil
	}

	switch target.Kind {
	case control.ProbeProcess, "":
		return true, observed, nil

	case control.ProbeExec:
		code, err := o.Runtime.answers(ctx, target.Allocation)
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			observed["reason"] = fmt.Sprintf("the command did not end within %s", timeout)
			return false, observed, nil
		case err != nil:
			return false, observed, err
		}
		// Not what it printed: that can be anything, and evidence is kept for good.
		observed["exit_code"] = strconv.FormatUint(uint64(code), 10)
		if code != 0 {
			observed["reason"] = "the command says that it does not serve"
		}
		return code == 0, observed, nil

	case control.ProbeTCP:
		address, err := o.endpoint(target)
		if err != nil {
			return false, observed, err
		}
		observed["address"] = address
		dialer := net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			observed["reason"] = err.Error()
			return false, observed, nil
		}
		_ = conn.Close()
		return true, observed, nil

	case control.ProbeHTTP, control.ProbeHTTPS:
		address, err := o.endpoint(target)
		if err != nil {
			return false, observed, err
		}
		path := target.Path
		if path == "" {
			path = "/"
		}
		// The URL is built from parts rather than by concatenation. A path
		// beginning with "@" or containing "//" would otherwise be parsed as
		// userinfo or an authority, redirecting the measurement to whatever
		// host the path names.
		probeURL, err := url.ParseRequestURI(path)
		if err != nil || probeURL.Scheme != "" || probeURL.Host != "" || !strings.HasPrefix(path, "/") {
			return false, observed, fmt.Errorf("probe path %q must be an absolute path", path)
		}
		probeURL.Scheme, probeURL.Host = target.Kind, address
		observed["url"] = probeURL.String()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL.String(), nil)
		if err != nil {
			return false, observed, err
		}
		for _, header := range target.Headers {
			if strings.EqualFold(header.Name, "Host") {
				request.Host = header.Value
			} else {
				request.Header.Set(header.Name, header.Value)
			}
		}
		// A redirect is the workload's answer, not an instruction to measure
		// somewhere else. Following it would let a workload aim the node's
		// requests at any address the host can reach, and report a dead
		// workload ready because the redirect target answered.
		client := *o.client()
		if target.Kind == control.ProbeHTTPS {
			client.Transport = unverified
		}
		client.Timeout = timeout
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		response, err := client.Do(request)
		if err != nil {
			observed["reason"] = err.Error()
			return false, observed, nil
		}
		defer response.Body.Close()
		observed["status"] = strconv.Itoa(response.StatusCode)
		ready := response.StatusCode >= 200 && response.StatusCode < 400
		if !ready {
			observed["reason"] = "unhealthy status"
		}
		return ready, observed, nil

	case control.ProbeDatabase, control.ProbeAgent:
		// These kinds are owned by the database and agent capabilities. Reaching
		// here means the observer was not composed, and reporting "unsupported"
		// would read as a missing feature rather than a wiring mistake.
		return false, observed, fmt.Errorf(
			"probe kind %q must be routed to its capability, not the runtime observer", target.Kind)

	default:
		return false, observed, fmt.Errorf("unsupported probe kind %q", target.Kind)
	}
}

// endpoint resolves where to reach an allocation.
//
// The allocation's own CNI address is authoritative. Probing loopback would be
// wrong in two ways: it cannot distinguish replicas sharing a node, and it can
// succeed against an unrelated process that happens to hold the port.
func (o *RuntimeObserver) endpoint(target control.ProbeTarget) (string, error) {
	if host, ok := o.Endpoints[target.Allocation]; ok {
		return host, nil
	}
	if target.Port <= 0 {
		return "", fmt.Errorf("probe for %q has no port", target.Allocation)
	}
	if target.Address != "" {
		return net.JoinHostPort(target.Address, strconv.Itoa(target.Port)), nil
	}
	if o.Network != nil {
		attachment, err := o.Network.Attachment(context.Background(), target.Allocation)
		if err == nil && attachment.Address != "" {
			return net.JoinHostPort(attachment.Address, strconv.Itoa(target.Port)), nil
		}
		if err != nil {
			return "", fmt.Errorf("allocation %q has no address to probe: %w", target.Allocation, err)
		}
	}
	// Refusing is safer than guessing. A probe against the wrong address either
	// reports a dead workload healthy or a healthy one dead.
	return "", fmt.Errorf("allocation %q has no known address to probe", target.Allocation)
}

// unverified asks a copy over TLS with whatever certificate it has. It is asked at its own address on
// this node, and all that is learned is a status.
var unverified = &http.Transport{
	TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
	DisableKeepAlives: true,
}

func (o *RuntimeObserver) client() *http.Client {
	if o.Client == nil {
		return &http.Client{Timeout: DefaultProbeTimeout}
	}
	return o.Client
}
