package control

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func followed(replicas int, update ImageUpdate) Goal {
	goal := routeGoal(replicas)
	goal.Update = &update
	return goal
}

// found is what a registry has when a tag points at one of the test versions.
func found(tag, image string) ResolvedImage {
	_, digest, _ := strings.Cut(image, "@")
	return ResolvedImage{Digest: digest, Tag: tag}
}

func (v *visited) offer(t *testing.T, tag, image string) bool {
	t.Helper()
	next, err := v.goal.Updating(found(tag, image), v.clock)
	if err != nil {
		t.Fatal(err)
	}
	if next != nil {
		v.goal = *next
	}
	return next != nil
}

// judged drives the goal as the server does, until its trial is over or time is up, and
// says how long that took.
func (v *visited) judged(t *testing.T, long time.Duration) (Verdict, string, time.Duration) {
	t.Helper()
	var trial Trial
	start := v.clock
	for v.clock.Before(start.Add(long)) {
		outcome := v.pass(t, 20*time.Second)
		verdict, why := trial.Judge(v.goal, v.engine.observedWorld(), outcome)
		switch verdict {
		case TrialPassed:
			v.goal = v.goal.Kept()
			return verdict, why, v.clock.Sub(start)
		case TrialFailed:
			v.goal = v.goal.Undone(v.clock)
			return verdict, why, v.clock.Sub(start)
		}
	}
	return TrialGoesOn, "", v.clock.Sub(start)
}

func (v *visited) wantImage(t *testing.T, image string) {
	t.Helper()
	held := v.world().Allocations
	if len(held) != v.goal.Workload.Replicas {
		t.Fatalf("%d copies, want %d", len(held), v.goal.Workload.Replicas)
	}
	for id, allocation := range held {
		if allocation.Image != image {
			t.Errorf("%s runs %s, want %s", id, allocation.Image, image)
		}
	}
}

func TestImageUpdateRules(t *testing.T) {
	for _, test := range []struct {
		update ImageUpdate
		wrong  string
	}{
		{ImageUpdate{Tag: "latest"}, ""},
		{ImageUpdate{Tag: "main", Trial: Duration(time.Minute)}, ""},
		{ImageUpdate{Versions: "*"}, ""},
		{ImageUpdate{Versions: "0"}, ""},
		{ImageUpdate{Versions: "12.0", Trial: Duration(24 * time.Hour)}, ""},
		{ImageUpdate{}, "either a tag or versions"},
		{ImageUpdate{Tag: "latest", Versions: "1"}, "either a tag or versions"},
		{ImageUpdate{Tag: "../x"}, "no image tag"},
		{ImageUpdate{Tag: "a b"}, "no image tag"},
		{ImageUpdate{Tag: strings.Repeat("a", 129)}, "no image tag"},
		{ImageUpdate{Versions: "v1"}, "versions must be"},
		{ImageUpdate{Versions: "1."}, "versions must be"},
		{ImageUpdate{Versions: "1.2.3"}, "versions must be"},
		{ImageUpdate{Versions: "01"}, "versions must be"},
		{ImageUpdate{Tag: "latest", Trial: Duration(time.Second)}, "trial"},
		{ImageUpdate{Tag: "latest", Trial: Duration(25 * time.Hour)}, "trial"},
		{ImageUpdate{Tag: "latest", Trial: Duration(-time.Hour)}, "trial"},
	} {
		scenario := Scenario{Goal: followed(1, test.update), World: lossWorld()}
		err := scenario.NormalizeAndValidate()
		if (err == nil) != (test.wrong == "") || err != nil && !strings.Contains(err.Error(), test.wrong) {
			t.Errorf("%+v: %v, want %q", test.update, err, test.wrong)
		}
	}
}

// Going back has to bring back what was before, and something has to show whether the
// new image works.
func TestWhatCannotUpdateItself(t *testing.T) {
	for want, change := range map[string]func(*Goal){
		"durable data": func(g *Goal) { g.Workload.Stateful = true },
		"a way back":   func(g *Goal) { g.Update.WithData = true },
		"has no trial": func(g *Goal) {
			g.Workload.Stateful, g.Update.WithData, g.Update.Trial = true, true, Duration(time.Hour)
		},
		"several images": func(g *Goal) {
			g.Workload.Containers = []WorkloadContainer{{Name: "a", Image: g.Workload.Image}, {Name: "b", Image: "registry.example/other@sha256:" + strings.Repeat("9", 64)}}
		},
		"an attested": func(g *Goal) {
			g.Workload.Containers = []WorkloadContainer{{Name: "a", Image: g.Workload.Image, Attestation: &SignedAttestation{}}}
		},
		"written": func(g *Goal) { g.Workload.Engine = "postgres" },
		"next run": func(g *Goal) {
			g.Route = nil
			g.Workload.Schedule = &Schedule{Cron: "0 * * * *", Deadline: Duration(time.Minute)}
		},
		"attested":    func(g *Goal) { g.Workload.Attestation = &SignedAttestation{} },
		"its task":    func(g *Goal) { g.Workload.Runtime = agentRuntime() },
		"by the serv": func(g *Goal) { g.Updated, g.Update = &UpdateState{Pinned: g.Workload.Image}, nil },
	} {
		goal := followed(1, ImageUpdate{Tag: "latest"})
		change(&goal)
		if err := validateUpdate(goal); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error about %q, got %v", want, err)
		}
	}
}

func TestChoosingAVersion(t *testing.T) {
	tags := []string{"latest", "sha-91ab", "v1.4.2", "1.4.10", "v1.4.9", "v1.10.0", "v2.0.0-rc.1", "v2.0.1",
		"v3", "v02.9.9", "10.0", "1.10.0", "v0.0.7", "v99999999999.0.0"}
	for _, test := range []struct {
		update ImageUpdate
		want   string
	}{
		{ImageUpdate{Tag: "latest"}, "latest"},
		{ImageUpdate{Tag: "gone"}, ""},
		{ImageUpdate{Versions: "*"}, "v2.0.1"},
		{ImageUpdate{Versions: "1"}, "v1.10.0"},
		{ImageUpdate{Versions: "1.4"}, "1.4.10"},
		{ImageUpdate{Versions: "1.1"}, ""},
		{ImageUpdate{Versions: "0"}, "v0.0.7"},
		{ImageUpdate{Versions: "4"}, ""},
	} {
		got, ok := test.update.Choose(tags)
		if got != test.want || ok != (test.want != "") {
			t.Errorf("%+v chose %q (%v), want %q", test.update, got, ok, test.want)
		}
	}
}

func TestImageRepository(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for image, want := range map[string]string{
		"ghcr.io/a/b" + digest:              "ghcr.io/a/b",
		"ghcr.io/a/b:v1" + digest:           "ghcr.io/a/b",
		"registry.test:5000/b" + digest:     "registry.test:5000/b",
		"registry.test:5000/b:1.2" + digest: "registry.test:5000/b",
	} {
		if got := ImageRepository(image); got != want {
			t.Errorf("%s: %s", image, got)
		}
	}
}

// What a node answers is not trusted further than the goal's own rule goes.
func TestUpdatingTakesOnlyWhatTheGoalAsksFor(t *testing.T) {
	now := time.Now()
	goal := followed(1, ImageUpdate{Versions: "1"})
	for name, answer := range map[string]ResolvedImage{
		"another line":   found("v2.0.0", version(1)),
		"no release":     found("latest", version(1)),
		"no digest":      {Digest: "sha256:12", Tag: "v1.0.0"},
		"another source": {Digest: "evil.example/x@sha256:" + strings.Repeat("a", 64), Tag: "v1.0.0"},
	} {
		if next, err := goal.Updating(answer, now); err == nil || next != nil {
			t.Errorf("%s: %+v, %v", name, next, err)
		}
	}
	next, err := goal.Updating(found("v1.2.0", version(1)), now)
	if err != nil || next == nil || next.Workload.Image != version(1) || !next.OnTrial() {
		t.Fatalf("%+v, %v", next, err)
	}
	if goal.Updated != nil || goal.Workload.Image != spreadImage {
		t.Fatal("the goal it was asked about has changed")
	}
	// Nothing else is started meanwhile, and nothing older follows.
	if again, _ := next.Updating(found("v1.3.0", version(2)), now); again != nil {
		t.Fatal("a second image is on trial")
	}
	kept := next.Kept()
	if older, _ := kept.Updating(found("v1.1.0", version(2)), now); older != nil {
		t.Fatal("went back to a lower version")
	}
	if same, _ := kept.Updating(found("v1.2.0", version(1)), now); same != nil {
		t.Fatal("updated to what it runs")
	}
	if moved, _ := kept.Updating(found("v1.2.0", version(2)), now); moved == nil {
		t.Fatal("a release that was published again is not taken")
	}
	// One that is undone counts as never reached.
	higher, _ := kept.Updating(found("v1.9.0", version(3)), now)
	back := higher.Undone(now)
	if back.Workload.Image != version(1) || back.Updated.Version != "v1.2.0" {
		t.Fatalf("went back to %s, %+v", back.Workload.Image, back.Updated)
	}
	if repaired, _ := back.Updating(found("v1.3.0", version(4)), now); repaired == nil {
		t.Fatal("a release below the one that failed is not taken")
	}
}

// The same document is submitted again all the time, and that takes back nothing.
func TestSubmittingAgainKeepsAnUpdate(t *testing.T) {
	now := time.Now()
	document := followed(1, ImageUpdate{Tag: "latest"})
	next, _ := document.Updating(found("latest", version(1)), now)
	if !next.Document().Equal(document) {
		t.Fatal("the document is not what was submitted")
	}
	refused := next.Undone(now)
	refused, _ = func() (Goal, error) { g, err := refused.Updating(found("latest", version(2)), now); return *g, err }()

	same := document.Continues(&refused)
	if !same.Equal(refused) {
		t.Fatalf("got %+v", same)
	}
	changed := document.Clone()
	changed.Workload.Env = []EnvVar{{Name: "NEW", Value: "1"}}
	after := changed.Continues(&refused)
	if after.Workload.Image != version(2) || !after.OnTrial() || len(after.Updated.Refused) != 0 || len(after.Workload.Env) != 1 {
		t.Fatalf("got %+v", after.Updated)
	}
	if len(refused.Updated.Refused) != 1 {
		t.Fatal("the version before it has changed")
	}
	for name, change := range map[string]func(*Goal){
		"another image": func(g *Goal) { g.Workload.Image = version(5) },
		"another tag":   func(g *Goal) { g.Update.Tag = "main" },
		"no update":     func(g *Goal) { g.Update = nil },
		"another name":  func(g *Goal) { g.Workload.Name = "other" },
	} {
		g := document.Clone()
		change(&g)
		if got := g.Continues(&refused); !got.Equal(g) {
			t.Errorf("%s: the document does not win: %+v", name, got)
		}
	}
	if got := document.Continues(nil); !got.Equal(document) {
		t.Error("a new goal is changed")
	}
}

func TestRefusedImageIsTriedOnceMore(t *testing.T) {
	now := time.Now()
	goal := followed(1, ImageUpdate{Tag: "latest"})
	try := func(image string, at time.Time) bool {
		next, err := goal.Updating(found("latest", image), at)
		if err != nil {
			t.Fatal(err)
		}
		if next != nil {
			goal = next.Undone(at)
		}
		return next != nil
	}
	if !try(version(1), now) || goal.Workload.Image != spreadImage || !goal.Updated.Undone {
		t.Fatalf("got %+v", goal.Updated)
	}
	if try(version(1), now.Add(23*time.Hour)) {
		t.Fatal("tried again on the same day")
	}
	if !try(version(2), now.Add(time.Hour)) {
		t.Fatal("another image has to wait")
	}
	if !try(version(1), now.Add(25*time.Hour)) {
		t.Fatal("never tried again")
	}
	if try(version(1), now.Add(1000*time.Hour)) {
		t.Fatal("tried a third time")
	}
	for n := 3; n < 20; n++ {
		try(version(n), now)
	}
	if got := len(goal.Updated.Refused); got != keptRefusals {
		t.Fatalf("remembers %d images", got)
	}
}

func TestGoodImageIsKept(t *testing.T) {
	for _, copies := range []int{1, 3} {
		for where, world := range map[string]World{"no room to spare": oneNode(copies), "three nodes": lossWorld()} {
			t.Run(fmt.Sprintf("%d copies, %s", copies, where), func(t *testing.T) {
				v := newVisited(t, followed(copies, ImageUpdate{Tag: "latest"}), world)
				v.slow = true
				v.watched(t)
				if v.offer(t, "latest", spreadImage) {
					t.Fatal("updated to what it runs")
				}
				if !v.offer(t, "latest", version(1)) {
					t.Fatal("nothing happens")
				}
				verdict, why, took := v.judged(t, time.Hour)
				if verdict != TrialPassed || took < 10*time.Minute {
					t.Fatalf("verdict %d after %s: %s\n%s", verdict, took, why, v.describe())
				}
				v.wantImage(t, version(1))
				if v.goal.OnTrial() || v.goal.Updated.Undone {
					t.Fatalf("got %+v", v.goal.Updated)
				}
				if copies > 1 || where == "three nodes" {
					v.unbroken(t, "during the update")
				}
			})
		}
	}
}

// An image that never serves is taken back, and nobody has noticed.
func TestBadImageIsUndone(t *testing.T) {
	for _, copies := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d copies", copies), func(t *testing.T) {
			v := newVisited(t, followed(copies, ImageUpdate{Tag: "latest", Trial: Duration(5 * time.Minute)}), lossWorld())
			v.watched(t)
			v.bad[version(1)] = true
			v.offer(t, "latest", version(1))
			verdict, why, took := v.judged(t, time.Hour)
			if verdict != TrialFailed || took > 6*time.Minute || !strings.Contains(why, "0 of") {
				t.Fatalf("verdict %d after %s: %s", verdict, took, why)
			}
			v.settle(t, "after it was undone")
			v.wantImage(t, spreadImage)
			v.unbroken(t, "all the time")
			if v.offer(t, "latest", version(1)) {
				t.Fatal("the same image is tried again at once")
			}
			if !v.offer(t, "latest", version(2)) {
				t.Fatal("the repaired image is not tried")
			}
			if verdict, why, _ := v.judged(t, time.Hour); verdict != TrialPassed {
				t.Fatalf("verdict %d: %s", verdict, why)
			}
			v.wantImage(t, version(2))
			if len(v.goal.Updated.Refused) != 0 {
				t.Fatalf("still refuses %+v", v.goal.Updated.Refused)
			}
		})
	}
}

// One that serves at first and then dies leaves nothing that serves, because the old copy
// is gone by then. It is not given the whole trial.
func TestImageThatDiesLaterIsUndoneSoon(t *testing.T) {
	v := newVisited(t, followed(1, ImageUpdate{Tag: "latest"}), lossWorld())
	v.watched(t)
	v.offer(t, "latest", version(1))
	if verdict, why, _ := v.judged(t, 3*time.Minute); verdict != TrialGoesOn {
		t.Fatalf("verdict %d: %s", verdict, why)
	}
	v.wantImage(t, version(1))
	v.bad[version(1)] = true
	verdict, why, took := v.judged(t, time.Hour)
	// The harness watches anew, as a server that was restarted would, so what it saw
	// serve before is unknown to it and the whole trial counts.
	if verdict != TrialFailed || took > 11*time.Minute {
		t.Fatalf("verdict %d after %s: %s", verdict, took, why)
	}

	v = newVisited(t, followed(1, ImageUpdate{Tag: "latest"}), lossWorld())
	v.watched(t)
	v.offer(t, "latest", version(1))
	start := v.clock
	var trial Trial
	for v.clock.Before(start.Add(time.Hour)) {
		outcome := v.pass(t, 20*time.Second)
		if verdict, why = trial.Judge(v.goal, v.engine.observedWorld(), outcome); verdict != TrialGoesOn {
			break
		}
		if v.clock.Sub(start) == 3*time.Minute {
			v.bad[version(1)] = true
		}
	}
	if took := v.clock.Sub(start); verdict != TrialFailed || took > 6*time.Minute || !strings.Contains(why, "stopped") {
		t.Fatalf("verdict %d after %s: %s", verdict, took, why)
	}
}

// One that serves for a moment, ends, and is started again and again never gets a request.
func TestImageThatSoonEndsNeverTakesOver(t *testing.T) {
	v := newVisited(t, followed(1, ImageUpdate{Tag: "latest"}), lossWorld())
	v.watched(t)
	first := v.world().Allocations["web-0"].Address
	v.offer(t, "latest", version(1))
	var trial Trial
	verdict, why, served := TrialGoesOn, "", 0
	start := v.clock
	for step := 0; verdict == TrialGoesOn && v.clock.Before(start.Add(time.Hour)); step++ {
		v.bad[version(1)] = step%4 == 3
		outcome := v.pass(t, 20*time.Second)
		world := v.engine.observedWorld()
		if beside := world.Allocations["web-1"]; beside != nil && beside.ReadyAt(v.clock) {
			served++
			var pacing Pacing
			if !errors.As(outcome, &pacing) || pacing.Chosen || !strings.Contains(pacing.Reason, "image on trial") {
				t.Fatalf("after %s, the reason to wait is %v", v.clock.Sub(start), outcome)
			}
		}
		for at, snapshot := range v.given {
			if len(snapshot.Endpoints) != 1 || snapshot.Endpoints[0].Address != first {
				t.Fatalf("after %s, requests through %s go to %+v", v.clock.Sub(start), at, snapshot.Endpoints)
			}
		}
		verdict, why = trial.Judge(v.goal, world, outcome)
	}
	if took := v.clock.Sub(start); verdict != TrialFailed || took > 12*time.Minute || served < 10 {
		t.Fatalf("verdict %d after %s, having served %d times: %s", verdict, took, served, why)
	}
	v.goal = v.goal.Undone(v.clock)
	v.settle(t, "after it was undone")
	v.wantImage(t, spreadImage)
	v.unbroken(t, "all the time")
}

// An image on trial takes over once it has served for a minute, or for half of a short
// trial. Nobody waits for that on a node that is being emptied.
func TestWhenAnImageOnTrialTakesOver(t *testing.T) {
	for trial, want := range map[time.Duration]time.Duration{
		time.Minute: 30 * time.Second, time.Hour: time.Minute,
	} {
		v := newVisited(t, followed(1, ImageUpdate{Tag: "latest", Trial: Duration(trial)}), oneNode(3))
		v.watched(t)
		v.engine.Agents = []Agent{PlacementAgent{}}
		v.offer(t, "latest", version(1))
		_ = v.run(t)
		world := v.engine.observedWorld()
		if at, yet := takesOver(v.goal, world); !yet || at.Sub(world.Allocations["web-1"].ReadySince) != want {
			t.Fatalf("trial of %s: %v, at %s", trial, yet, at)
		}
		if _, yet := takesOver(v.goal.Kept(), world); yet {
			t.Fatal("an image that is not on trial waits")
		}
		world.Nodes[world.Allocations["web-0"].Node].Cordoned = true
		if at, yet := takesOver(v.goal, world); yet {
			t.Fatalf("waits until %s on a cordoned node", at)
		}
	}
}

// A copy that comes and goes never serves for the whole trial, whenever one looks.
func TestFlappingImageIsUndone(t *testing.T) {
	for offset := range 12 {
		v := newVisited(t, followed(2, ImageUpdate{Tag: "latest"}), lossWorld())
		v.watched(t)
		v.offer(t, "latest", version(1))
		var trial Trial
		verdict, why := TrialGoesOn, ""
		start := v.clock
		for step := offset; verdict == TrialGoesOn && v.clock.Before(start.Add(2*time.Hour)); step++ {
			v.down = ""
			if step%12 > 6 {
				v.down = "web-1"
			}
			outcome := v.pass(t, 20*time.Second)
			verdict, why = trial.Judge(v.goal, v.engine.observedWorld(), outcome)
		}
		if verdict != TrialFailed || v.clock.Sub(start) > 20*time.Minute {
			t.Errorf("offset %d: verdict %d after %s: %s", offset, verdict, v.clock.Sub(start), why)
		}
	}
}

// Nothing served before either. An image that takes long to start is given its time.
func TestSlowStartIsNotAFailure(t *testing.T) {
	v := newVisited(t, followed(1, ImageUpdate{Tag: "latest"}), lossWorld())
	v.offer(t, "latest", version(1))
	v.bad[version(1)] = true
	var trial Trial
	start := v.clock
	for v.clock.Before(start.Add(time.Hour)) {
		v.bad[version(1)] = v.clock.Before(start.Add(5 * time.Minute))
		outcome := v.pass(t, 20*time.Second)
		switch verdict, why := trial.Judge(v.goal, v.engine.observedWorld(), outcome); verdict {
		case TrialFailed:
			t.Fatalf("after %s: %s", v.clock.Sub(start), why)
		case TrialPassed:
			return
		}
	}
	t.Fatal("no verdict")
}

// Nothing is held against an image while its node cannot be asked, nor while a canary
// holds.
func TestTrialIsPatientForAReason(t *testing.T) {
	t.Run("node away", func(t *testing.T) {
		goal := followed(1, ImageUpdate{Tag: "latest", Trial: Duration(2 * time.Minute)})
		goal.Workload.NodeLoss = NodeLossWait
		v := newVisited(t, goal, lossWorld())
		v.watched(t)
		v.offer(t, "latest", version(1))
		if verdict, why, _ := v.judged(t, time.Minute); verdict != TrialGoesOn {
			t.Fatalf("verdict %d: %s", verdict, why)
		}
		v.lose(t, "a")
		if verdict, why, _ := v.judged(t, time.Hour); verdict != TrialGoesOn {
			t.Fatalf("verdict %d: %s", verdict, why)
		}
		v.restore(t, "a")
		if verdict, why, took := v.judged(t, time.Hour); verdict != TrialPassed || took < 2*time.Minute {
			t.Fatalf("verdict %d after %s: %s", verdict, took, why)
		}
	})
	t.Run("canary", func(t *testing.T) {
		v := canaryFleet(t, 4, lossWorld(), 25, 50, 100)
		v.goal.Canary.HoldFor = Duration(30 * time.Minute)
		v.goal.Update = &ImageUpdate{Tag: "latest", Trial: Duration(5 * time.Minute)}
		v.watched(t)
		v.offer(t, "latest", version(1))
		verdict, why, took := v.judged(t, 5*time.Hour)
		if verdict != TrialPassed || took < time.Hour {
			t.Fatalf("verdict %d after %s: %s", verdict, took, why)
		}
		v.wantImage(t, version(1))
		v.unbroken(t, "during the canary")
	})
	t.Run("canary that breaks halfway", func(t *testing.T) {
		v := canaryFleet(t, 4, lossWorld(), 75, 100)
		v.goal.Canary.HoldFor = Duration(30 * time.Minute)
		v.goal.Update = &ImageUpdate{Tag: "latest", Trial: Duration(5 * time.Minute)}
		v.watched(t)
		v.offer(t, "latest", version(1))
		if verdict, why, _ := v.judged(t, 10*time.Minute); verdict != TrialGoesOn {
			t.Fatalf("verdict %d: %s", verdict, why)
		}
		for id, allocation := range v.world().Allocations {
			if allocation.Image == version(1) {
				v.down = id
			}
		}
		if verdict, why, _ := v.judged(t, time.Hour); verdict != TrialFailed {
			t.Fatalf("verdict %d: %s", verdict, why)
		}
		v.down = ""
		if err := v.pass(t, 5*time.Minute); err != nil {
			t.Fatalf("the way back is held: %v", err)
		}
		v.wantImage(t, spreadImage)
	})
	t.Run("canary with a bad image", func(t *testing.T) {
		v := canaryFleet(t, 4, lossWorld(), 25, 50, 100)
		v.goal.Canary.HoldFor = Duration(30 * time.Minute)
		v.goal.Update = &ImageUpdate{Tag: "latest", Trial: Duration(5 * time.Minute)}
		v.watched(t)
		v.bad[version(1)] = true
		v.offer(t, "latest", version(1))
		if verdict, why, _ := v.judged(t, 5*time.Hour); verdict != TrialFailed {
			t.Fatalf("verdict %d: %s", verdict, why)
		}
		if err := v.pass(t, 5*time.Minute); err != nil {
			t.Fatalf("the way back is held: %v", err)
		}
		v.wantImage(t, spreadImage)
		v.unbroken(t, "all the time")
	})
}

// One bad measurement right before the end makes a trial longer and is no failure.
func TestOneBadMomentDoesNotUndoAnImage(t *testing.T) {
	start := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for bad := time.Duration(0); bad < 13*time.Minute; bad += 30 * time.Second {
		goal := followed(1, ImageUpdate{Tag: "latest"})
		updated, err := goal.Updating(ResolvedImage{Digest: strings.TrimPrefix(version(1), ImageRepository(version(1))+"@"), Tag: "latest"}, start)
		if err != nil || updated == nil {
			t.Fatal(err)
		}
		var trial Trial
		verdict, why, passed := TrialGoesOn, "", time.Duration(0)
		for ; verdict == TrialGoesOn; passed += 10 * time.Second {
			world := lossWorld().At(start.Add(passed))
			world.Allocations["web-0"] = &Allocation{ID: "web-0", Workload: "web", Node: "a", Image: version(1),
				Ready: true}
			// The copy is ready at once, and the route follows three minutes later.
			var outcome error
			if passed < 3*time.Minute || passed == 3*time.Minute+bad {
				outcome = errors.New("not met")
			}
			verdict, why = trial.Judge(*updated, world, outcome)
		}
		if verdict != TrialPassed || passed > 24*time.Minute {
			t.Fatalf("a bad moment %s after it was met: verdict %d after %s: %s", bad, verdict, passed, why)
		}
	}
}

// Each step of an update takes a slow machine almost as long as the trial. As long as
// there is another step, that is no failure.
func TestSlowRolloutIsNotAFailure(t *testing.T) {
	start := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	goal := followed(1, ImageUpdate{Tag: "latest", Trial: Duration(time.Minute)})
	before := goal.Workload.Image
	updated, err := goal.Updating(ResolvedImage{Digest: strings.TrimPrefix(version(1), ImageRepository(version(1))+"@"), Tag: "latest"}, start)
	if err != nil || updated == nil {
		t.Fatal(err)
	}
	copyOf := func(id, image string, ready bool) *Allocation {
		return &Allocation{ID: id, Workload: "web", Node: "a", Image: image, Ready: ready}
	}
	unmet := errors.New("not met")
	var trial Trial
	for _, step := range []struct {
		at      time.Duration
		copies  []*Allocation
		outcome error
		want    Verdict
	}{
		{0, []*Allocation{copyOf("web-0", before, true)}, unmet, TrialGoesOn},
		{50 * time.Second, []*Allocation{copyOf("web-0", before, true), copyOf("web-1", version(1), true)}, unmet, TrialGoesOn},
		{105 * time.Second, []*Allocation{copyOf("web-1", version(1), true)}, unmet, TrialGoesOn},
		{160 * time.Second, []*Allocation{copyOf("web-0", version(1), false), copyOf("web-1", version(1), true)}, unmet, TrialGoesOn},
		{164 * time.Second, []*Allocation{copyOf("web-0", version(1), true), copyOf("web-1", version(1), true)}, unmet, TrialGoesOn},
		{200 * time.Second, []*Allocation{copyOf("web-0", version(1), true)}, nil, TrialGoesOn},
		{260 * time.Second, []*Allocation{copyOf("web-0", version(1), true)}, nil, TrialPassed},
	} {
		world := lossWorld().At(start.Add(step.at))
		for _, held := range step.copies {
			world.Allocations[held.ID] = held
		}
		if verdict, why := trial.Judge(*updated, world, step.outcome); verdict != step.want {
			t.Fatalf("after %s: verdict %d, want %d: %s", step.at, verdict, step.want, why)
		}
	}
}
