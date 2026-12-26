package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

const (
	repository = "registry.example/web@sha256:"
	newerImage = repository + "1111111111111111111111111111111111111111111111111111111111111111"
	otherImage = repository + "2222222222222222222222222222222222222222222222222222222222222222"
)

// registry answers what an image registry has.
type registry struct {
	has   map[string]string // workload to image
	tag   string
	err   error
	asked []string
}

func (r *registry) LookupImage(node string, goal control.Goal) (control.ResolvedImage, error) {
	r.asked = append(r.asked, node+":"+goal.ID)
	if r.err != nil {
		return control.ResolvedImage{}, r.err
	}
	_, digest, _ := strings.Cut(r.has[goal.Workload.Name], "@")
	return control.ResolvedImage{Digest: digest, Tag: r.tag}, nil
}

func following() control.Goal {
	goal := testGoal()
	goal.Update = &control.ImageUpdate{Tag: "latest", Trial: control.Duration(time.Minute)}
	return goal
}

// updates does what the server does on a tick for the one goal there is, and returns what
// that changed.
func (r *gitRig) updates(from *registry) string {
	r.t.Helper()
	outcomes := make(map[string]error)
	var did []string
	note := func(change *ImageChange, err error) {
		if err != nil {
			r.t.Fatal(err)
		}
		if change != nil {
			did = append(did, change.Kind)
		}
	}
	for _, goal := range r.Goals() {
		outcomes[goal.ID] = r.Reconcile(goal.ID, executorOver{r.executor}, r.prober())
		note(r.JudgeImage(goal.ID, outcomes[goal.ID]))
	}
	_, change, err := r.FollowImage(outcomes, from, time.Nanosecond)
	note(change, err)
	return strings.Join(did, " ")
}

// passes is a tick that comes two minutes after the last one.
func (r *gitRig) passes(from *registry, want string) {
	r.t.Helper()
	r.ahead += 2 * time.Minute
	r.clock = func() time.Time { return time.Now().Add(r.ahead) }
	for _, state := range r.images {
		state.next = time.Time{}
	}
	if got := r.updates(from); got != want {
		r.t.Fatalf("did %q, want %q", got, want)
	}
}

// rollsOut goes on until one copy is left, which takes a new image a few ticks: it starts
// beside the old one, takes over, and moves into its place.
func (r *gitRig) rollsOut(from *registry) {
	r.t.Helper()
	for range 5 {
		r.passes(from, "")
		if goal, held := r.Goals()[0], r.World().Allocations["web-0"]; len(r.World().Allocations) == 1 &&
			held != nil && held.Image == goal.RunsImage() {
			return
		}
	}
	r.t.Fatalf("copies: %v", r.copies())
}

func (r *gitRig) runs(image string) {
	r.t.Helper()
	if copies := r.World().Allocations; len(copies) != 1 || copies["web-0"] == nil && copies["web-1"] == nil {
		r.t.Fatalf("copies: %v", r.copies())
	}
	for id, held := range r.World().Allocations {
		if held.Image != image {
			r.t.Fatalf("%s runs %s, want %s", id, held.Image, image)
		}
	}
	if got := drivenImage(r.Server); got != image {
		r.t.Fatalf("driving %s, want %s", got, image)
	}
}

func TestNewImageIsTriedAndKept(t *testing.T) {
	r := newGitRig(t)
	from := &registry{has: map[string]string{"web": testImage}, tag: "latest"}
	r.commit(following())
	r.passes(from, "")
	r.runs(testImage)

	from.has["web"] = newerImage
	r.passes(from, ImageUpdated)
	// The repository is read again with every commit. Its document still names the image
	// that it was written with, and that must not take the update back.
	r.commit(following())
	r.rollsOut(from)
	r.runs(newerImage)
	r.ahead += 2 * time.Minute
	if change, err := r.JudgeImage("web-public", &control.GoalChanged{}); change != nil || err != nil {
		t.Fatalf("a changed goal was held against its image: %v, %v", change, err)
	}
	if !r.ImageStates()["web-public"].Trying || r.ImageStates()["web-public"].Undone {
		t.Fatalf("on trial: %+v", r.ImageStates())
	}
	r.restart()
	r.commit(following())
	r.passes(from, "")
	if !r.Goals()[0].OnTrial() {
		t.Fatal("the trial ended with a restart")
	}
	r.passes(from, ImageKept)
	recorded := countEvents(r.Server, control.EventGoalSubmitted)
	r.commit(following())
	r.passes(from, "")
	r.runs(newerImage)
	if got := countEvents(r.Server, control.EventGoalSubmitted); got != recorded {
		t.Fatalf("a commit that changes nothing was recorded as %d goals", got-recorded)
	}
	if got := r.ImageStates()["web-public"]; got.Trying || got.Undone || got.Checked.IsZero() {
		t.Fatalf("afterwards: %+v", got)
	}

	// Every step is in history with its reason.
	var steps []string
	for _, event := range r.Events() {
		if event.Actor == SourceUpdater {
			steps = append(steps, event.Kind)
			if event.Message == "" || event.Goal == nil {
				t.Errorf("recorded %+v", event)
			}
		}
	}
	if strings.Join(steps, " ") != ImageUpdated+" "+ImageKept {
		t.Fatalf("recorded %q", steps)
	}
	// Another image in the document wins over the registry's until that has something new.
	written := following()
	written.Workload.Image = otherImage
	r.commit(written)
	r.pass()
	r.runs(otherImage)
}

func TestBadImageIsUndone(t *testing.T) {
	r := newGitRig(t)
	from := &registry{has: map[string]string{"web": testImage}, tag: "latest"}
	r.commit(following())
	r.passes(from, "")
	r.broken[newerImage] = true
	from.has["web"] = newerImage
	r.passes(from, ImageUpdated)
	r.passes(from, "")
	if copies := r.World().Allocations; copies["web-0"] == nil || copies["web-0"].Image != testImage {
		t.Fatalf("the old copy went before the new one served: %s", r.copies())
	}
	r.passes(from, ImageUndone)
	last := r.lastOf(control.EventGoalSubmitted)
	if last.Kind != ImageUndone || !strings.Contains(last.Message, "went back to "+testImage) || !strings.Contains(last.Message, "copies ready") {
		t.Fatalf("recorded %+v", last)
	}
	for range 4 {
		r.passes(from, "")
	}
	r.runs(testImage)
	// Neither a restart nor the repository brings it back.
	r.restart()
	r.commit(following())
	r.passes(from, "")
	r.runs(testImage)
	if got := r.ImageStates()["web-public"]; !got.Undone || got.Trying {
		t.Fatalf("afterwards: %+v", got)
	}
	// The next one does repair it.
	from.has["web"] = otherImage
	r.passes(from, ImageUpdated)
	r.rollsOut(from)
	r.passes(from, ImageKept)
	r.runs(otherImage)
	if r.ImageStates()["web-public"].Undone {
		t.Fatal("still reported as undone")
	}
}

func TestWhenNoImageIsTried(t *testing.T) {
	t.Run("the goal is not met", func(t *testing.T) {
		r := newGitRig(t)
		from := &registry{has: map[string]string{"web": testImage}, tag: "latest"}
		two := following()
		two.Workload.Replicas = 2
		r.commit(two)
		r.passes(from, "")
		from.has["web"] = newerImage
		outcomes := map[string]error{"web-public": errors.New("something is missing")}
		id, change, err := r.FollowImage(outcomes, from, time.Hour)
		if id != "web-public" || change != nil || err != nil {
			t.Fatalf("got %q, %v and %v", id, change, err)
		}
		// It is looked at again before the hour is over, and at once if nothing serves.
		if wait := time.Until(r.images["web-public"].next); wait > time.Minute {
			t.Fatalf("waits %s", wait)
		}
		if _, change, err = r.FollowImage(nil, from, time.Hour); change != nil || err != nil {
			t.Fatalf("asked before its time: %v and %v", change, err)
		}
		r.broken[testImage] = true
		r.passes(from, ImageUpdated)
	})
	t.Run("no room beside the copy", func(t *testing.T) {
		r := newGitRig(t)
		from := &registry{has: map[string]string{"web": testImage}, tag: "latest"}
		big := following()
		big.Workload.Resources.MemoryMB = 5000
		r.commit(big)
		r.passes(from, "")
		seen := r.ImageStates()["web-public"].Checked
		from.has["web"] = newerImage
		if _, change, err := r.FollowImage(r.pass(), from, time.Hour); change != nil || err == nil || !strings.Contains(err.Error(), "no room") {
			t.Fatalf("got %v and %v", change, err)
		}
		if got := r.ImageStates()["web-public"].Checked; !got.Equal(seen) {
			t.Fatal("nothing shows that the update waits")
		}
		r.runs(testImage)
		r.broken[testImage] = true
		r.passes(from, ImageUpdated)
	})
	t.Run("the goal is leaving", func(t *testing.T) {
		r := newGitRig(t)
		from := &registry{has: map[string]string{"web": newerImage}, tag: "latest"}
		r.commit(following(), api())
		r.pass()
		r.commit(api())
		if id, _, _ := r.FollowImage(map[string]error{"web-public": nil}, from, time.Hour); id != "" || len(from.asked) != 0 {
			t.Fatalf("asked %v", from.asked)
		}
		if len(r.ImageStates()) != 0 {
			t.Fatalf("reports %v", r.ImageStates())
		}
	})
	t.Run("somebody was faster", func(t *testing.T) {
		r := newGitRig(t)
		r.commit(following())
		r.pass()
		before := r.Goals()[0]
		by := following()
		by.Workload.Resources.MemoryMB = 256
		r.commit(by)
		next, err := before.Updating(control.ResolvedImage{Digest: strings.TrimPrefix(newerImage, "registry.example/web@"), Tag: "latest"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if change, err := r.changeImage(before, *next, &ImageChange{GoalID: "web-public", Kind: ImageUpdated}); change != nil || err != nil {
			t.Fatalf("got %v and %v", change, err)
		}
		if got := r.Goals()[0]; !got.Equal(by) {
			t.Fatalf("drives %+v", got)
		}
	})
	t.Run("the registry does not answer", func(t *testing.T) {
		r := newGitRig(t)
		from := &registry{err: errors.New("no such host")}
		r.commit(following())
		outcomes := r.pass()
		r.followedGoal("web-public")
		seen := time.Now().Add(-time.Hour)
		r.images["web-public"].checked = seen
		if id, change, err := r.FollowImage(outcomes, from, time.Hour); id != "web-public" || change != nil || err == nil {
			t.Fatalf("got %q, %v and %v", id, change, err)
		}
		if got := r.ImageStates()["web-public"].Checked; !got.Equal(seen) {
			t.Fatalf("checked %s", got)
		}
		if id, _, _ := r.FollowImage(outcomes, from, time.Hour); id != "" || len(from.asked) != 1 {
			t.Fatalf("asked %v", from.asked)
		}
	})
}

// One registry is asked at a time, and each goal has its turn.
func TestGoalsTakeTurnsAtTheRegistry(t *testing.T) {
	r := newGitRig(t)
	from := &registry{has: map[string]string{"web": testImage, "api": testImage}, tag: "latest"}
	second := api()
	second.Update = &control.ImageUpdate{Tag: "latest"}
	r.commit(following(), second)
	outcomes := r.pass()
	for range 6 {
		if _, _, err := r.FollowImage(outcomes, from, time.Nanosecond); err != nil {
			t.Fatal(err)
		}
	}
	if got := fmt.Sprint(from.asked); strings.Count(got, "api") != 3 || strings.Count(got, "web-public") != 3 {
		t.Fatalf("asked %s", got)
	}
}

func TestWhatFollowingRefuses(t *testing.T) {
	r := newGitRig(t)
	carried := following()
	carried.Updated = &control.UpdateState{Pinned: testImage}
	if err := r.Submit(carried); err == nil || !strings.Contains(err.Error(), "kept by the server") {
		t.Fatalf("got %v", err)
	}
	r.policy.RequireSignedImages = true
	if err := r.Submit(following()); err == nil || !strings.Contains(err.Error(), "signed") {
		t.Fatalf("got %v", err)
	}
}

// An operator's goal and one from the scenario file are followed as well, and the file is
// not taken for a changed one because the server has another image by now.
func TestFileStandsAfterAnUpdate(t *testing.T) {
	r := newGitRig(t)
	from := &registry{has: map[string]string{"web": newerImage}, tag: "latest"}
	if applied, err := r.SubmitFile(following()); !applied || err != nil {
		t.Fatalf("got %v and %v", applied, err)
	}
	r.passes(from, ImageUpdated)
	changed := following()
	changed.Workload.Resources.MemoryMB = 256
	for _, file := range []control.Goal{following(), changed} {
		if _, err := r.SubmitFile(file); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			r.restart()
			if applied, err := r.SubmitFile(file); applied || err != nil {
				t.Fatalf("got %v and %v", applied, err)
			}
		}
	}
	if got := drivenImage(r.Server); got != newerImage {
		t.Fatalf("driving %s", got)
	}
}

// inContainers turns a goal into the long form, with a step before it and a helper beside it.
func inContainers(goal control.Goal) control.Goal {
	w, uid := goal.Workload, 1000
	user := &control.ContainerUser{UID: &uid, GID: &uid}
	one := func(name string) control.WorkloadContainer {
		return control.WorkloadContainer{Name: name, Image: w.Image, User: user, Requests: control.Resources{CPUMillis: 50, MemoryMB: 32}}
	}
	first := one("main")
	first.Ports = []control.ContainerPort{{Name: "http", Port: w.Port}}
	goal.Workload.Image, goal.Workload.Port, goal.Workload.Resources = "", 0, control.Resources{}
	goal.Workload.Containers = []control.WorkloadContainer{first, one("helper")}
	return goal
}

func imagesOf(goal control.Goal) string {
	images := map[string]bool{}
	for _, container := range goal.Workload.Containers {
		images[container.Image] = true
	}
	for _, step := range goal.Workload.Init {
		images[step.Image] = true
	}
	return fmt.Sprint(len(images), " ", goal.RunsImage())
}

// A workload with containers follows a registry like any other, with all of them at once.
func TestContainersFollowARegistryTogether(t *testing.T) {
	r := newGitRig(t)
	from := &registry{has: map[string]string{"web": newerImage}, tag: "latest"}
	r.commit(inContainers(following()))
	r.pass()
	r.passes(from, ImageUpdated)
	r.commit(inContainers(following()))
	r.rollsOut(from)
	if got := imagesOf(r.Goals()[0]); got != "1 "+newerImage {
		t.Fatalf("driving %s", got)
	}
	r.passes(from, ImageKept)
	r.broken[otherImage] = true
	from.has["web"] = otherImage
	r.passes(from, ImageUpdated)
	r.passes(from, "")
	r.passes(from, ImageUndone)
	r.restart()
	r.commit(inContainers(following()))
	if got := imagesOf(r.Goals()[0]); got != "1 "+newerImage {
		t.Fatalf("after going back it drives %s", got)
	}
	r.passes(from, "")
	r.runs(newerImage)
}

// An image that may change the data has no trial, and stays even if it does not serve.
func TestImageWithDataHasNoWayBack(t *testing.T) {
	r := newGitRig(t)
	r.grants = &control.WorkloadPolicy{Grants: []control.WorkloadGrant{{Goal: "web-public", Workload: "web", ReplaceStateful: true}}}
	r.restart()
	keeps := func() control.Goal {
		goal := inContainers(following())
		goal.Update = &control.ImageUpdate{Tag: "latest", WithData: true}
		goal.Workload.Stateful = true
		goal.Workload.Volumes = []control.VolumeRef{{Name: "web-data"}}
		goal.Workload.Containers[0].Mounts = []control.ContainerMount{{Volume: "web-data", Path: "/data"}}
		return goal
	}
	from := &registry{has: map[string]string{"web": testImage}, tag: "latest"}
	r.commit(keeps())
	for range 3 {
		r.passes(from, "")
	}
	r.broken[newerImage] = true
	from.has["web"] = newerImage
	r.passes(from, ImageUpdated)
	if last := r.lastOf(control.EventGoalSubmitted); !strings.Contains(last.Message, "for good because it may change the data") {
		t.Fatalf("recorded %q", last.Message)
	}
	for range 5 {
		r.passes(from, "")
	}
	if goal := r.Goals()[0]; goal.OnTrial() || goal.RunsImage() != newerImage {
		t.Fatalf("it went back to the old image over the new data: %+v", goal.Updated)
	}
	r.commit(keeps())
	from.has["web"] = otherImage
	r.passes(from, ImageUpdated)
	for range 3 {
		r.passes(from, "")
	}
	if held := r.World().Allocations["web-0"]; held == nil || held.Image != otherImage {
		t.Fatalf("a newer image did not repair it: %s", r.copies())
	}
}
