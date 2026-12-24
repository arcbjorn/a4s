package node

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/arcbjorn/a4s/control"
)

// RouteBackend applies an atomic route snapshot to a gateway. The real
// implementation writes a gateway configuration and reloads it; the control
// plane never speaks the gateway's own configuration language.
type RouteBackend interface {
	Apply(context.Context, []control.RouteSnapshot) error
}

// Router handles route actions on the node. It is separate from the container
// runtime because publishing a route and starting a container are different
// capabilities that should not share an implementation or a blast radius.
//
// The gateway consumes a whole snapshot rather than incremental edits, so a
// partially applied change cannot leave routing in a state no one authorized.
type Router struct {
	mu      sync.Mutex
	backend RouteBackend
	routes  map[string]control.Route
	// Endpoints resolves a workload to the instances currently observed
	// serving it. Without it a route is published with no upstream, which the
	// gateway answers honestly rather than silently dropping.
	Endpoints func(workload string) []control.Endpoint
}

func NewRouter(backend RouteBackend) *Router {
	return &Router{backend: backend, routes: make(map[string]control.Route)}
}

func (r *Router) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch action.Kind {
	case control.ActionPublishRoute:
		if action.Target == "" || action.Workload == "" {
			return control.Evidence{}, fmt.Errorf("publish route requires target and workload")
		}
		previous, existed := r.routes[action.Target]
		r.routes[action.Target] = control.Route{
			Host: action.Target, Workload: action.Workload,
			Port: action.Port, Exposure: action.Exposure,
		}
		if err := r.apply(ctx); err != nil {
			// Restore the prior snapshot so a failed apply does not leave the
			// node believing in a route the gateway never accepted.
			if existed {
				r.routes[action.Target] = previous
			} else {
				delete(r.routes, action.Target)
			}
			return control.Evidence{}, fmt.Errorf("publish route %q: %w", action.Target, err)
		}
		return control.Evidence{
			Kind: control.EvidenceRouteReachable, Target: action.Target,
			Observed: map[string]string{
				"workload": action.Workload,
				"port":     fmt.Sprint(action.Port),
				"exposure": action.Exposure,
			},
		}, nil

	default:
		return control.Evidence{}, fmt.Errorf("router does not support action kind %q", action.Kind)
	}
}

func (r *Router) apply(ctx context.Context) error {
	if r.backend == nil {
		return nil
	}
	hosts := make([]string, 0, len(r.routes))
	for host := range r.routes {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	snapshot := make([]control.RouteSnapshot, 0, len(hosts))
	for _, host := range hosts {
		route := r.routes[host]
		entry := control.RouteSnapshot{
			Host: route.Host, Workload: route.Workload,
			Port: route.Port, Exposure: route.Exposure,
		}
		if r.Endpoints != nil {
			entry.Endpoints = r.Endpoints(route.Workload)
		}
		snapshot = append(snapshot, entry)
	}
	return r.backend.Apply(ctx, snapshot)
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
	// RuntimeAPI is the workload-facing surface agents call. It holds the
	// per-allocation credential, so it participates in allocation lifecycle.
	RuntimeAPI *RuntimeAPI
	// Firewall installs compiled nftables policy. Optional: without it the node
	// runs unfiltered.
	Firewall *Firewall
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

func (c *CompositeRuntime) launch(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	if c.Containers == nil {
		return control.Evidence{}, fmt.Errorf("node has no container capability")
	}
	for _, ref := range entry.Secrets {
		if _, err := c.Secrets.Mount(ctx, entry.ID, ref); err != nil {
			return control.Evidence{}, err
		}
	}
	if entry.Probe.Port > 0 || entry.Address != "" {
		if err := c.Networks.Ensure(ctx, entry); err != nil {
			return control.Evidence{}, err
		}
	}
	return c.Containers.Launch(ctx, entry)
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
	case control.ActionPublishRoute:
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
		return c.Firewall.Execute(ctx, action)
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
