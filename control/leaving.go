package control

import (
	"fmt"
	"slices"
)

// Taking away what a goal has created.
//
// A goal that leaves is driven like any other, only toward nothing: no route, no copy.
// The same agents propose the steps and the kernel authorizes them by the same rules, so
// there is no second way to stop a workload. The route goes first, so that nobody is sent
// to a copy that has stopped, and volumes stay where they are: a4s has no action that
// destroys one.

// Leaving returns the goal in the form that has nothing left of it. Nobody can submit
// one like it, because a goal has to ask for a copy.
func (g Goal) Leaving() Goal {
	g.Route, g.Canary = nil, nil
	g.Workload.Replicas = 0
	// The run of a job is not waited for. Whoever deletes a job wants it to end.
	g.Workload.Schedule = nil
	if g.Workload.Runtime != nil {
		runtime := *g.Workload.Runtime
		// Work that is still queued starts no more workers.
		runtime.Queue = ""
		g.Workload.Runtime = &runtime
	}
	return g
}

func (g Goal) leaving() bool { return g.Workload.Replicas < 1 }

// remains lists what is still there of a goal that leaves, by the node that has it. A
// node that was taken out of the inventory is not asked for anything any more.
func remains(goal Goal, world World) []string {
	seen := make(map[string]bool)
	add := func(id string) {
		if node := world.Nodes[id]; node != nil && !node.Absent {
			seen[id] = true
		}
	}
	for _, route := range world.Routes {
		if route.Workload == goal.Workload.Name {
			add(route.Node)
			for _, id := range route.Leftover {
				add(id)
			}
		}
	}
	for _, held := range []map[string]*Allocation{world.Allocations, world.Abandoned} {
		for _, allocation := range held {
			if allocation.Workload == goal.Workload.Name {
				add(allocation.Node)
			}
		}
	}
	return sortedNames(seen)
}

// checkMayLeave refuses to take anything away, the route included, while an operator has
// to approve the end of a copy that holds durable data.
func checkMayLeave(goal Goal, world World) error {
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name || !slices.Contains(remains(goal, world), allocation.Node) {
			continue
		}
		if err := checkMayDelete(goal, world, allocation); err != nil {
			return fmt.Errorf("the goal was deleted and its workload keeps running: %w", err)
		}
	}
	return nil
}

// checkUnrouted refuses to stop a copy of a goal that leaves while a gateway that can be
// reached still serves its route.
func checkUnrouted(goal Goal, world World) error {
	if routes := unwantedRoutes(goal, world); len(routes) > 0 {
		return fmt.Errorf("the gateway on node %q serves %q until the route is removed",
			routes[0].Node, routes[0].Target)
	}
	return nil
}

// leavingObstacle says what keeps a goal from being gone, once nothing more can be done.
func leavingObstacle(goal Goal, world World) error {
	for _, id := range remains(goal, world) {
		if !world.Nodes[id].Healthy {
			return fmt.Errorf("what node %q has of workload %q is removed once it answers again",
				id, goal.Workload.Name)
		}
	}
	return nil
}
