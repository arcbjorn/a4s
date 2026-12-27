package control

// Which version of a goal something was decided for.
//
// A goal is edited in place: it keeps its id and gets another document. Everything that
// is said about it, an operator's approval above all, was said about one of those
// documents. The generation is what tells them apart. It is counted by the server and is
// no part of the document, so nobody can set it, and it goes on where it was when a goal
// that was withdrawn comes back.

// Succeeds returns the goal with its generation, given the last version that was ever
// accepted under its id, or nil for the first one.
//
// Every change of the document is a new generation, one of its objective included:
// whoever approved the old text has not seen the new one. What the server does to a goal
// that follows a registry is none, because the document stays what it was.
func (g Goal) Succeeds(previous *Goal) Goal {
	switch {
	case previous == nil || previous.Generation == 0:
		g.Generation = 1
	case previous.Document().Equal(g.Document()):
		g.Generation = previous.Generation
	default:
		g.Generation = previous.Generation + 1
	}
	return g
}

// covers reports whether an approval was given for a goal as it is now.
//
// One without a generation is from the inventory a server was started with, which an
// operator wrote and which belongs to no version of a goal. A grant in history that has
// none is from before they were counted. What it was given for is not known, so it is
// good for nothing and has to be given again. Only a goal that nobody counts either, as in
// a simulation, takes it.
func (a *Approval) covers(goal Goal) bool {
	switch {
	case a == nil || a.GoalID != goal.ID:
		return false
	case a.unbound:
		return goal.Generation == 0
	}
	return a.Generation == 0 || a.Generation == goal.Generation
}

// Accepted returns the goal a goal.submitted event records, as it stood from then on.
// The version before it is given if one was standing, and the last one there ever was.
func (e Event) Accepted(standing, last *Goal) Goal {
	goal := e.Goal.AcceptedAfter(standing, e.At).Apart(last)
	if goal.Generation = e.Generation; goal.Generation == 0 {
		goal = goal.Succeeds(last)
	}
	return goal
}
