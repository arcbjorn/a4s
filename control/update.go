package control

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Following an image registry.
//
// A goal names its image by digest, and that stays so: what runs is always one exact
// image, written into history. With "update" a goal hands over the decision which one.
// The server asks a node what the registry has, drives the goal with it, and goes back
// by itself if that does not work out.
//
// It is a decision the goal's author has made, and no agent takes part in it. The new
// image comes from the repository the goal names, the goal it gives is validated like one
// that was submitted, and the kernel authorizes every step toward it.

// ImageUpdate selects the image to follow in the repository of the goal's image. Exactly one
// of `tag` and `versions` is required.
type ImageUpdate struct {
	// Follows this tag to whatever image it refers to, such as `latest`.
	Tag string `json:"tag,omitempty"`
	// Follows the highest release: `*` for all, `1` for 1.x.y, `1.4` for 1.4.x. Only tags of
	// the form `1.4.2` and `v1.4.2` count. a4s never moves to a lower release.
	Versions string `json:"versions,omitempty"`
	// Time that a new image has to make progress, and that it must then serve before a4s
	// accepts it. If it fails, the previous image is restored. From `1m` to `24h`. Default:
	// `10m`.
	Trial Duration `json:"trial,omitempty"`
	// Allows updates of a workload with volumes, and is required for one. There is no trial
	// and no automatic rollback, because an older version may not read data that a newer one
	// has changed.
	WithData bool `json:"with_data,omitempty"`
}

const (
	defaultTrial = 10 * time.Minute
	minTrial     = time.Minute
	maxTrial     = 24 * time.Hour

	// An image that failed is tried once more, much later: the cause may have been the
	// day and not the image. After that only another image is.
	refusedFor   = 24 * time.Hour
	refusedTries = 2
	// keptRefusals bounds what a goal remembers. A registry that offers one bad image
	// after the other must not make it grow.
	keptRefusals = 5
)

// UpdateState records the result of following a registry. The server writes it. A submitted
// goal that contains it is rejected.
type UpdateState struct {
	// Reference of the image that the submitted goal names.
	Pinned string `json:"pinned"`
	// Tag of the current image. Empty if it is the pinned one.
	Version string `json:"version,omitempty"`
	// Previous image, while the current one is on trial.
	Before *ImageVersion `json:"before,omitempty"`
	// Whether the last update failed and the previous image was restored.
	Undone bool `json:"undone,omitempty"`
	// Images that failed their trial, at most the last 5.
	Refused []RefusedImage `json:"refused,omitempty"`
}

// ImageVersion is an image and the tag that it was found under.
type ImageVersion struct {
	// Reference with the digest.
	Image string `json:"image"`
	// Tag that the image was found under, if any.
	Version string `json:"version,omitempty"`
}

// RefusedImage is an image that failed its trial. a4s tries it once more after 24 hours.
type RefusedImage struct {
	ImageVersion
	// Time of the last failure.
	At time.Time `json:"at"`
	// Number of failures.
	Times int `json:"times"`
}

// ResolvedImage is what a node found in a registry.
type ResolvedImage struct {
	Digest string
	Tag    string
}

var (
	tagPattern      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	versionsPattern = regexp.MustCompile(`^(\*|(0|[1-9][0-9]{0,8})(\.(0|[1-9][0-9]{0,8}))?)$`)
	releasePattern  = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
	bareDigest      = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// ImageRepository returns the part of an image reference that says where it is kept.
func ImageRepository(image string) string {
	repository, _, _ := strings.Cut(image, "@")
	// A colon before the last slash belongs to a registry's port.
	if colon := strings.LastIndex(repository, ":"); colon > strings.LastIndex(repository, "/") {
		repository = repository[:colon]
	}
	return repository
}

// Validate checks a rule by itself, which is what a node does with one it is sent.
func (u ImageUpdate) Validate() error {
	switch {
	case (u.Tag == "") == (u.Versions == ""):
		return fmt.Errorf("an update names either a tag or versions")
	case u.Tag != "" && !tagPattern.MatchString(u.Tag):
		return fmt.Errorf("%q is no image tag", u.Tag)
	case u.Versions != "" && !versionsPattern.MatchString(u.Versions):
		return fmt.Errorf(`versions must be "*", "1" for 1.x.y, or "1.4" for 1.4.x, not %q`, u.Versions)
	case u.Trial != 0 && (u.Trial.Duration() < minTrial || u.Trial.Duration() > maxTrial):
		return fmt.Errorf("the trial of an update takes between %s and %s, not %s", minTrial, maxTrial, u.Trial.Duration())
	}
	return nil
}

// TrialTime is how long an image is on trial.
func (u ImageUpdate) TrialTime() time.Duration { return cmp.Or(u.Trial.Duration(), defaultTrial) }

// Choose returns the tag to follow among those a repository has.
func (u ImageUpdate) Choose(tags []string) (string, bool) {
	best, found := "", false
	for _, tag := range tags {
		if !u.covers(tag) {
			continue
		}
		// Of v1.4.2 and 1.4.2, which are one release, always the same is taken.
		if order := compareReleases(tag, best); !found || order > 0 || order == 0 && tag > best {
			best, found = tag, true
		}
	}
	return best, found
}

// covers reports whether a tag is one that this rule may lead to.
func (u ImageUpdate) covers(tag string) bool {
	if u.Tag != "" {
		return tag == u.Tag
	}
	if !releasePattern.MatchString(tag) {
		return false
	}
	return u.Versions == "*" || strings.HasPrefix(strings.TrimPrefix(tag, "v"), u.Versions+".")
}

// release splits the tag of a release into its numbers. Anything else has none.
func release(tag string) (numbers [3]int) {
	for i, part := range releasePattern.FindStringSubmatch(tag) {
		if i > 0 {
			numbers[i-1], _ = strconv.Atoi(part)
		}
	}
	return numbers
}

func compareReleases(a, b string) int {
	left, right := release(a), release(b)
	return slices.Compare(left[:], right[:])
}

// validateUpdate refuses to follow a registry where going back would not bring back what
// was before, or where nothing says whether the new image works.
func validateUpdate(goal Goal) error {
	if goal.Update == nil {
		if goal.Updated != nil {
			return fmt.Errorf("updated is kept by the server, and only for a goal with an update")
		}
		return nil
	}
	if err := goal.Update.Validate(); err != nil {
		return err
	}
	w := goal.Workload
	switch {
	case w.HasDurableData() && !goal.Update.WithData:
		return fmt.Errorf("a workload with durable data cannot update itself: " +
			"an older version may not read what a newer one has written; with_data accepts that there is no way back")
	case !w.HasDurableData() && goal.Update.WithData:
		return fmt.Errorf("with_data is for a workload that keeps data, and this one has a way back")
	case goal.Update.WithData && goal.Update.Trial != 0:
		return fmt.Errorf("an update with_data has no trial: nothing could be undone after it")
	case w.Schedule != nil:
		return fmt.Errorf("a scheduled workload cannot update itself: nothing shows whether a new image works until its next run")
	case w.Runtime != nil:
		return fmt.Errorf("an agent workload cannot update itself: it would be taken from its task")
	case w.Grouped() && len(w.images()) != 1:
		return fmt.Errorf("a workload with several images cannot update itself: nobody could tell which of them failed")
	case slices.ContainsFunc(w.attestedImages(), func(image attestedImage) bool { return image.attestation != nil }):
		return fmt.Errorf("an attested image cannot update itself: the attestation names one digest")
	}
	return nil
}

// RunsImage is the image a goal runs, in the short form and in the long one.
func (g Goal) RunsImage() string { return g.Effective().Workload.Image }

// running returns the goal with another image, in every container and init step of the long
// form. Those of a goal that follows a registry all have the same one.
func (g Goal) running(image string) Goal {
	if !g.Workload.Grouped() {
		g.Workload.Image = image
		return g
	}
	group := g.Workload.clone()
	for i := range group.Containers {
		group.Containers[i].Image = image
	}
	for i := range group.Init {
		group.Init[i].Image = image
	}
	g.Workload.ContainerGroup = *group
	if g.Workload.Image != "" { // an effective goal stays one
		g.Workload.Image = image
	}
	return g
}

// Document returns the goal as it was submitted, without what following a registry has
// made of it.
func (g Goal) Document() Goal {
	if g.Updated != nil {
		g, g.Updated = g.running(g.Updated.Pinned), nil
	}
	return g
}

// Continues returns a goal that was just submitted, going on from the version before it.
//
// Its document still names the image it was written with, and a repository submits it
// again with every commit. That must not take back an update. So the image that was
// reached stays, unless the document has changed what it says about it. If it has
// changed anything else, that may have been why an image failed.
func (g Goal) Continues(previous *Goal) Goal {
	if previous == nil || previous.Updated == nil || g.Update == nil || previous.Update == nil ||
		previous.ID != g.ID || previous.Workload.Name != g.Workload.Name ||
		previous.Updated.Pinned != g.RunsImage() ||
		previous.Update.Tag != g.Update.Tag || previous.Update.Versions != g.Update.Versions {
		return g
	}
	state := *previous.Updated
	if !previous.Document().Equal(g) {
		state.Refused = nil
	}
	g = g.running(previous.RunsImage())
	g.Updated = &state
	return g
}

// OnTrial reports whether the goal's image may still be undone.
func (g Goal) OnTrial() bool { return g.Updated != nil && g.Updated.Before != nil }

// Updating returns the goal with the image a registry was found to have, on trial, or nil
// if there is nothing to do.
func (g Goal) Updating(found ResolvedImage, now time.Time) (*Goal, error) {
	if g.Update == nil || g.OnTrial() {
		return nil, nil
	}
	if !bareDigest.MatchString(found.Digest) || !g.Update.covers(found.Tag) {
		return nil, fmt.Errorf("tag %q with digest %q is not what the update of goal %q asks for", found.Tag, found.Digest, g.ID)
	}
	running := g.RunsImage()
	state := UpdateState{Pinned: running}
	if g.Updated != nil {
		state = *g.Updated
	}
	next := ImageVersion{Image: ImageRepository(running) + "@" + found.Digest, Version: found.Tag}
	if next.Image == running ||
		g.Update.Versions != "" && state.Version != "" && compareReleases(next.Version, state.Version) < 0 {
		return nil, nil
	}
	for _, refused := range state.Refused {
		if refused.Image == next.Image && (refused.Times >= refusedTries || now.Before(refused.At.Add(refusedFor))) {
			return nil, nil
		}
	}
	state.Before = &ImageVersion{Image: running, Version: state.Version}
	if g.Update.WithData {
		state.Before = nil
	}
	state.Version, state.Undone = next.Version, false
	g = g.running(next.Image)
	g.Updated = &state
	return &g, nil
}

// Kept returns the goal once its image has passed the trial.
func (g Goal) Kept() Goal {
	state := *g.Updated
	state.Before, state.Refused = nil, nil
	g.Updated = &state
	return g
}

// trusts ranks an image that a copy still runs: the goal's own, any other, and last
// one that was tried for this goal and failed.
func (g Goal) trusts(image string) int {
	switch {
	case image == g.RunsImage():
		return 2
	case g.Updated != nil && slices.ContainsFunc(g.Updated.Refused, func(r RefusedImage) bool { return r.Image == image }):
		return 0
	}
	return 1
}

// Undone returns the goal with the image from before the one on trial, which failed.
func (g Goal) Undone(now time.Time) Goal {
	state := *g.Updated
	failed := RefusedImage{ImageVersion: ImageVersion{Image: g.RunsImage(), Version: state.Version}, At: now.UTC(), Times: 1}
	refused := make([]RefusedImage, 0, len(state.Refused)+1)
	for _, earlier := range state.Refused {
		if earlier.Image == failed.Image {
			failed.Times += earlier.Times
			continue
		}
		refused = append(refused, earlier)
	}
	refused = append(refused, failed)
	state.Refused = refused[max(0, len(refused)-keptRefusals):]
	g = g.running(state.Before.Image)
	state.Version = state.Before.Version
	state.Before, state.Undone = nil, true
	g.Updated = &state
	return g
}

// NodeToAsk picks the node that looks up a goal's image: one that has a copy, and so has
// pulled from that registry before, or else one that may get one.
func (g Goal) NodeToAsk(world World) string {
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if node := world.Nodes[allocation.Node]; allocation.Workload == g.Workload.Name && node != nil && node.Healthy {
			return node.ID
		}
	}
	for _, id := range sortedNames(world.Nodes) {
		if node := world.Nodes[id]; node.Healthy && nodeAllowed(g.Constraints, *node) {
			return id
		}
	}
	return ""
}

// MayUpdate reports whether this is a moment for another image, given how driving the
// goal ended: it is met, or nothing of it serves anyway. It is none while a node that has
// a copy cannot be reached.
func (g Goal) MayUpdate(world World, outcome error) bool {
	for _, allocation := range world.Allocations {
		if node := world.Nodes[allocation.Node]; allocation.Workload == g.Workload.Name && (node == nil || !node.Healthy) {
			return false
		}
	}
	return outcome == nil || servingAllocations(g, world) == 0
}

// RoomToTry says why a new image cannot be tried beside the only copy there is. Without
// that, the copy would have to stop first, and a bad image would leave nothing that serves
// for as long as its trial takes.
func (g Goal) RoomToTry(world World) error {
	if !g.updatesBeside() || servingAllocations(g, world) == 0 {
		return nil
	}
	if _, err := standInNode(g, world); err != nil {
		return fmt.Errorf("there is a newer image and no room to try it beside the copy that serves: %w", err)
	}
	return nil
}

// TriesInPeace reports whether an image is on trial while the workload serves as it
// should. Such a goal is not met, and still nobody has to look at it.
func (g Goal) TriesInPeace(world World) bool {
	return g.OnTrial() && servingAllocations(g, world) >= desiredReplicas(g, world) &&
		(g.Route == nil || world.Routes[g.Route.Key()].ReachableAt(world.Now()))
}

// Trial watches an image that is on trial. It is not kept: a server that restarts watches
// from the beginning, which makes a trial longer and never shorter.
type Trial struct {
	image string
	// most is the highest number of its copies that were ready at once, and left the lowest
	// number of others that there were. Either one getting better is progress.
	most, left int
	progressed time.Time
	metSince   time.Time
	downSince  time.Time
	// interrupted says that the goal was met and then was not. That is forgiven once.
	interrupted bool
}

// Verdict is what a trial has come to.
type Verdict int

const (
	TrialGoesOn Verdict = iota
	TrialPassed
	TrialFailed
)

// downLimit is how long a workload may be without any copy that serves, once its new
// image has shown that it can. The time a new image has to start does not count.
const downLimit = time.Minute

// Judge looks at the goal after it was driven, and says why if the image has failed. It
// is given how that ended: nil for a goal that is met.
//
// Nothing is held against an image while a node that runs a copy cannot be reached, or
// while the rollout waits because the goal wants it to.
func (t *Trial) Judge(goal Goal, world World, outcome error) (Verdict, string) {
	goal = goal.Effective()
	now, limit := world.Now(), goal.Update.TrialTime()
	if t.image != goal.Workload.Image {
		*t = Trial{image: goal.Workload.Image, left: len(world.Allocations), progressed: now}
	}
	ready, others, serving := 0, 0, 0
	for _, allocation := range world.Allocations {
		if allocation.Workload != goal.Workload.Name {
			continue
		}
		if node := world.Nodes[allocation.Node]; node == nil || !node.Healthy {
			t.progressed, t.metSince, t.downSince = now, time.Time{}, time.Time{}
			return TrialGoesOn, ""
		}
		if allocation.Image != goal.Workload.Image {
			others++
		}
		if allocation.ReadyAt(now) {
			serving++
			if allocation.Image == goal.Workload.Image {
				ready++
			}
		}
	}
	if ready > t.most || others < t.left || waitsByChoice(outcome) {
		t.most, t.left, t.progressed = max(ready, t.most), min(others, t.left), now
	}
	if serving > 0 {
		t.downSince = time.Time{}
	} else if t.downSince.IsZero() {
		t.downSince = now
	}
	if outcome == nil {
		if t.metSince.IsZero() {
			t.metSince = now
		}
		if now.Sub(t.metSince) >= limit {
			return TrialPassed, ""
		}
		return TrialGoesOn, ""
	}
	if !t.metSince.IsZero() && !t.interrupted {
		t.interrupted, t.progressed = true, now
	}
	t.metSince = time.Time{}
	if t.most > 0 && serving == 0 && now.Sub(t.downSince) >= min(limit, downLimit) {
		return TrialFailed, fmt.Sprintf("it served and then stopped, and no copy has served for %s", min(limit, downLimit))
	}
	if now.Sub(t.progressed) >= limit {
		return TrialFailed, fmt.Sprintf("it got no further for %s, with %d of %d copies ready: %v",
			limit, ready, goal.Workload.Replicas, outcome)
	}
	return TrialGoesOn, ""
}
