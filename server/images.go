package server

import (
	"errors"
	"fmt"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// ImageLookup asks a node what a registry has for a goal that follows it.
type ImageLookup interface {
	LookupImage(node string, goal control.Goal) (control.ResolvedImage, error)
}

// followed is what the server remembers about a goal that follows a registry. None of it
// is needed after a restart: what matters is in the goal, and so in history.
type followed struct {
	trial control.Trial
	// next is when the registry is asked again, and checked when it last answered and
	// what it has could be tried, or did not have to be.
	next, checked time.Time
	// offered is the image it has.
	offered string
}

// soon is when a goal that has no time for an update now is looked at again.
const soon = time.Minute

// ImageChange is a step the server took by itself for a goal that follows a registry.
type ImageChange struct {
	GoalID string
	// Kind is the kind of the event that records it.
	Kind          string
	Image, Before control.ImageVersion
	Reason        string
	// Final says that there is no trial and no way back, see ImageUpdate.WithData.
	Final bool
}

const (
	ImageUpdated = "image.updated"
	ImageKept    = "image.kept"
	ImageUndone  = "image.undone"
)

func (c ImageChange) String() string {
	name := func(version control.ImageVersion) string {
		if version.Version == "" {
			return version.Image
		}
		return version.Image + " (" + version.Version + ")"
	}
	switch c.Kind {
	case ImageUpdated:
		if c.Final {
			return fmt.Sprintf("the registry has %s now; it takes the place of %s, for good because it may change the data", name(c.Image), name(c.Before))
		}
		return fmt.Sprintf("the registry has %s now; it is on trial in place of %s", name(c.Image), name(c.Before))
	case ImageUndone:
		return fmt.Sprintf("went back to %s, because %s failed: %s", name(c.Image), name(c.Before), c.Reason)
	}
	return fmt.Sprintf("%s has passed its trial", name(c.Image))
}

// followedGoal returns a goal that follows a registry and what is remembered about it.
func (s *Server) followedGoal(goalID string) (control.Goal, *followed, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	goal, driven := s.goals[goalID]
	if !driven || goal.Update == nil || s.leaving[goalID] {
		delete(s.images, goalID)
		return control.Goal{}, nil, false
	}
	state := s.images[goalID]
	if state == nil {
		// Nothing is known yet, which is worth telling once it has lasted a while.
		state = &followed{checked: time.Now()}
		s.images[goalID] = state
	}
	return goal.Clone(), state, true
}

// JudgeImage looks at an image that is on trial after its goal was driven, and is given
// how that ended. It keeps the image or goes back, and returns what it did, if anything.
func (s *Server) JudgeImage(goalID string, outcome error) (*ImageChange, error) {
	s.following.Lock()
	defer s.following.Unlock()
	goal, state, ok := s.followedGoal(goalID)
	var changed *control.GoalChanged
	if !ok || !goal.OnTrial() || errors.As(outcome, &changed) {
		return nil, nil
	}
	world := s.View().At(s.clock())
	verdict, why := state.trial.Judge(goal, world, outcome)
	change := &ImageChange{GoalID: goalID, Reason: why}
	var next control.Goal
	switch verdict {
	case control.TrialPassed:
		next, change.Kind = goal.Kept(), ImageKept
	case control.TrialFailed:
		next, change.Kind = goal.Undone(world.Now()), ImageUndone
	default:
		return nil, nil
	}
	return s.changeImage(goal, next, change)
}

// FollowImage asks a registry what it has for the goal that has waited longest for that,
// and puts a new image on trial. It is called after every pass over the goals, with how
// that ended for each, and asks about one goal at a time: a registry that does not answer
// must not keep the goals from being driven. It returns which one that was, if any.
// Goals may be driven and judged while the registry is asked.
func (s *Server) FollowImage(outcomes map[string]error, lookup ImageLookup, every time.Duration) (string, *ImageChange, error) {
	s.following.Lock()
	defer s.following.Unlock()
	var goal control.Goal
	var state *followed
	now := time.Now()
	for _, candidate := range s.Goals() {
		each, known, ok := s.followedGoal(candidate.ID)
		if ok && !now.Before(known.next) && (state == nil || known.next.Before(state.next)) {
			goal, state = each, known
		}
	}
	if state == nil {
		return "", nil, nil
	}
	state.next = now.Add(every)
	world := s.View()
	node := goal.NodeToAsk(world)
	if node == "" {
		return goal.ID, nil, fmt.Errorf("no node can be asked what the registry has")
	}
	s.following.Unlock()
	found, err := lookup.LookupImage(node, goal)
	s.following.Lock()
	if err != nil {
		return goal.ID, nil, err
	}
	world = s.View()
	next, err := goal.Updating(found, now)
	if err != nil {
		return goal.ID, nil, err
	}
	state.offered = control.ImageRepository(goal.RunsImage()) + "@" + found.Digest
	// A goal is not changed under its feet: first it has to have what it asks for now.
	// If nothing of it serves, there is nothing to spoil, and the new image may be the
	// one that repairs it.
	outcome, driven := outcomes[goal.ID]
	may := driven && goal.Effective().MayUpdate(world, outcome)
	if next != nil && may {
		if err := goal.Effective().RoomToTry(world); err != nil {
			return goal.ID, nil, err
		}
	}
	state.checked = time.Now()
	if next == nil {
		return goal.ID, nil, nil
	}
	if !may {
		state.next = now.Add(min(every, soon))
		return goal.ID, nil, nil
	}
	change, err := s.changeImage(goal, *next, &ImageChange{GoalID: goal.ID, Kind: ImageUpdated, Final: goal.Update.WithData})
	return goal.ID, change, err
}

// changeImage makes the server's own version of a goal the one that is driven, unless
// somebody has changed the goal in the meantime.
func (s *Server) changeImage(goal, next control.Goal, change *ImageChange) (*ImageChange, error) {
	change.Image = control.ImageVersion{Image: next.RunsImage(), Version: next.Updated.Version}
	change.Before = control.ImageVersion{Image: goal.RunsImage()}
	if goal.Updated != nil {
		change.Before.Version = goal.Updated.Version
	}
	if err := validateGoal(next, s.inventory()); err != nil {
		return nil, fmt.Errorf("goal %q with another image: %w", goal.ID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unchanged(goal, false) != nil {
		return nil, nil
	}
	if err := s.stand(control.Event{Actor: SourceUpdater, Kind: change.Kind, Message: change.String()}, next); err != nil {
		return nil, err
	}
	return change, nil
}

// ImageState says how following a registry goes for one goal.
type ImageState struct {
	// Checked is when a registry last said what it has.
	Checked time.Time
	// Undone says that the image it has failed here, and that an older one runs.
	Undone bool
	// Trying says that a new image is on trial while enough copies serve.
	Trying bool
}

// ImageStates returns that for every goal that follows a registry.
func (s *Server) ImageStates() map[string]ImageState {
	s.following.Lock()
	defer s.following.Unlock()
	world := s.View()
	states := make(map[string]ImageState)
	for _, candidate := range s.Goals() {
		if goal, state, ok := s.followedGoal(candidate.ID); ok {
			states[goal.ID] = ImageState{
				Checked: state.checked, Trying: goal.Effective().TriesInPeace(world),
				Undone: goal.Updated != nil && goal.Updated.Undone && state.offered != goal.RunsImage(),
			}
		}
	}
	return states
}
