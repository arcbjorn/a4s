package control

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"sync"
)

// EvidenceSource replays recorded evidence in the order it was observed. The
// event log implements it, which is what lets a restarted server rebuild
// authoritative state instead of trusting an in-memory cache.
type EvidenceSource interface {
	ReplayEvidence() ([]Evidence, error)
}

// DurableProjector rebuilds the world from recorded evidence and keeps it
// current as new evidence arrives. It is the server-side counterpart to
// MemoryExecutor's in-process projection.
//
// The base world holds facts that are not derived from evidence: node
// inventory, capacity, and operator approvals. Everything else, including every
// allocation and route, is replayed. A projection that cannot be rebuilt from
// the log is a projection the server cannot recover after a crash.
type DurableProjector struct {
	mu   sync.Mutex
	base World
	// world is shared with everybody who asked for it, so it is never written to. A change
	// makes another one.
	world World
	// kept is a copy that nobody else has, while somebody checks that this holds.
	kept *World
}

// NewDurableProjector rebuilds a world by replaying every recorded piece of
// evidence over the supplied base. Replay failure is fatal rather than
// tolerated: silently discarding evidence would produce a world that disagrees
// with the durable history it claims to summarize.
func NewDurableProjector(base World, source EvidenceSource) (*DurableProjector, error) {
	base.normalize()
	projector := &DurableProjector{base: cloneWorld(base), world: cloneWorld(base)}
	if source == nil {
		return projector, nil
	}
	evidence, err := source.ReplayEvidence()
	if err != nil {
		return nil, fmt.Errorf("replay evidence: %w", err)
	}
	if projector.world, err = replay(projector.world, evidence); err != nil {
		return nil, err
	}
	return projector, nil
}

// AbsentNodeReason is the cordon reason of a node that history mentions and the
// base world does not.
const AbsentNodeReason = "recorded in history but absent from the node inventory"

// replay projects recorded evidence onto a base world.
//
// History outlives the inventory it was recorded against. An operator removes a
// node they retired, or reads a log without the scenario it was served with, and
// what the log says about that node still happened. Refusing to replay it would
// keep the server down over a machine nobody has any more, and leaving it out
// would forget the allocations and data recorded there, so that a stateful
// workload would be started again on an empty volume.
//
// The node is therefore stood in for: cordoned and without capacity, so nothing
// is placed on it, and still holding what history put there. Only replay does
// this. Live evidence about a node the operator never described is refused.
func replay(world World, evidence []Evidence) (World, error) {
	for index, item := range evidence {
		next, err := Project(world, item)
		var unknown *unknownNodeError
		for errors.As(err, &unknown) && unknown.node != "" && world.Nodes[unknown.node] == nil {
			world.Nodes[unknown.node] = &Node{
				ID: unknown.node, Cordoned: true, CordonReason: AbsentNodeReason, Absent: true,
			}
			next, err = Project(world, item)
		}
		if err != nil {
			return World{}, fmt.Errorf("replay evidence %d (%s for %q): %w", index+1, item.Kind, item.Target, err)
		}
		world = next
	}
	return world, nil
}

// World returns the world as it is now. It is shared and read only: what is in its maps stays
// as it is, also when the world moves on. Whoever wants to try something out takes a copy.
//
// It is asked for many times in every look at every goal, and a copy each time was most of
// what a server with many workloads did.
func (p *DurableProjector) World() World {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkShared()
	return p.world
}

// Clone returns a world that the caller can change.
func (w World) Clone() World { return cloneWorld(w) }

// sharedWorldVariable has the projector look for whoever writes to a world that is shared. The
// tests set it.
const sharedWorldVariable = "A4S_CHECK_SHARED_WORLD"

var checksSharedWorld = os.Getenv(sharedWorldVariable) != ""

// ChecksSharedWorld reports whether everything that is kept is to be compared with what it was
// made from.
func ChecksSharedWorld() bool { return checksSharedWorld }

func (p *DurableProjector) checkShared() {
	if !checksSharedWorld {
		return
	}
	now := cloneWorld(p.world)
	if p.kept != nil {
		before, after := reflect.ValueOf(*p.kept), reflect.ValueOf(now)
		for i := range before.NumField() {
			if field := before.Type().Field(i); field.IsExported() && !reflect.DeepEqual(before.Field(i).Interface(), after.Field(i).Interface()) {
				panic("somebody has written to " + field.Name + " of a world that is shared")
			}
		}
	}
	p.kept = &now
}

func (p *DurableProjector) Project(evidence Evidence) error {
	return p.ProjectWithRecord(evidence, nil)
}

// ProjectWithRecord validates an observation, records it, then publishes the
// validated world. The callback is given the revision the world will have. It
// runs under the projection lock and must not call back into the projector.
func (p *DurableProjector) ProjectWithRecord(evidence Evidence, record func(revision uint64) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkShared()
	next, err := Project(p.world, evidence)
	if err != nil {
		return err
	}
	if record != nil {
		if err := record(next.Revision); err != nil {
			return err
		}
	}
	p.world, p.kept = next, nil
	return nil
}

// ExtendReadiness prolongs a readiness observation the world already holds.
//
// Only the expiry moves, and the revision does not. An observation that would
// change anything else is refused, because every other change has to be recorded
// first: readiness that was not held or has lapsed, a failure history it would
// clear, or a known-good version it would replace. What is lost on a restart is
// therefore only the expiry, and the restarted server measures again before it
// relies on it.
//
// The same goes for a route. Only the expiry and the details of a failure move,
// and a change of the verdict is refused.
func (p *DurableProjector) ExtendReadiness(evidence Evidence) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkShared()
	defer func() { p.kept = nil }()
	if evidence.Kind == EvidenceRouteReachable {
		route := p.world.Routes[evidence.Target]
		if route == nil {
			return false
		}
		next, extended := p.world, *route
		next.Routes = maps.Clone(p.world.Routes)
		next.Routes[evidence.Target] = &extended
		if !extendRoute(&next, evidence) {
			return false
		}
		p.world = next
		return true
	}
	allocation, ok := p.world.Allocations[evidence.Target]
	if !ok || evidence.Observed["ready"] != "true" ||
		!allocation.ReadyAt(evidence.ObservedAt) ||
		!evidence.ExpiresAt.After(allocation.ReadyExpiresAt) ||
		p.world.Backoff[allocation.ID] != nil ||
		p.world.KnownGood[allocation.Workload] != allocation.Image {
		return false
	}
	extended := *allocation
	extended.ReadyExpiresAt = evidence.ExpiresAt
	p.world.Allocations = maps.Clone(p.world.Allocations)
	p.world.Allocations[evidence.Target] = &extended
	return true
}

// Rebuild recomputes the world from the base and the supplied evidence. It is
// the recovery path used after restart and the check that the projection really
// is a pure function of recorded history.
func (p *DurableProjector) Rebuild(source EvidenceSource) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	rebuilt := cloneWorld(p.base)
	if source != nil {
		evidence, err := source.ReplayEvidence()
		if err != nil {
			return fmt.Errorf("replay evidence: %w", err)
		}
		if rebuilt, err = replay(rebuilt, evidence); err != nil {
			return err
		}
	}
	p.world, p.kept = rebuilt, nil
	return nil
}
