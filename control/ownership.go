package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Clone returns a copy that shares nothing with the original.
//
// A goal holds slices and pointers, so an ordinary copy would let whoever
// submitted it change what is being driven after it was judged. The copy goes
// through the encoding history uses, which makes a goal held in memory the same
// as the one a restart would read back, and which a new field cannot be
// forgotten in.
func (g Goal) Clone() Goal {
	raw, err := json.Marshal(g)
	if err != nil {
		// A goal is plain data and always encodes.
		return g
	}
	var clone Goal
	if err := json.Unmarshal(raw, &clone); err != nil {
		return g
	}
	clone.AcceptedAt, clone.Generation = g.AcceptedAt, g.Generation
	return clone
}

// Equal reports whether two goals ask for the same thing, field by field.
func (g Goal) Equal(other Goal) bool {
	mine, err := json.Marshal(g)
	if err != nil {
		return false
	}
	theirs, err := json.Marshal(other)
	return err == nil && bytes.Equal(mine, theirs)
}

// CheckOwnership reports what a goal claims that another goal already owns.
//
// A workload, a volume, and a hostname each belong to one goal. Replicas are
// named after the workload, so two goals naming the same one would take turns
// undoing each other's work, both of them converging every time. One volume
// under two workloads would pass from one writer to the other whenever an
// update let go of it. A job that only reads the volume of another goal claims nothing.
//
// The others are every goal that has not been withdrawn, whether or not it can
// be driven at the moment. A goal is never in conflict with its own earlier
// version.
func CheckOwnership(goal Goal, others []Goal) error {
	for _, other := range others {
		if other.ID == goal.ID {
			continue
		}
		if other.Workload.Name == goal.Workload.Name {
			return ownedError("workload", goal.Workload.Name, other.ID)
		}
		for _, ref := range other.Workload.Volumes {
			if slices.ContainsFunc(goal.Workload.Volumes, func(own VolumeRef) bool { return sameVolume(own, ref) }) {
				return ownedError("volume", ref.Name, other.ID)
			}
		}
		for _, service := range other.Workload.Services {
			if slices.ContainsFunc(goal.Workload.Services, func(own ServiceAlias) bool {
				return own.Name == service.Name || own.names(goal.Workload.Name, service.Name) || service.names(other.Workload.Name, own.Name)
			}) {
				return ownedError("service", service.Name, other.ID)
			}
		}
		// A name that several share is nobody's own at the same time.
		for _, pair := range [][2]WorkloadSpec{{goal.Workload, other.Workload}, {other.Workload, goal.Workload}} {
			for _, name := range pair[0].Names {
				if slices.ContainsFunc(pair[1].Services, func(own ServiceAlias) bool { return own.Name == name || own.names(pair[1].Name, name) }) {
					return ownedError("service", name, other.ID)
				}
			}
		}
		if goal.Route != nil && other.Route != nil {
			if err := checkSharedHost(*goal.Route, *other.Route, other.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func ownedError(kind, name, owner string) error {
	return fmt.Errorf("%s %q belongs to goal %q; change that goal, or withdraw it first",
		kind, name, owner)
}

// canonicalHost makes two spellings of one hostname equal.
func canonicalHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// WithGoals returns the world together with the goals that share its nodes.
//
// A node has one set of service names and one network policy, and each is
// replaced as a whole. What belongs in them therefore depends on every goal,
// and one computed from a single goal would erase what the others need.
//
// The goals are what somebody asked for and not an observation, so they are
// never part of a projection.
func (w World) WithGoals(goals []Goal) World {
	w.goals = make([]Goal, 0, len(goals))
	for _, goal := range goals {
		w.goals = append(w.goals, goal.Effective())
	}
	return w
}

// WithRetries returns the world with what keeps failing in it, so that whoever looks at it
// sees what the engine gave up on.
func (w World) WithRetries(retries *Retries) World {
	w.retries = retries
	return w
}

// WithPolicy returns the world with the policy that plans are judged by, so that whoever
// looks at it sees the same choices as the engine.
func (w World) WithPolicy(policy Policy) World {
	w.limits = &policy
	return w
}

// sharing returns the goals that shape shared node state: this one as it is
// being driven now, and those behind every other workload as they were
// accepted. Another workload can belong to an earlier version of this same
// goal, which left it running when the goal moved on to a new name.
func (w World) sharing(goal Goal) []Goal {
	goals := []Goal{goal}
	for _, other := range w.goals {
		if other.Workload.Name != goal.Workload.Name {
			goals = append(goals, other)
		}
	}
	return goals
}
