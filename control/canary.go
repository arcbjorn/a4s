package control

import (
	"fmt"
	"slices"
	"sort"
	"time"
)

// Canary declares gradual traffic shifting for a rollout.
//
// Without it, a rollout replaces allocations one at a time and every ready
// replica takes an equal share of traffic the moment it becomes ready. That is
// safe for a change that works and abrupt for one that does not: the first new
// replica immediately serves 1/N of production. A canary makes the share
// explicit and advances it only on measured evidence.
//
// The weights are computed by the kernel from observed readiness, never proposed
// by an agent. An agent that could name its own traffic share could send all
// traffic to a version nothing has verified.
type Canary struct {
	// Steps are the percentages of traffic the new version takes, in order. The
	// last step must be 100, because a rollout that never reaches full traffic
	// never finishes.
	Steps []int `json:"steps"`
	// HoldFor is how long a step must be observed healthy before the next one.
	// Until then the rollout replaces no further copy either.
	// Zero means advance as soon as the step's replicas are ready, which is
	// appropriate only when readiness is a strong signal on its own.
	HoldFor Duration `json:"hold_for,omitempty"`
}

// Validate checks a canary is usable before anything is authorized against it.
func (c *Canary) Validate() error {
	if c == nil {
		return nil
	}
	if len(c.Steps) == 0 {
		return fmt.Errorf("canary needs at least one step")
	}
	previous := 0
	for _, step := range c.Steps {
		if step < 1 || step > 100 {
			return fmt.Errorf("canary step %d must be between 1 and 100", step)
		}
		// Strictly increasing: a step that repeats or goes backwards would either
		// stall the rollout or shift traffic away from a version already carrying
		// it, neither of which is a rollout.
		if step <= previous {
			return fmt.Errorf("canary steps must strictly increase, got %d after %d", step, previous)
		}
		previous = step
	}
	if c.Steps[len(c.Steps)-1] != 100 {
		return fmt.Errorf("the last canary step must be 100, got %d", previous)
	}
	if c.HoldFor < 0 {
		return fmt.Errorf("canary hold cannot be negative")
	}
	return nil
}

// WeightedEndpoint is one endpoint and the share of traffic it should receive.
type WeightedEndpoint struct {
	Endpoint
	// Weight is a relative share, not a percentage. A gateway divides each
	// endpoint's weight by the total, so the numbers stay integers and no
	// rounding error accumulates across a snapshot.
	Weight int `json:"weight"`
	// Version is the image this endpoint runs, so an operator reading a snapshot
	// can see which side of a canary an endpoint is on.
	Version string `json:"version,omitempty"`
}

// CanaryState reports where a canary rollout currently stands.
type CanaryState struct {
	// Target is the image the goal asks for.
	Target string `json:"target"`
	// Step is the traffic percentage currently authorized for the target.
	Step int `json:"step"`
	// TargetReady and PreviousReady count ready allocations on each side.
	TargetReady   int `json:"target_ready"`
	PreviousReady int `json:"previous_ready"`
	// Complete is true when every ready allocation runs the target image.
	Complete bool `json:"complete"`
	// HeldFor is how long the target side has been continuously healthy, taken
	// from its least-established replica.
	HeldFor Duration `json:"held_for,omitempty"`
	// Copies is how many replicas may run the target now. The rollout takes no
	// other copy away until the hold of this step is over.
	Copies int `json:"copies,omitempty"`
	// HeldUntil is when the hold of this step ends if nothing fails meanwhile. It
	// is zero while no hold is running.
	HeldUntil time.Time `json:"held_until,omitzero"`
}

// copiesFor is how many of the replicas a step needs on the new version. One
// always stays on the old version until the last step, to take the other requests
// and to be there if the new version fails.
func copiesFor(step, replicas int) int {
	if step >= 100 {
		return replicas
	}
	return max(1, min((step*replicas+99)/100, replicas-1))
}

// returning reports whether the goal asks for the version that was there before
// the others, as when an operator calls a rollout off. That one has proven itself
// already, and holding it back would leave requests with the version they want to be
// rid of.
//
// It is told by when the copies were created. How long they have been ready says
// nothing, because a restart of the node starts that over for all of them.
func returning(goal Goal, world World) bool {
	var target, other time.Time
	for _, allocation := range world.Allocations {
		created := allocation.CreatedAt
		if allocation.Workload != goal.Workload.Name || created.IsZero() {
			continue
		}
		first := &other
		if allocation.Image == goal.Workload.Image {
			first = &target
		}
		if first.IsZero() || created.Before(*first) {
			*first = created
		}
	}
	return !target.IsZero() && target.Before(other)
}

// EvaluateCanary computes the authorized traffic share for a canary rollout, and
// how many replicas may run the new version so far.
//
// Both are derived from what is actually ready rather than from a counter: a
// canary that advanced on a timer would keep shifting traffic toward a version
// whose replicas had since failed their probes. Deriving it means a regression in
// readiness pulls traffic back automatically.
//
// A step begins once the replicas it needs are ready and the hold of the step
// before is over. The copies that came first count for the first steps, so one more
// copy starts the hold of its own step and does not take back the earlier ones.
func EvaluateCanary(goal Goal, world World) CanaryState {
	state := CanaryState{Target: goal.Workload.Image}
	if goal.Canary == nil {
		return state
	}
	steps, hold := goal.Canary.Steps, goal.Canary.HoldFor.Duration()
	if returning(goal, world) {
		steps, hold = []int{100}, 0
	}
	now := world.Now()
	replicas := desiredReplicas(goal, world)
	var since []time.Time
	before := 0
	for _, allocation := range world.Allocations {
		if allocation.Workload != goal.Workload.Name || !allocation.ReadyAt(now) {
			continue
		}
		if allocation.Image == goal.Workload.Image {
			since = append(since, now.Add(-allocation.ReadyFor(now)))
		} else {
			state.PreviousReady++
			before = max(before, allocation.Replica+1)
		}
	}
	slices.SortFunc(since, time.Time.Compare)
	state.TargetReady = len(since)
	if len(since) > 0 {
		state.HeldFor = Duration(now.Sub(since[len(since)-1]))
	}

	reached, ends := -1, time.Time{}
	for position, step := range steps {
		needed := copiesFor(step, replicas)
		if len(since) < needed {
			break
		}
		begun := since[needed-1]
		if begun.Before(ends) {
			begun = ends
		}
		if begun.After(now) {
			break
		}
		reached, ends = position, begun.Add(hold)
	}
	state.Copies = copiesFor(steps[max(reached, 0)], replicas)
	if reached >= 0 && reached < len(steps)-1 {
		if ends.After(now) {
			state.HeldUntil = ends
		} else {
			state.Copies = copiesFor(steps[reached+1], replicas)
		}
	}

	// Nothing else is serving, so the target carries everything. This covers the
	// first deploy of a workload, where withholding traffic would mean the
	// service never comes up at all.
	if state.PreviousReady == 0 {
		state.Step = 100
		state.Complete = state.TargetReady > 0
		return state
	}
	if state.TargetReady == 0 {
		// The new version has nothing ready, so it gets no traffic. This is the
		// case that makes a failed canary safe: a version that never becomes
		// ready never receives a request.
		state.Step = 0
		return state
	}

	// A rollout relies on the service coping with one copy less. So a copy takes at
	// most what it would take then, on either side. The new version waits with its
	// share for the copies to carry it, and gets more than its step when too few are
	// left of the old one, such as between two steps. A service that grows at the
	// same time had fewer copies before, and those keep what they carried.
	carry := func(copies, of int) int { return min(100, copies*100/max(1, of-1)) }
	share := min(steps[max(reached, 0)], carry(state.TargetReady, replicas))
	even := state.TargetReady * 100 / (state.TargetReady + state.PreviousReady)
	beyond := 100 - carry(state.PreviousReady, min(before, replicas))
	state.Step = max(1, share, min(beyond, even))
	return state
}

// checkHeld refuses to replace a copy of the old version while a canary holds, or
// while the copies its step needs are not all ready. Without that a hold would limit
// the share of requests only, and only until the last old copy is gone.
//
// A copy that leaves for another reason is not held: one that is beyond the count,
// or on a node an operator is emptying. Nor is one that does not serve while the
// service is short of copies, since what replaces it may be the repair.
func checkHeld(goal Goal, world World, allocation *Allocation) error {
	desired := desiredReplicas(goal, world)
	if goal.Canary == nil || goal.Workload.Schedule != nil ||
		allocation.Image == goal.Workload.Image || allocation.Replica >= desired {
		return nil
	}
	if node := world.Nodes[allocation.Node]; node == nil || node.Cordoned {
		return nil
	}
	if !allocation.ReadyAt(world.Now()) && servingAllocations(goal, world) < max(1, disruptionFloor(goal)) {
		return nil
	}
	// A place that is empty is filled with the new version, so it counts as that.
	next := desired + 1
	for _, held := range world.Allocations {
		if held.Workload == goal.Workload.Name && held.Phase == AllocationRunning &&
			held.Image != goal.Workload.Image && held.Replica < desired {
			next--
		}
	}
	state := EvaluateCanary(goal, world)
	if next <= state.Copies {
		return nil
	}
	if !state.HeldUntil.IsZero() {
		return Pacing{Until: state.HeldUntil, Reason: fmt.Sprintf(
			"the canary of %q holds with %d of %d copies on the new version",
			goal.Workload.Name, state.Copies, desired)}
	}
	return fmt.Errorf("%q stays until the canary has %d ready copies of the new version, there are %d",
		allocation.ID, state.Copies, state.TargetReady)
}

// WeightEndpoints distributes traffic across endpoints according to a canary.
//
// Endpoints on the target version share the authorized step between them, and
// the rest share the remainder. The weights sum to 100 or a multiple of
// 100 when a group has more endpoints than percentage points.
func WeightEndpoints(goal Goal, world World, endpoints []Endpoint) []WeightedEndpoint {
	weighted := make([]WeightedEndpoint, 0, len(endpoints))
	if len(endpoints) == 0 {
		return weighted
	}

	versions := make(map[string]string, len(endpoints))
	for _, allocation := range world.Allocations {
		versions[allocation.ID] = allocation.Image
	}

	// Without a canary every endpoint is equal, which is the existing behaviour.
	if goal.Canary == nil {
		for _, endpoint := range endpoints {
			weighted = append(weighted, WeightedEndpoint{
				Endpoint: endpoint, Weight: 1, Version: versions[endpoint.Allocation],
			})
		}
		return weighted
	}

	state := EvaluateCanary(goal, world)
	var target, previous []Endpoint
	for _, endpoint := range endpoints {
		if versions[endpoint.Allocation] == goal.Workload.Image {
			target = append(target, endpoint)
		} else {
			previous = append(previous, endpoint)
		}
	}

	// One side being empty means there is nothing to split: whoever is serving
	// takes all of it, and a zero-weight snapshot would black-hole the route. An
	// endpoint without any share is left out.
	switch {
	case len(target) == 0 || state.Step <= 0:
		return equalWeights(previous, versions)
	case len(previous) == 0 || state.Step >= 100:
		return equalWeights(target, versions)
	}

	// Scale both groups together so no positive share rounds down to zero
	// and no minimum weight changes the authorized ratio.
	scale := 1
	if state.Step > 0 && state.Step < 100 {
		scale = max(1+(len(target)-1)/state.Step, 1+(len(previous)-1)/(100-state.Step))
	}
	weighted = append(weighted, shareAcross(target, scale*state.Step, versions)...)
	weighted = append(weighted, shareAcross(previous, scale*(100-state.Step), versions)...)
	sort.Slice(weighted, func(i, j int) bool {
		return weighted[i].Allocation < weighted[j].Allocation
	})
	return weighted
}

// shareAcross splits a percentage across endpoints, giving the remainder to the
// first so the total is exact rather than lost to integer division.
func shareAcross(endpoints []Endpoint, share int, versions map[string]string) []WeightedEndpoint {
	weighted := make([]WeightedEndpoint, 0, len(endpoints))
	if len(endpoints) == 0 || share <= 0 {
		return weighted
	}
	each := share / len(endpoints)
	remainder := share % len(endpoints)
	for index, endpoint := range endpoints {
		weight := each
		if index < remainder {
			weight++
		}
		weighted = append(weighted, WeightedEndpoint{
			Endpoint: endpoint, Weight: weight, Version: versions[endpoint.Allocation],
		})
	}
	return weighted
}

func equalWeights(endpoints []Endpoint, versions map[string]string) []WeightedEndpoint {
	weighted := make([]WeightedEndpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		weighted = append(weighted, WeightedEndpoint{
			Endpoint: endpoint, Weight: 1, Version: versions[endpoint.Allocation],
		})
	}
	sort.Slice(weighted, func(i, j int) bool {
		return weighted[i].Allocation < weighted[j].Allocation
	})
	return weighted
}
