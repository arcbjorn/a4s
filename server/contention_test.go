package server

import (
	"errors"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
)

// refusingExecutor fails the test if the server it belongs to acts at all.
type refusingExecutor struct{ t *testing.T }

func (e refusingExecutor) Execute(action control.Action) (control.Evidence, error) {
	e.t.Errorf("the superseded server dispatched %s", action.Kind)
	return control.Evidence{}, errors.New("unexpected dispatch")
}

// The primary was believed dead and its standby promoted, and then it turned out
// to be alive. Both have the same node keys and the same goals. The one that
// was superseded has to stop on its own, because nothing else will stop it.
func TestSupersededPrimaryStopsActing(t *testing.T) {
	primary, key, standby, _ := standbyPair(t)
	if _, err := standby.Ingest(primary.Records(standby.Head().Sequence, 0)); err != nil {
		t.Fatal(err)
	}
	promoted, err := standby.Promote(control.PlacementAgent{}, control.NetworkAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer promoted.Close()

	executor := control.NewMemoryExecutor(baseWorld())
	if err := promoted.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
		t.Fatal(err)
	}

	before := primary.Status().Events
	other := testGoal()
	other.ID, other.Workload.Name = "api-internal", "api"
	_, approveErr := primary.Approve(signedGrant(t, key, "restore-volume"))
	for name, err := range map[string]error{
		"reconcile": primary.Reconcile("web-public", refusingExecutor{t}),
		"submit":    primary.Submit(other),
		"withdraw":  primary.Withdraw("web-public", "", "arc"),
		"observe":   primary.ObserveNodes(nil),
		"cordon":    primary.Cordon("base", "", "arc"),
		"approve":   approveErr,
	} {
		if !errors.Is(err, eventlog.ErrAnchorContended) {
			t.Errorf("%s: want the second server reported, got %v", name, err)
		}
	}
	if got := primary.Status().Events; got != before {
		t.Fatalf("the superseded server recorded %d events", got-before)
	}
	if len(primary.Goals()) != 1 {
		t.Fatal("a refused decision took effect")
	}

	// The promoted server is untouched by any of it.
	if err := promoted.Submit(other); err != nil {
		t.Fatalf("the promoted server was stopped too: %v", err)
	}
}
