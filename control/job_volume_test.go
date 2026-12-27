package control

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// backupJob writes to a volume of its own and reads the one that a database holds.
func backupJob() Goal {
	goal := jobGoal()
	goal.Workload.Volumes = []VolumeRef{
		{Name: "backups", MountPath: "/backups"},
		{Name: "db", MountPath: "/data", ReadOnly: true, Shared: true},
	}
	return goal
}

// besideDatabase is a world in which a database on node b holds its volume.
func besideDatabase() World {
	world := lossWorld()
	world.Volumes = map[string]*Volume{"db": {Name: "db", Node: "b", Owner: "db-0", Generation: 3}}
	world.Allocations = map[string]*Allocation{"db-0": {ID: "db-0", Workload: "db", Node: "b", Image: spreadImage,
		Phase: AllocationRunning, Stateful: true, Volumes: map[string]uint64{"db": 3}}}
	return world
}

func newBackupHarness(t *testing.T, goal Goal, world World) *jobHarness {
	t.Helper()
	h := &jobHarness{lossHarness: newLossHarness(t, goal, world), exits: map[string]int{}, once: map[string]int{}}
	h.advance(90 * time.Second)
	h.goal.AcceptedAt = h.clock
	h.executor.JobExit = func(allocation Allocation) (bool, int) {
		if code, ended := h.once[allocation.ID]; ended {
			delete(h.once, allocation.ID)
			return true, code
		}
		code, ended := h.exits[allocation.ID]
		return ended, code
	}
	return h
}

// why is what an operator is told about a goal that is not met.
func (h *jobHarness) why() string {
	return (LogDiagnoser{}).Diagnose(h.goal.ID, h.engine.Events, h.world()).String()
}

// A backup runs where the data is, while the database goes on, night after night and
// without anybody approving anything.
func TestJobReadsTheVolumeOfARunningService(t *testing.T) {
	h := newBackupHarness(t, backupJob(), besideDatabase())
	h.must(t, h.until(t, "13:05"))
	h.want(t, "during the run", "b/db-0", "b/export-0")
	database := func() {
		t.Helper()
		world := h.world()
		if v := world.Volumes["db"]; v.Owner != "db-0" || v.Generation != 3 ||
			world.Allocations["db-0"].Phase != AllocationRunning {
			t.Fatalf("the database lost its volume: %+v", v)
		}
	}
	database()
	if own := h.world().Volumes["backups"]; own.Owner != "export-0" || own.Node != "b" {
		t.Fatalf("the job holds %+v", own)
	}
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "15:30"))
	database()
	if own := h.world().Volumes["backups"]; h.fleet.starts != 3 || own.Owner != "" || own.Node != "b" {
		t.Fatalf("%d starts, and the volume of the job is %+v", h.fleet.starts, own)
	}
	h.want(t, "between the runs", "b/db-0")
}

// The first copy fails, and the next one gets the volume it had.
func TestRepeatedJobGetsItsVolumeBack(t *testing.T) {
	h := newBackupHarness(t, backupJob(), besideDatabase())
	h.once["export-0"], h.exits["export-0"] = 1, 0
	h.must(t, h.until(t, "13:15"))
	if run := h.latest(); run.Failed != 1 || !run.Done() || h.world().Volumes["backups"].Owner != "" {
		t.Fatalf("run %+v, volume %+v", run, h.world().Volumes["backups"])
	}
}

// A goal that changes its volumes during a run applies to the next one, and the copy
// that had the others can still be taken away.
func TestJobChangesItsVolumesDuringARun(t *testing.T) {
	h := newBackupHarness(t, backupJob(), besideDatabase())
	h.must(t, h.until(t, "13:05"))
	h.goal = h.goal.Clone()
	h.goal.Workload.Volumes = []VolumeRef{{Name: "other", MountPath: "/backups"}}
	h.must(t, h.until(t, "13:08"))
	h.want(t, "after the change", "b/db-0", "b/export-0")
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "14:10"))
	world := h.world()
	if h.fleet.starts != 2 || world.Volumes["backups"].Owner != "" || world.Volumes["other"] == nil {
		t.Fatalf("%d starts, volumes %+v %+v", h.fleet.starts, world.Volumes["backups"], world.Volumes["other"])
	}
}

func TestJobWaitsForTheVolumesItNeeds(t *testing.T) {
	t.Run("one nobody has made yet", func(t *testing.T) {
		h := newBackupHarness(t, backupJob(), lossWorld())
		if h.until(t, "13:05") == nil || !strings.Contains(h.why(), `volume "db", which workload "export" reads, does not exist yet`) {
			t.Fatal(h.why())
		}
		if h.world().Volumes["db"] != nil || h.fleet.starts != 0 {
			t.Fatal("an empty volume was made under the name of the data")
		}
	})
	t.Run("on two nodes", func(t *testing.T) {
		world := besideDatabase()
		world.Volumes["backups"] = &Volume{Name: "backups", Node: "a"}
		h := newBackupHarness(t, backupJob(), world)
		if h.until(t, "13:05") == nil || !strings.Contains(h.why(), `on node "a" and volume "db" on node "b"`) {
			t.Fatal(h.why())
		}
	})
}

// What an agent may not do with a volume that the goal only reads, and the other way round.
func TestKernelKeepsASharedVolumeItsOwners(t *testing.T) {
	world := besideDatabase()
	world.normalize()
	world.Volumes["backups"] = &Volume{Name: "backups", Node: "b"}
	world.Allocations["export-0"] = &Allocation{ID: "export-0", Workload: "export", Node: "b", Phase: AllocationCreated}
	goal := backupJob()
	attach := func(ref VolumeRef) Action {
		return Action{ID: "x", Kind: ActionAttachVolume, Target: "export-0", Workload: "export", Node: "b", Volume: &ref}
	}
	shared, own := goal.Workload.Volumes[1], goal.Workload.Volumes[0]
	taken, given := shared, own
	taken.Shared, given.Shared = false, true
	for name, test := range map[string]struct {
		action Action
		check  func(Goal, World, Action) error
		fine   bool
	}{
		"read it":             {attach(shared), validateAttachVolume, true},
		"hold its own":        {attach(own), validateAttachVolume, true},
		"hold what it reads":  {attach(taken), validateAttachVolume, false},
		"only read its own":   {attach(given), validateAttachVolume, false},
		"make what it reads":  {Action{Kind: ActionCreateVolume, Volume: &shared, Node: "b"}, validateCreateVolume, false},
		"restore over it":     {Action{Kind: ActionRestoreSnapshot, Volume: &shared, Node: "b"}, checkActionScope, false},
		"release it":          {Action{Kind: ActionDetachVolume, Volume: &shared, Node: "b", Target: "export-0", Workload: "export"}, checkActionScope, false},
		"read it by its name": {attach(VolumeRef{Name: "db", MountPath: "/data"}), checkActionScope, true},
		"read anything else":  {attach(VolumeRef{Name: "mail", MountPath: "/data", ReadOnly: true, Shared: true}), checkActionScope, false},
	} {
		// Nobody holds it at the moment, which is when it could be taken.
		world.Volumes["db"].Owner = ""
		if err := test.check(goal, world, test.action); (err == nil) != test.fine {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Reading changes nothing about who has it, and nothing starts without what it reads.
	start := Action{ID: "s", Kind: ActionStartAllocation, Target: "export-0", Workload: "export", Node: "b"}
	due := world.Now().Truncate(time.Hour)
	goal.AcceptedAt = due.Add(-time.Hour)
	world.Allocations["export-0"].Slot, world.Allocations["export-0"].Address = due, "10.0.0.9"
	world.Jobs = map[string]*JobRun{"export": {JobTerms: JobTerms{Slot: due, Completions: 1, Deadline: Duration(time.Hour)}, StartedAt: due}}
	if err := simulateAction(&world, attach(own)); err != nil {
		t.Fatal(err)
	}
	if err := validateStartAllocation(goal, world, start); err == nil || !strings.Contains(err.Error(), `missing volume "db", which it reads`) {
		t.Errorf("started without the data: %v", err)
	}
	if err := simulateAction(&world, attach(shared)); err != nil {
		t.Fatal(err)
	}
	if v := world.Volumes["db"]; v.Owner != "" || v.Generation != 3 {
		t.Errorf("reading made it %+v", v)
	}
	if err := validateStartAllocation(goal, world, start); err != nil {
		t.Errorf("refused with everything in place: %v", err)
	}
	// A node that says it handed the volume over has done something else than it was asked.
	evidence := Evidence{Kind: EvidenceVolumeAttached, Target: "db", Observed: map[string]string{"allocation": "export-0"}}
	if AdmitActionEvidence(attach(shared), evidence) == nil {
		t.Error("a node that did not understand the word shared was believed")
	}
	ObserveVolume(evidence.Observed, shared)
	if err := AdmitActionEvidence(attach(shared), evidence); err != nil {
		t.Error(err)
	}
	if AdmitActionEvidence(attach(taken), evidence) == nil {
		t.Error("a volume that was only mounted counts as held")
	}
}

func TestOnlyACopyOfAJobGoesWithoutApproval(t *testing.T) {
	goal, world := backupJob(), besideDatabase()
	copied := &Allocation{ID: "export-0", Workload: "export", Stateful: true}
	if checkMayDelete(goal, world, copied) == nil {
		t.Fatal("a copy from when it was a service goes without approval")
	}
	if copied.Slot = at("2026-07-01T13:00:00Z"); checkMayDelete(goal, world, copied) != nil {
		t.Fatal("a copy of a job needs an approval to end")
	}
}

func TestJobVolumeValidation(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*Goal)
		want   string
	}{
		"both kinds":        {func(*Goal) {}, ""},
		"shared to write":   {func(g *Goal) { g.Workload.Volumes[1].ReadOnly = false }, "only its owner writes it"},
		"shared by service": {func(g *Goal) { g.Workload.Schedule, g.Workload.Port = nil, 8080 }, "only for a workload with a schedule"},
		"two copies":        {func(g *Goal) { g.Workload.Replicas, g.Workload.Schedule.Completions = 2, 2 }, "several replicas cannot have"},
	} {
		scenario := Scenario{Goal: backupJob(), World: lossWorld()}
		test.change(&scenario.Goal)
		err := scenario.NormalizeAndValidate()
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadingAVolumeClaimsNothing(t *testing.T) {
	database, backup := recoveryGoal(1, 0), backupJob()
	database.ID, database.Workload.Name = "db", "db"
	database.Workload.Volumes = []VolumeRef{{Name: "db", MountPath: "/data"}}
	backup.ID = "backup"
	copied := backup.Clone()
	copied.ID, copied.Workload.Name, copied.Workload.Volumes = "copy", "copy", slices.Clone(backup.Workload.Volumes[1:])
	for _, pair := range [][2]Goal{{backup, database}, {database, backup}, {copied, backup}} {
		if err := CheckOwnership(pair[0], pair[1:]); err != nil {
			t.Error(err)
		}
	}
	copied.Workload.Volumes = backup.Workload.Volumes
	if CheckOwnership(copied, []Goal{backup}) == nil {
		t.Error("two goals own one volume")
	}
}

// A copy that was prepared and not started is only finished if it has what the goal wants.
func TestPreparedCopyIsComparedByWhatItReads(t *testing.T) {
	goal := backupJob()
	copied := &Allocation{ID: "export-0", Workload: "export", Image: goal.Workload.Image,
		Resources: goal.Workload.Resources, Phase: AllocationCreated, Slot: at("2026-07-01T13:00:00Z")}
	copied.mounted(volumeKey("db"), volumeMount(goal.Workload.Volumes[1]))
	if !copied.runs(goal.Workload) {
		t.Fatal("a copy that lacks one of its volumes cannot be finished")
	}
	copied.Volumes = map[string]uint64{"db": 4}
	if copied.runs(goal.Workload) {
		t.Fatal("a copy holds what the goal only wants to read")
	}
	copied.Volumes = nil
	goal.Workload.Volumes = goal.Workload.Volumes[:1]
	if copied.runs(goal.Workload) {
		t.Fatal("a copy keeps reading what the goal no longer names")
	}
}

func TestJobKnowsWhenItLastSucceeded(t *testing.T) {
	h := newBackupHarness(t, backupJob(), besideDatabase())
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "13:30"))
	first := h.latest().Completed
	if first.IsZero() || !first.Equal(h.latest().LastExit) {
		t.Fatalf("recorded %+v", h.latest())
	}
	h.exits["export-0"] = 1
	if h.until(t, "14:30") == nil {
		t.Fatal("a failed run went unnoticed")
	}
	if run := h.latest(); run.Done() || !run.Completed.Equal(first) {
		t.Fatalf("recorded %+v, and it last succeeded at %s", run, first)
	}
}

// How data is restored: the app gives way to a job that has its volume, and comes back to
// what that wrote. Only stopping the app takes an approval.
func TestServiceGivesItsVolumeToAJobAndBack(t *testing.T) {
	service := recoveryGoal(1, 0)
	service.Workload.Name, service.Workload.Stateful = "export", true
	service.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}
	h := newBackupHarness(t, service, lossWorld())
	h.must(t, h.until(t, "12:10"))
	home := h.world().Volumes["data"].Node

	restore := jobGoal()
	restore.Workload.Volumes, restore.AcceptedAt = service.Workload.Volumes, h.clock
	h.goal = restore
	if h.until(t, "12:20") == nil || h.world().Allocations["export-0"].Phase != AllocationRunning {
		t.Fatalf("the app was stopped without an approval\n%s", h.describe())
	}
	h.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: "restore", Observed: map[string]string{
		"goal": h.goal.ID, "scope": "destroy-stateful", "expires_at": h.clock.Add(time.Hour).Format(time.RFC3339Nano)}})
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "12:50"))
	h.want(t, "before the restore")
	h.must(t, h.until(t, "13:10"))
	if run := h.latest(); !run.Done() || h.world().Volumes["data"].Owner != "" {
		t.Fatalf("run %+v, volume %+v", run, h.world().Volumes["data"])
	}
	h.goal = service
	h.must(t, h.until(t, "13:30"))
	h.want(t, "after the restore", home+"/export-0")
	if data := h.world().Volumes["data"]; data.Owner != "export-0" || data.Node != home {
		t.Fatalf("the app came back to %+v", data)
	}
}
