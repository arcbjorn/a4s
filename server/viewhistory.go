package server

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

const (
	// maxViewEvents is how much of its history the view of one goal shows, and keptEvents
	// how much is kept to work out what stands in its way.
	maxViewEvents = 100
	keptEvents    = 150
	// removed stands where a message held something that the view does not show.
	removed = "…"
)

// viewHistory is the end of the history of every goal. It follows the event log, so that a
// request costs what was added since the last one. Reading all of the log for each one would
// hold up the control loop, and a program that polls does so for good.
type viewHistory struct {
	mu    sync.Mutex
	after uint64
	goals map[string]*viewedGoal
}

type viewedGoal struct {
	events []control.Event // the newest last, without the documents
	secret *redactor
}

func newViewHistory() *viewHistory { return &viewHistory{goals: make(map[string]*viewedGoal)} }

// catchUp reads what was recorded since the last time.
func (h *viewHistory) catchUp(read func(after uint64) ([]control.Event, error)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		events, err := read(h.after)
		if err != nil || len(events) == 0 {
			return err
		}
		h.take(events)
	}
}

func (h *viewHistory) take(events []control.Event) {
	for _, event := range events {
		h.after = max(h.after, event.Sequence)
		if event.GoalID == "" {
			continue
		}
		goal := h.goals[event.GoalID]
		if goal == nil {
			goal = &viewedGoal{secret: newRedactor()}
			h.goals[event.GoalID] = goal
		}
		if event.Goal != nil {
			// The words of older documents stay: older messages can hold them.
			goal.secret.learn(*event.Goal)
			event.Goal = nil
		}
		if len(goal.events) >= 2*keptEvents {
			goal.events = append([]control.Event(nil), goal.events[len(goal.events)-keptEvents:]...)
		}
		goal.events = append(goal.events, event)
	}
}

// of returns the end of the history of a goal, the newest last, and what hides its settings.
func (h *viewHistory) of(goalID string) ([]control.Event, *redactor) {
	h.mu.Lock()
	defer h.mu.Unlock()
	goal := h.goals[goalID]
	if goal == nil {
		return nil, newRedactor()
	}
	return slices.Clone(goal.events[max(0, len(goal.events)-keptEvents):]), goal.secret.clone()
}

// redactor takes the settings of a goal out of messages about it. What a node or a program
// says when it fails is free text, and can quote a command, a variable or the name of a secret.
type redactor struct {
	hidden, shown map[string]bool
	replacer      *strings.Replacer // nil until it is needed
}

func newRedactor() *redactor {
	return &redactor{hidden: make(map[string]bool), shown: make(map[string]bool)}
}

func (r *redactor) clone() *redactor {
	if r.replacer == nil {
		r.replacer = r.build()
	}
	return &redactor{hidden: r.hidden, shown: r.shown, replacer: r.replacer}
}

// settings are the fields of a goal below which nothing is shown.
var settings = map[string]bool{
	"env": true, "command": true, "args": true, "exec": true, "headers": true,
	"secrets": true, "secret": true, "key": true, "keys": true, "login": true,
}

// learn takes in the settings of a document. It follows the JSON and not the types, so that a
// new field below one of these is hidden without anybody thinking of it.
func (r *redactor) learn(goal control.Goal) {
	raw, err := json.Marshal(goal)
	var document any
	if err != nil || json.Unmarshal(raw, &document) != nil {
		return
	}
	r.replacer = nil
	r.walk(document, false)
	for _, name := range visibleNames(goal) {
		r.shown[name] = true
	}
}

func (r *redactor) walk(value any, below bool) {
	switch value := value.(type) {
	case map[string]any:
		for name, field := range value {
			r.walk(field, below || settings[name])
		}
	case []any:
		for _, item := range value {
			r.walk(item, below)
		}
	case string:
		if below {
			r.hide(value)
		}
	}
}

// plain are values that say nothing, and that the messages of a4s are full of.
var plain = regexp.MustCompile(`^(true|false|none|null|[0-9]{1,5})$`)

func (r *redactor) hide(value string) {
	if len(value) >= 4 && !plain.MatchString(value) {
		r.hidden[value] = true
	}
	// A message can hold a part of a command. A long part of one is no ordinary word.
	for _, part := range strings.Fields(value) {
		if len(part) >= 12 || strings.Contains(part, "=") && len(part) >= 4 {
			r.hidden[strings.Trim(part, `"'`)] = true
		}
	}
}

// visibleNames are what the view shows of a goal anyway.
func visibleNames(goal control.Goal) []string {
	workload := goal.Effective().Workload
	names := []string{goal.ID, goal.Objective, workload.Name, workload.Image}
	for _, container := range workload.Containers {
		names = append(names, container.Name, container.Image)
	}
	for _, volume := range workload.Volumes {
		names = append(names, volume.Name)
	}
	if goal.Route != nil {
		names = append(names, goal.Route.Host+goal.Route.Path)
	}
	return append(names, goal.Constraints.AllowedNodes...)
}

func (r *redactor) build() *strings.Replacer {
	var words []string
	for word := range r.hidden {
		known := word == ""
		for name := range r.shown {
			known = known || strings.Contains(name, word)
		}
		if !known {
			words = append(words, word)
		}
	}
	// The longest first: one can be the beginning of another.
	slices.SortFunc(words, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	pairs := make([]string, 0, 2*len(words))
	for _, word := range words {
		pairs = append(pairs, word, removed)
	}
	return strings.NewReplacer(pairs...)
}

// text returns a message without the settings of the goal.
func (r *redactor) text(message string) string {
	if message == "" {
		return ""
	}
	if r.replacer == nil {
		r.replacer = r.build()
	}
	return HideLogins(r.replacer.Replace(message))
}

var (
	// What an address can have besides the place: a login in front, and a token behind.
	loginInURL = regexp.MustCompile(`://[^\s"']*@`)
	queryInURL = regexp.MustCompile(`\?[^\s"']+`)
	quoted     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
)

// HideLogins takes logins and queries out of the addresses in a message.
func HideLogins(message string) string {
	return queryInURL.ReplaceAllString(loginInURL.ReplaceAllString(message, "://"), "?"+removed)
}

// HideQuoted takes out all that a message quotes as well. It is for a document that could not
// be read: nobody knows which part of it the message is about.
func HideQuoted(message string) string {
	return HideLogins(quoted.ReplaceAllString(message, `"`+removed+`"`))
}

// history returns the end of the history of a goal, and what hides its settings.
func (a *API) history(goalID string) ([]control.Event, *redactor, error) {
	if err := a.followHistory(); err != nil {
		return nil, nil, err
	}
	events, secret := a.server.viewed.of(goalID)
	return events, secret, nil
}

func (a *API) followHistory() error {
	return a.server.viewed.catchUp(func(after uint64) ([]control.Event, error) {
		records, err := a.server.readBatch(after, 0)
		if err != nil {
			return nil, err
		}
		events := make([]control.Event, 0, len(records))
		for _, record := range records {
			events = append(events, record.Event)
		}
		return events, nil
	})
}

// since is when the state of a goal began, as far as its conditions tell. For a goal that is
// not driven they are about something that is over.
func since(state GoalState) time.Time {
	if state.Status == nil || state.Suspended != "" || state.Leaving || state.Status.Generation != state.Generation {
		return time.Time{}
	}
	blocked := state.Status.Conditions[control.ConditionBlocked]
	if blocked.Status {
		return blocked.LastTransition
	}
	// Met and on the way are both not blocked. The one becomes the other when another condition
	// changes.
	newest := blocked.LastTransition
	for _, condition := range state.Status.Conditions {
		if condition.LastTransition.After(newest) {
			newest = condition.LastTransition
		}
	}
	return newest
}
