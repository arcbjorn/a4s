package server

// Reconciliation runs at an interval, so that nothing depends on a change being noticed. An operator
// who has just submitted a goal should not have to wait for the next interval, so changes are also
// announced here. An announcement that is lost costs one interval and nothing else.

// wakes is how many announcements are kept for a reconciler that is busy.
const wakes = 256

// Changed announces goals that were submitted, removed or approved, by ID. An empty ID means that
// something was released that other goals may wait for, such as a GPU.
func (s *Server) Changed() <-chan string { return s.changed }

// announce never blocks. The caller may hold the mutex.
func (s *Server) announce(goalID string) {
	select {
	case s.changed <- goalID:
	default:
	}
}
