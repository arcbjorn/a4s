package control

import (
	"errors"
	"fmt"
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
	mu    sync.Mutex
	base  World
	world World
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

func (p *DurableProjector) World() World {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneWorld(p.world)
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
	next, err := Project(p.world, evidence)
	if err != nil {
		return err
	}
	if record != nil {
		if err := record(next.Revision); err != nil {
			return err
		}
	}
	p.world = next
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
	if evidence.Kind == EvidenceRouteReachable {
		return extendRoute(&p.world, evidence)
	}
	allocation, ok := p.world.Allocations[evidence.Target]
	if !ok || evidence.Observed["ready"] != "true" ||
		!allocation.ReadyAt(evidence.ObservedAt) ||
		!evidence.ExpiresAt.After(allocation.ReadyExpiresAt) ||
		p.world.Backoff[allocation.ID] != nil ||
		p.world.KnownGood[allocation.Workload] != allocation.Image {
		return false
	}
	allocation.ReadyExpiresAt = evidence.ExpiresAt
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
	p.world = rebuilt
	return nil
}
