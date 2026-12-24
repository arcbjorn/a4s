package server

import (
	"errors"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// What an operator decides during a pull reaches the plan that is waiting for
// it. The rest of a plan made for a goal that is gone is not carried out.
func TestGoalChangedDuringAPullStopsThePlan(t *testing.T) {
	tests := map[string]struct {
		change func(*Server) error
		stops  bool
	}{
		"withdrawn": {func(s *Server) error { return s.Withdraw("web-public", "", "arc") }, true},
		"replaced":  {func(s *Server) error { return s.Submit(goalWithImage(nextImage)) }, true},
		"submitted again as it was": {func(s *Server) error {
			if err := s.Withdraw("web-public", "", "arc"); err != nil {
				return err
			}
			return s.Submit(testGoal())
		}, false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server, _ := openOwned(t)
			defer server.Close()
			executor := control.NewMemoryExecutor(baseWorld())
			changed := false
			err := server.Reconcile("web-public", interrupting{executorOver{executor}, control.ActionPullImage, func() {
				if changed {
					return
				}
				changed = true
				if err := test.change(server); err != nil {
					t.Error(err)
				}
			}}, webProber(executor, "web-0")())
			var gone *control.GoalChanged
			if !changed || errors.As(err, &gone) != test.stops {
				t.Fatalf("changed %t, ended with %v", changed, err)
			}
			if got := len(server.World().Allocations); (got == 0) != test.stops {
				t.Fatalf("%d allocations", got)
			}
			if name != "replaced" {
				return
			}
			if err := server.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
				t.Fatal(err)
			}
			if got := server.World().Allocations["web-0"].Image; got != nextImage {
				t.Fatalf("runs %s", got)
			}
		})
	}
}
