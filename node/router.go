package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// RouteBackend applies an atomic route snapshot to a gateway. The real
// implementation writes a gateway configuration and reloads it; the control
// plane never speaks the gateway's own configuration language.
type RouteBackend interface {
	Apply(context.Context, []control.RouteSnapshot) error
}

// RouteInspector is a gateway that can be asked what it does, and not only told
// what to do.
type RouteInspector interface {
	// InSync reports whether the gateway runs exactly these routes.
	InSync(context.Context, []control.RouteSnapshot) (bool, error)
	// Check makes a request for a route the way a client would. It returns what
	// is wrong, or nothing if the request was answered.
	Check(context.Context, control.RouteSnapshot) string
}

// LoginOpener is a gateway that can ask for a password.
type LoginOpener interface {
	// OpenLogin finds out whether it could for this login.
	OpenLogin(context.Context, control.RouteLogin) error
}

// Router handles route actions on the node. It is separate from the container
// runtime because publishing a route and starting a container are different
// capabilities that should not share an implementation or a blast radius.
//
// The gateway consumes a whole snapshot rather than incremental edits, so a
// partially applied change cannot leave routing in a state no one authorized.
type Router struct {
	// Endpoints lists the copies of a workload this node runs. The server says
	// which of them are ready, and an address that this node did not hand out is
	// refused, whoever signed for it.
	Endpoints func(workload string) []control.Endpoint
	// Forwarder is the way to copies on other nodes. Those are named and not
	// addressed, and their node decides who is let in. Nil means there is no way.
	Forwarder *Forwarder
	// StatePath, when set, is where the routes are kept across a restart. The
	// gateway forgets them when it restarts, and the node has to be able to
	// give them back without the server.
	StatePath string

	mu      sync.Mutex
	backend RouteBackend
	routes  map[string]control.RouteSnapshot
	// uncertified are the hosts whose certificate the gateway lacks.
	uncertified map[string]certificateWait
}

func NewRouter(backend RouteBackend) *Router {
	return &Router{
		backend: backend, routes: make(map[string]control.RouteSnapshot),
		uncertified: make(map[string]certificateWait),
	}
}

func (r *Router) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := maps.Clone(r.routes)
	evidence := control.Evidence{Target: action.Target, Observed: map[string]string{}}
	switch action.Kind {
	case control.ActionPublishRoute:
		if err := r.accept(action); err != nil {
			return control.Evidence{}, err
		}
		if err := r.openLogin(ctx, action.Route.Login); err != nil {
			return control.Evidence{}, fmt.Errorf("login for %q: %w", action.Target, err)
		}
		next[action.Target] = *action.Route
		evidence.Kind = control.EvidenceRoutePublished
		evidence.Observed["workload"] = action.Workload
		evidence.Observed["port"] = fmt.Sprint(action.Port)
		evidence.Observed["exposure"] = action.Exposure
		control.ObserveRoute(evidence.Observed, *action.Route)
	case control.ActionRemoveRoute:
		if action.Target == "" {
			return control.Evidence{}, fmt.Errorf("remove route requires a target")
		}
		delete(next, action.Target)
		evidence.Kind = control.EvidenceRouteRemoved
	default:
		return control.Evidence{}, fmt.Errorf("router does not support action kind %q", action.Kind)
	}

	if err := r.apply(ctx, next); err != nil {
		return control.Evidence{}, fmt.Errorf("%s %q: %w", action.Kind, action.Target, err)
	}
	if err := r.keep(next); err != nil {
		return control.Evidence{}, err
	}
	// Only now, so a failed apply does not leave the node believing in a route
	// the gateway never accepted.
	r.routes = next
	return evidence, nil
}

// accept checks a route against what this node knows by itself.
func (r *Router) accept(action control.Action) error {
	route := action.Route
	if action.Target == "" || action.Workload == "" || route == nil {
		return fmt.Errorf("publish route requires a target, a workload, and a route")
	}
	if route.Key() != action.Target || route.Workload != action.Workload ||
		route.Port != action.Port || route.Exposure != action.Exposure {
		return fmt.Errorf("route %q differs from the action that publishes it", route.Key())
	}
	if len(route.Endpoints) == 0 {
		return fmt.Errorf("route %q has no copy to forward to", route.Key())
	}
	forwarded := slices.Clone(route.Endpoints)
	for _, weighted := range route.Weighted {
		forwarded = append(forwarded, weighted.Endpoint)
	}
	if r.Endpoints == nil {
		return nil
	}
	local := r.Endpoints(route.Workload)
	for _, endpoint := range forwarded {
		if !r.Forwarder.Carries(endpoint) && !slices.Contains(local, endpoint) {
			return fmt.Errorf("route %q forwards to %q at %s, which this node does not run",
				route.Key(), endpoint.Allocation, endpoint.HostPort())
		}
	}
	return nil
}

// openLogin refuses a route whose password this node cannot open. The one that is served
// now stays as it is.
func (r *Router) openLogin(ctx context.Context, login *control.RouteLogin) error {
	if login == nil || r.backend == nil {
		return nil
	}
	opener, ok := r.backend.(LoginOpener)
	if !ok {
		return errors.New("the gateway of this node cannot ask for a password")
	}
	return opener.OpenLogin(ctx, *login)
}

func ordered(routes map[string]control.RouteSnapshot) []control.RouteSnapshot {
	snapshot := make([]control.RouteSnapshot, 0, len(routes))
	for _, host := range slices.Sorted(maps.Keys(routes)) {
		snapshot = append(snapshot, routes[host])
	}
	return snapshot
}

func (r *Router) apply(ctx context.Context, routes map[string]control.RouteSnapshot) error {
	if r.backend == nil {
		return nil
	}
	// Before it is known whether it worked, for the reason ObtainCertificates has.
	r.reloaded(time.Now())
	if err := r.Forwarder.Apply(ordered(routes)); err != nil {
		return err
	}
	return r.backend.Apply(ctx, ordered(routes))
}

// guardedRoutes is how routes are kept when one of them has a login or a path. A build from
// before those reads a list, and what it does not know it leaves out: it would serve the
// route to everybody, or on the whole host. This it cannot read, and then it leaves the
// gateway alone.
type guardedRoutes struct {
	Routes []control.RouteSnapshot `json:"routes"`
}

func readRoutes(raw []byte) ([]control.RouteSnapshot, error) {
	var kept guardedRoutes
	var target any = &kept.Routes
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		target = &kept
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// The same for what a later build may add.
	decoder.DisallowUnknownFields()
	err := decoder.Decode(target)
	return kept.Routes, err
}

func (r *Router) keep(routes map[string]control.RouteSnapshot) error {
	if r.StatePath == "" {
		return nil
	}
	var document any = ordered(routes)
	if slices.ContainsFunc(ordered(routes), func(route control.RouteSnapshot) bool { return route.Login != nil || route.Path != "" }) {
		document = guardedRoutes{Routes: ordered(routes)}
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode routes: %w", err)
	}
	if err := writeAtomic(r.StatePath, raw); err != nil {
		return fmt.Errorf("keep routes: %w", err)
	}
	return nil
}

// Restore reads the routes this node last published. Having none is normal for
// a new node. A damaged file is reported and nothing of it is used.
func (r *Router) Restore() error {
	raw, err := os.ReadFile(r.StatePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read routes: %w", err)
	}
	snapshots, err := readRoutes(raw)
	if err != nil {
		return fmt.Errorf("decode routes %s: %w", r.StatePath, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, snapshot := range snapshots {
		r.routes[snapshot.Key()] = snapshot
	}
	return nil
}

// Reassert gives the gateway its routes again if it does not have them, and
// reports whether it had to.
//
// A gateway that restarted runs whatever its own package configured, and
// answers for none of the hosts. The server need not be there for this. A node
// without routes leaves its gateway alone.
func (r *Router) Reassert(ctx context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.Forwarder.Apply(ordered(r.routes)); err != nil {
		return false, err
	}
	inspector, ok := r.backend.(RouteInspector)
	if !ok || len(r.routes) == 0 {
		return false, nil
	}
	if same, err := inspector.InSync(ctx, ordered(r.routes)); same || err != nil {
		return false, err
	}
	return true, r.apply(ctx, r.routes)
}

// routeCheckLimit bounds one measurement of a route.
const routeCheckLimit = 8 * time.Second

// checkTime is routeCheckLimit and a little for every further name and expected answer. It
// stays below what the server waits for a measurement.
func checkTime(route control.RouteSnapshot) time.Duration {
	more := time.Duration(len(route.Aliases)+len(route.Expect)) * 2 * time.Second
	return min(routeCheckLimit+more, probeAnswerLimit-5*time.Second)
}

// ObserveReadiness makes a request for one route through this node's gateway.
// What the gateway was given is reported beside the result, so that the server
// notices if it is not what the server believes.
func (r *Router) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	inspector, ok := r.backend.(RouteInspector)
	if !ok {
		return false, nil, fmt.Errorf("the gateway of this node cannot be measured")
	}
	r.mu.Lock()
	route, held := r.routes[target.Host]
	r.mu.Unlock()
	if !held {
		return false, map[string]string{"problem": "the gateway was not given this route"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTime(route))
	defer cancel()
	observed := map[string]string{"fingerprint": route.Fingerprint()}
	if problem := inspector.Check(ctx, route); problem != "" {
		observed["problem"] = problem
		return false, observed, nil
	}
	return true, observed, nil
}

func (r *Router) Close() error { return nil }

// CompositeRuntime dispatches each action to the capability that owns it. The
// node exposes several narrow capabilities rather than one broad executor, so
// an action can only ever reach the subsystem authorized to perform it.
type CompositeRuntime struct {
	Containers *ContainerRuntime
	Routes     *Router
	Networks   *Network
	Secrets    *Secrets
	Volumes    *Volumes
	Databases  *DatabaseManager
	Agents     *Agents
	// Queues are the work queues served on this node. Deleting an allocation
	// returns whatever it held, so work outlives the worker.
	Queues []*Queue
	// Init runs the steps that come before a workload with containers. Without it the node
	// refuses them.
	Init *InitSteps
	// RuntimeAPI is the workload-facing surface agents call. It holds the
	// per-allocation credential, so it participates in allocation lifecycle.
	RuntimeAPI *RuntimeAPI
	// Firewall enforces network policy on the containers. Without it the node
	// answers that it has none.
	Firewall *Firewall
	// Services carries connections to and from other nodes. Optional: without it
	// workloads reach only what runs on their own node.
	Services *Services
	// Resolver answers a4s service names for workloads on this node. Optional:
	// without it the node runs, its workloads just cannot resolve each other
	// by name.
	Resolver *Resolver

	// lifecycle admits one change to an allocation at a time. The supervisor
	// works on its own schedule beside the server's actions. Without this it
	// could give a network to an allocation in the middle of being deleted, and
	// nothing would ever take that network away again.
	lifecycle sync.Mutex
}

// lifecycleActions are the ones that change what an allocation has or whether
// it runs. The others may take minutes, a pull or a backup, and must not hold
// up the restart of a crashed service.
var lifecycleActions = map[control.ActionKind]bool{
	control.ActionCreateAllocation: true,
	control.ActionAttachNetwork:    true,
	control.ActionMountSecret:      true,
	control.ActionAttachVolume:     true,
	control.ActionDetachVolume:     true,
	control.ActionStartAllocation:  true,
	control.ActionStopAllocation:   true,
	control.ActionDeleteAllocation: true,
	control.ActionRemoveAbandoned:  true,
	control.ActionStartInit:        true,
	// Rules are put into the namespaces that the others make and take away.
	control.ActionApplyPolicy: true,
}

// Launch puts in place what one allocation's record names and starts it.
//
// Most of it is there already: the server's earlier actions made it, or the
// container only crashed. After a reboot the namespace and the decrypted
// secrets are gone, and this brings them back from the record alone.
func (c *CompositeRuntime) Launch(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	return c.launch(ctx, entry)
}

// Restart stops the process of an allocation and starts it again, on its network and with
// its data. If only the stop succeeds, the supervisor starts it with its next pass.
func (c *CompositeRuntime) Restart(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	if c.Containers == nil {
		return control.Evidence{}, fmt.Errorf("node has no container capability")
	}
	stopped, err := c.Containers.Execute(ctx, control.Action{
		Kind: control.ActionStopAllocation, Target: entry.ID, Workload: entry.Workload,
	})
	if err != nil {
		return control.Evidence{}, err
	}
	started, err := c.launch(ctx, entry)
	if err != nil {
		return control.Evidence{}, fmt.Errorf("start %q again: %w", entry.ID, err)
	}
	started.Kind = control.EvidenceAllocationRestarted
	started.Observed["killed"], started.Observed["exit_code"] = stopped.Observed["killed"], stopped.Observed["exit_code"]
	return started, nil
}

func (c *CompositeRuntime) launch(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	if err := c.prepare(ctx, entry); err != nil {
		return control.Evidence{}, err
	}
	return c.Containers.Launch(ctx, entry)
}

// LaunchInit makes one attempt at an init step of an allocation, which gets everything that
// the allocation itself has.
func (c *CompositeRuntime) LaunchInit(ctx context.Context, entry DesiredAllocation, attempt control.InitAttempt) (control.Evidence, error) {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	if c.Init == nil {
		return control.Evidence{}, fmt.Errorf("this node cannot run init steps")
	}
	if err := c.prepare(ctx, entry); err != nil {
		return control.Evidence{}, err
	}
	return c.Init.Start(ctx, entry, attempt)
}

// prepare puts in place what the record of an allocation names, short of its containers.
func (c *CompositeRuntime) prepare(ctx context.Context, entry DesiredAllocation) error {
	if c.Containers == nil {
		return fmt.Errorf("node has no container capability")
	}
	for _, ref := range entry.Secrets {
		if _, err := c.Secrets.Mount(ctx, entry.ID, ref); err != nil {
			return err
		}
	}
	if entry.Probe.Port > 0 || entry.Address != "" {
		if err := c.Networks.Ensure(ctx, entry); err != nil {
			return err
		}
	}
	// Last, when the network is there and nothing runs in it yet.
	leads := entry.Group.Redirects()
	if c.Firewall == nil {
		if len(leads) > 0 {
			return errors.New("it has a service on a port of another one, and this node has no firewall to lead it there")
		}
		return nil
	}
	if err := c.Firewall.Lead(ctx, entry.ID, leads); err != nil {
		return err
	}
	return c.Firewall.Protect(ctx, entry)
}

// SyncFirewall puts the network policy in force on everything that runs here.
// A node that was restarted needs it, and so does a change that failed halfway.
func (c *CompositeRuntime) SyncFirewall(ctx context.Context) error {
	if c.Firewall == nil {
		return nil
	}
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	return c.Firewall.Sync(ctx)
}

// errWithdrawn reports that the server withdrew an allocation while the node
// was about to restart it.
var errWithdrawn = errors.New("allocation is no longer meant to run")

// Resume restarts an allocation on the node's own initiative. The record is
// read again under the lock: the server may have stopped or deleted the
// allocation since the caller looked.
func (c *CompositeRuntime) Resume(ctx context.Context, desired *DesiredState, id string) (control.Evidence, error) {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	entry, ok := desired.Get(id)
	if !ok || !entry.Running {
		return control.Evidence{}, errWithdrawn
	}
	return c.launch(ctx, entry)
}

func (c *CompositeRuntime) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	if lifecycleActions[action.Kind] {
		c.lifecycle.Lock()
		defer c.lifecycle.Unlock()
	}
	return c.execute(ctx, action)
}

func (c *CompositeRuntime) execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	switch action.Kind {
	case control.ActionPublishRoute, control.ActionRemoveRoute:
		if c.Routes == nil {
			return control.Evidence{}, fmt.Errorf("node has no routing capability")
		}
		return c.Routes.Execute(ctx, action)
	case control.ActionApplyPolicy:
		if c.Firewall == nil {
			// A node with no firewall says so instead of failing, because it
			// is a fact about the host and trying again changes nothing. The
			// control plane does not take this for an installed policy, so a
			// goal that declares one is not met here.
			return control.Evidence{
				Kind: control.EvidencePolicyApplied, Target: action.Node,
				Observed: map[string]string{"enforced": "false"},
			}, nil
		}
		evidence, err := c.Firewall.Execute(ctx, action)
		if c.Services != nil {
			// Callers on other nodes are not stopped by any rule in a container.
			c.Services.Rejudge()
		}
		return evidence, err
	case control.ActionPublishZone:
		if action.Zone == nil {
			return control.Evidence{}, fmt.Errorf("publish zone requires a zone")
		}
		// Name resolution is optional per node, so one without a resolver says
		// that it serves nothing. It must not repeat the fingerprint back: that
		// would confirm names nobody can look up.
		if c.Resolver == nil {
			return control.Evidence{
				Kind: control.EvidenceZonePublished, Target: action.Node,
				Observed: map[string]string{"served": "false"},
			}, nil
		}
		// The name comes last, when what it leads to is there and may be used.
		if c.Services != nil {
			if err := c.Services.Apply(*action.Zone); err != nil {
				return control.Evidence{}, err
			}
			if c.Firewall != nil {
				if err := c.Firewall.Sync(ctx); err != nil {
					return control.Evidence{}, err
				}
			}
		}
		if err := c.Resolver.Apply(*action.Zone); err != nil {
			return control.Evidence{}, err
		}
		return control.Evidence{
			Kind: control.EvidenceZonePublished, Target: action.Node,
			Observed: map[string]string{
				"names":       fmt.Sprint(len(action.Zone.Records)),
				"fingerprint": action.Zone.Fingerprint(),
			},
		}, nil
	case control.ActionAttachNetwork:
		if c.Networks == nil {
			return control.Evidence{}, fmt.Errorf("node has no network capability")
		}
		return c.Networks.Execute(ctx, action)
	case control.ActionMountSecret:
		if c.Secrets == nil {
			return control.Evidence{}, fmt.Errorf("node has no secret capability")
		}
		return c.Secrets.Execute(ctx, action)
	case control.ActionCreateVolume, control.ActionAttachVolume,
		control.ActionDetachVolume, control.ActionSnapshotVolume,
		control.ActionRestoreSnapshot, control.ActionBackupSnapshot,
		control.ActionQuiesceVolume, control.ActionTransferVolume,
		control.ActionAdoptVolume, control.ActionPruneSnapshots,
		control.ActionVerifyBackup:
		if c.Volumes == nil {
			return control.Evidence{}, fmt.Errorf("node has no volume capability")
		}
		return c.Volumes.Execute(ctx, action)
	case control.ActionDatabaseBackup:
		if c.Databases == nil {
			return control.Evidence{}, fmt.Errorf("node has no database capability")
		}
		return c.Databases.Execute(ctx, action)
	case control.ActionGrantTools, control.ActionDrainAllocation:
		if c.Agents == nil {
			return control.Evidence{}, fmt.Errorf("node has no agent capability")
		}
		return c.Agents.Execute(ctx, action)
	case control.ActionRemoveAbandoned:
		// The same stop and delete as for any allocation, so a copy that was
		// replaced while this node was away leaves nothing behind either. Both
		// succeed on what is already gone, which is what a rebooted node has and
		// what a retry finds.
		for _, kind := range []control.ActionKind{
			control.ActionStopAllocation, control.ActionDeleteAllocation,
		} {
			step := action
			step.Kind = kind
			if _, err := c.execute(ctx, step); err != nil {
				return control.Evidence{}, err
			}
		}
		return control.Evidence{Kind: control.EvidenceAbandonedRemoved, Target: action.Target}, nil
	case control.ActionDeleteAllocation:
		if c.Containers == nil {
			return control.Evidence{}, fmt.Errorf("node has no container capability")
		}
		evidence, err := c.Containers.Execute(ctx, action)
		if err != nil {
			return control.Evidence{}, err
		}
		// A deleted allocation must never leave a namespace or address behind,
		// so teardown is part of delete rather than a separately proposed step
		// an agent could forget.
		if c.Networks != nil {
			if _, detachErr := c.Networks.Detach(ctx, action.Target); detachErr != nil {
				return control.Evidence{}, detachErr
			}
		}
		// A deleted workload must not leave credentials readable on the node.
		if c.Secrets != nil {
			if releaseErr := c.Secrets.Release(action.Target); releaseErr != nil {
				return control.Evidence{}, releaseErr
			}
		}
		// Its init steps have ended, or the server would not have it deleted.
		if c.Init != nil && c.Init.Journal != nil {
			if err := c.Init.Journal.Forget(action.Target); err != nil {
				return control.Evidence{}, err
			}
		}
		// A deleted agent must not strand the work it held. Waiting for the
		// claim lease to lapse would leave a task undelivered for minutes when
		// the node already knows the holder is gone.
		for _, queue := range c.Queues {
			if queue != nil {
				if releaseErr := queue.ReleaseAllocation(action.Target); releaseErr != nil {
					return control.Evidence{}, releaseErr
				}
			}
		}
		// A deleted agent must not leave its credential readable on the node, or
		// keep a queue binding a later allocation could inherit.
		if c.RuntimeAPI != nil {
			if releaseErr := c.RuntimeAPI.Revoke(action.Target); releaseErr != nil {
				return control.Evidence{}, releaseErr
			}
		}
		// A deleted agent must not leave its tool envelope behind. A later
		// allocation reusing the identifier would otherwise inherit capabilities
		// nobody granted it.
		if c.Agents != nil {
			c.Agents.Release(action.Target)
		}
		return evidence, nil
	case control.ActionCreateAllocation:
		if c.Containers == nil {
			return control.Evidence{}, fmt.Errorf("node has no container capability")
		}
		evidence, err := c.Containers.Execute(ctx, action)
		if err != nil {
			return control.Evidence{}, err
		}
		// An agent allocation's ceiling is recorded from the authorized action,
		// not from anything the runtime reports. Reserving here rather than at
		// start means the meter exists before the agent can spend against it.
		if c.Agents != nil && !action.Budget.IsZero() {
			c.Agents.Reserve(action.Target, action.Budget)
			// The runtime credential is issued with the reservation so it exists
			// before the container starts. An agent that came up first would
			// have a window with no way to identify itself.
			if c.RuntimeAPI != nil {
				token, err := c.Agents.IssueToken(action.Target)
				if err != nil {
					return control.Evidence{}, err
				}
				if err := c.RuntimeAPI.Provision(action.Target, token); err != nil {
					return control.Evidence{}, err
				}
			}
		}
		return evidence, nil
	default:
		if c.Containers == nil {
			return control.Evidence{}, fmt.Errorf("node has no container capability")
		}
		return c.Containers.Execute(ctx, action)
	}
}

func (c *CompositeRuntime) Close() error {
	var err error
	if c.Containers != nil {
		err = c.Containers.Close()
	}
	if c.Routes != nil {
		if closeErr := c.Routes.Close(); err == nil {
			err = closeErr
		}
	}
	if c.Networks != nil {
		if closeErr := c.Networks.Close(); err == nil {
			err = closeErr
		}
	}
	if c.Secrets != nil {
		if closeErr := c.Secrets.Close(); err == nil {
			err = closeErr
		}
	}
	if c.Volumes != nil {
		if closeErr := c.Volumes.Close(); err == nil {
			err = closeErr
		}
	}
	if c.Databases != nil {
		if closeErr := c.Databases.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}
