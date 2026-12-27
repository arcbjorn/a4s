package control

import "time"

// DefaultReadinessTTL bounds how long a readiness observation is trusted. A
// service that was healthy is not necessarily healthy now, so readiness must be
// re-observed rather than remembered indefinitely.
const DefaultReadinessTTL = 30 * time.Second

// Prober produces evidence independently of the executor that performed the
// mutation. Invariant: an executor may report what it did, but only a probe may
// report that the result is actually serving. Keeping these sources separate is
// what prevents a faulty or adversarial executor from declaring its own success.
type Prober interface {
	// Probe returns fresh evidence for a target, or false when the prober has
	// nothing to say about it.
	Probe(World, Check) (Evidence, bool)
}

// ProbeTarget describes what to measure for an allocation. The control plane
// holds the intent; the node performs the measurement.
type ProbeTarget struct {
	Allocation string `json:"allocation"`
	// Host names the route to request, for a route probe. Such a probe has no
	// allocation: the gateway chooses the copy.
	Host string `json:"host,omitempty"`
	// Kind is "process", "tcp", "http", "exec", "database", "agent", "job", or "route".
	Kind string `json:"kind"`
	Port int    `json:"port,omitempty"`
	Path string `json:"path,omitempty"`
	// Headers go along with an http probe.
	Headers []ProbeHeader `json:"headers,omitempty"`
	// Provider names the model provider an agent probe must reach.
	Provider string `json:"provider,omitempty"`
	// Address is the allocation's own IP. Probing this rather than loopback is
	// what makes a measurement attributable to one replica.
	Address string `json:"address,omitempty"`
	// Engine names the database engine for a database probe.
	Engine string `json:"engine,omitempty"`
	// Node is where the measurement has to be taken. An allocation is only
	// observable from the node running it, so a prober that dispatches over the
	// network needs this to know who to ask; a co-located observer ignores it.
	Node string `json:"node,omitempty"`
	// TimeoutSeconds, Failures, and Successes are as in ProbeSpec. The node counts, since
	// only it sees every probe.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	Failures       int `json:"failures,omitempty"`
	Successes      int `json:"successes,omitempty"`
	// Init names the attempt that an init probe asks about.
	Init *InitAttempt `json:"init,omitempty"`
}

// Subject is what the measurement is about: an allocation, or a route's host.
func (t ProbeTarget) Subject() string {
	if t.Kind == ProbeRoute {
		return t.Host
	}
	return t.Allocation
}

// Verdict names what a node answers about the target: that it is ready, or for a
// job that it has finished.
func (t ProbeTarget) Verdict() string {
	if t.Kind == ProbeJob || t.Kind == ProbeInit {
		return "finished"
	}
	return "ready"
}

const (
	ProbeProcess = "process"
	ProbeTCP     = "tcp"
	ProbeHTTP    = "http"
	// ProbeHTTPS is the same over TLS. Whose certificate it is is not looked at: the node asks at
	// the address of the copy itself, and most workloads make one of their own.
	ProbeHTTPS = "https"
	// ProbeExec runs the command that the first container of the copy was made with. The
	// question does not say which: a node runs nothing because it is asked to.
	ProbeExec = "exec"
	// ProbeDatabase asks the engine whether it accepts connections. A TCP probe
	// only proves the port is open, which a database that is still recovering
	// its write-ahead log will pass while refusing every query.
	ProbeDatabase = "database"
	// ProbeAgent asks the runtime whether it can reach its provider with budget
	// remaining. A process probe would pass for an agent whose provider is
	// unreachable or whose ceiling is spent, both of which mean no work can be
	// done despite a healthy-looking container.
	ProbeAgent = "agent"
	// ProbeJob asks whether a copy of a job has finished, and how. Its verdict is
	// "finished" and not "ready", because an exit is what a job is for.
	ProbeJob = "job"
	// ProbeInit asks how an attempt at an init step is doing. Its verdict is "finished".
	ProbeInit = "init"
	// ProbeRoute makes a request through the gateway that serves a route, the
	// way a client would. It shows that the gateway, its certificate, and a copy
	// behind it work together. It does not show that the name resolves to the
	// node, or that a firewall lets anybody in.
	ProbeRoute = "route"
)

// ReadinessObserver measures whether an allocation is actually serving. It is
// implemented on the node, where the allocation runs, and its results reach the
// kernel as evidence rather than as a status field.
type ReadinessObserver interface {
	// ObserveReadiness reports whether the target is serving, plus a short
	// description of what was measured.
	ObserveReadiness(ProbeTarget) (bool, map[string]string, error)
}

// MeasuredProber turns a ReadinessObserver into probe evidence. Unlike the
// stand-in it replaces, it reports readiness only when a measurement succeeded,
// and it stamps every observation with an expiry.
type MeasuredProber struct {
	Observer ReadinessObserver
	Targets  map[string]ProbeTarget
	TTL      time.Duration
	Now      func() time.Time
}

func NewMeasuredProber(observer ReadinessObserver, targets map[string]ProbeTarget) *MeasuredProber {
	return &MeasuredProber{
		Observer: observer, Targets: targets,
		TTL: DefaultReadinessTTL, Now: time.Now,
	}
}

func (p *MeasuredProber) Probe(world World, check Check) (Evidence, bool) {
	if p == nil || p.Observer == nil {
		return Evidence{}, false
	}
	// Agent readiness is measured the same way, but reported as its own evidence
	// kind so the projection knows a provider and budget were checked rather
	// than a port.
	evidenceKind, verdict := EvidenceAllocationReady, "ready"
	switch check.Kind {
	case CheckRouteReachable:
		route := world.Routes[check.Target]
		if route == nil || route.Fingerprint == "" {
			return Evidence{}, false
		}
		return p.measure(EvidenceRouteReachable, "reachable", ProbeTarget{
			Host: route.Key(), Kind: ProbeRoute, Port: route.Port, Node: route.Node,
		})
	case CheckAllocationReady:
	case CheckAgentReady:
		evidenceKind = EvidenceAgentReady
	case CheckJobStarted:
		evidenceKind, verdict = EvidenceJobObserved, "finished"
	case CheckInitStep:
		allocation := world.Allocations[check.Target]
		if allocation == nil {
			return Evidence{}, false
		}
		attempt := runningStep(allocation)
		if attempt == nil {
			return Evidence{}, false
		}
		return p.measure(EvidenceInitObserved, "finished", ProbeTarget{
			Allocation: allocation.ID, Kind: ProbeInit, Node: allocation.Node, Init: attempt,
		})
	default:
		return Evidence{}, false
	}
	allocation, ok := world.Allocations[check.Target]
	if !ok || allocation.Phase != AllocationRunning {
		return Evidence{}, false
	}
	target, ok := p.Targets[check.Target]
	if !ok {
		// Without a declared probe there is nothing to measure, and readiness
		// must not be assumed.
		return Evidence{}, false
	}
	if target.Address == "" {
		// The world knows where the allocation actually lives.
		target.Address = allocation.Address
	}
	if target.Node == "" {
		// Same reason, for the node a remote observer has to reach. A target
		// registered before the allocation was placed would otherwise name
		// nowhere to measure.
		target.Node = allocation.Node
	}
	return p.measure(evidenceKind, verdict, target)
}

// measure takes one measurement and reports its verdict under the given name.
func (p *MeasuredProber) measure(kind, verdict string, target ProbeTarget) (Evidence, bool) {
	ready, observed, err := p.Observer.ObserveReadiness(target)
	if err != nil {
		// A failed measurement is not evidence of failure, only absence of
		// evidence. The verifier treats the allocation as not ready.
		return Evidence{}, false
	}
	if observed == nil {
		observed = map[string]string{}
	}
	observed[verdict] = boolText(ready)
	observed["probe"] = target.Kind

	now := p.now()
	ttl := p.TTL
	if ttl <= 0 {
		ttl = DefaultReadinessTTL
	}
	return Evidence{
		Kind: kind, Target: target.Subject(),
		Source: "prober:" + target.Kind, ObservedAt: now,
		ExpiresAt: now.Add(ttl), Observed: observed,
	}, true
}

func (p *MeasuredProber) now() time.Time {
	if p.Now == nil {
		return time.Now()
	}
	return p.Now()
}

func boolText(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
