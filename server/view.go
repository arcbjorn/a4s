package server

import (
	"crypto/ed25519"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/operatorapi"
)

// Word puts the conditions of a goal into one word, and says why if it is not met.
func (s GoalState) Word() (word, reason string) {
	switch {
	case s.Suspended != "":
		return operatorapi.StateSuspended, s.Suspended
	case s.Leaving:
		if s.Status != nil {
			reason = s.Status.Conditions[control.ConditionBlocked].Message
		}
		return operatorapi.StateLeaving, reason
	case s.Status == nil || s.Status.Generation != s.Generation:
		return operatorapi.StateNew, ""
	}
	switch blocked := s.Status.Conditions[control.ConditionBlocked]; {
	case blocked.Reason == "Met":
		return operatorapi.StateMet, ""
	case blocked.Status:
		return operatorapi.StateNotMet, blocked.Message
	default:
		return operatorapi.StateWorking, blocked.Message
	}
}

// Address is where the goal can be reached: the URL of its route, or the name and port for
// other goals. It is empty for one that serves nothing.
func (s GoalState) Address() string {
	route := s.Goal.Route
	if route == nil {
		name := s.Goal.Workload.Name
		if port := control.WorkloadPorts([]control.Goal{s.Goal})[name]; port > 0 {
			return name + "." + control.ServiceDomain + ":" + strconv.Itoa(port)
		}
		return ""
	}
	switch route.Port {
	case 443:
		return "https://" + route.Host + route.Path
	case 80:
		return "http://" + route.Host + route.Path // the one port without a certificate
	}
	return "https://" + route.Host + ":" + strconv.Itoa(route.Port) + route.Path
}

// overview answers what runs and how it is, for somebody who may only look.
func (a *API) overview(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	if err := a.followHistory(); err != nil {
		http.Error(writer, "cannot read event history", http.StatusInternalServerError)
		return
	}
	now := a.config.Now().UTC()
	world, held := a.server.View(), a.server.Held()
	overview := operatorapi.Overview{
		Version: a.config.Version, Environment: string(a.config.Environment), At: now,
		Nodes: a.viewNodes(world), Goals: []operatorapi.Goal{},
	}
	if a.config.Source != nil {
		overview.Source = a.config.Source()
	}
	for _, state := range a.server.GoalStates() {
		_, secret := a.server.viewed.of(state.Goal.ID)
		overview.Goals = append(overview.Goals, viewGoal(state, world, held, now, secret))
	}
	writeJSON(writer, http.StatusOK, overview)
}

// detail answers for one goal, with its history and what stands in its way.
func (a *API) detail(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	state, there := a.server.GoalState(request.PathValue("goal"))
	if !there {
		http.Error(writer, "there is no such goal", http.StatusNotFound)
		return
	}
	events, secret, err := a.history(state.Goal.ID)
	if err != nil {
		http.Error(writer, "cannot read event history", http.StatusInternalServerError)
		return
	}
	world := a.server.View()
	detail := operatorapi.Detail{Goal: viewGoal(state, world, a.server.Held(), a.config.Now().UTC(), secret)}
	if detail.Goal.State != operatorapi.StateMet {
		diagnosis := control.LogDiagnoser{}.Diagnose(state.Goal.ID, events, world)
		detail.Suggestion = secret.text(diagnosis.Suggestion)
		for _, finding := range diagnosis.Findings {
			detail.Findings = append(detail.Findings, operatorapi.Finding{Cause: finding.Cause, Detail: secret.text(finding.Detail)})
		}
	}
	for _, event := range slices.Backward(events) {
		detail.Events = append(detail.Events, operatorapi.Event{
			Sequence: event.Sequence, At: event.At, Type: string(event.Type), Actor: event.Actor,
			Kind: event.Kind, Target: event.Target, Message: secret.text(event.Message),
		})
		if len(detail.Events) == maxViewEvents {
			break
		}
	}
	writeJSON(writer, http.StatusOK, detail)
}

func (a *API) viewNodes(world control.World) []operatorapi.Node {
	var connected []string
	if a.config.Connected != nil {
		connected = a.config.Connected()
	}
	nodes := []operatorapi.Node{}
	for _, id := range slices.Sorted(maps.Keys(world.Nodes)) {
		node := world.Nodes[id]
		if node.Absent {
			continue
		}
		nodes = append(nodes, operatorapi.Node{
			ID: id, Connected: slices.Contains(connected, id), Cordoned: node.Cordoned,
			CPUMillis: node.Capacity.CPUMillis, MemoryMB: node.Capacity.MemoryMB,
			RequestedCPU: node.Used.CPUMillis, RequestedMemory: node.Used.MemoryMB,
		})
	}
	return nodes
}

// viewGoal says about a goal what anybody may know who may look at all. Every field is named
// here on purpose, so that a new one of a goal is not shown before somebody has thought of it.
func viewGoal(state GoalState, world control.World, held []string, now time.Time, secret *redactor) operatorapi.Goal {
	goal := state.Goal
	view := operatorapi.Goal{
		ID: goal.ID, Objective: goal.Objective, Held: slices.Contains(held, goal.ID),
		Generation: state.Generation, AcceptedAt: state.AcceptedAt,
		Serving: state.Serving, Wanted: state.Wanted, Nodes: state.Nodes, Address: state.Address(),
		Public: goal.Route != nil && goal.Route.Exposure == "public",
	}
	view.State, view.Reason = state.Word()
	view.Reason, view.Since = secret.text(view.Reason), since(state)
	if state.Status != nil {
		for _, name := range control.Conditions {
			if condition, has := state.Status.Conditions[name]; has {
				view.Conditions = append(view.Conditions, operatorapi.Condition{
					Name: name, Holds: condition.Status, Reason: condition.Reason,
					Message: secret.text(condition.Message), Since: condition.LastTransition,
				})
			}
		}
	}
	workload := goal.Effective().Workload
	for _, container := range workload.Containers {
		limits := container.Limits
		if limits == (control.Resources{}) {
			limits = container.Requests
		}
		view.Containers = append(view.Containers, operatorapi.Container{
			Name: container.Name, Image: container.Image, CPUMillis: limits.CPUMillis, MemoryMB: limits.MemoryMB,
		})
	}
	if len(view.Containers) == 0 {
		view.Containers = []operatorapi.Container{{
			Image: workload.Image, CPUMillis: workload.Resources.CPUMillis, MemoryMB: workload.Resources.MemoryMB,
		}}
	}
	for _, volume := range workload.Volumes {
		view.Volumes = append(view.Volumes, volume.Name)
	}
	for _, id := range slices.Sorted(maps.Keys(world.Allocations)) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name {
			continue
		}
		view.Replicas = append(view.Replicas, operatorapi.Replica{
			ID: id, Node: allocation.Node, Phase: string(allocation.Phase), Ready: allocation.Ready,
			Current: control.Current(goal, world, allocation), CreatedAt: allocation.CreatedAt, Restarts: allocation.Restarts,
		})
	}
	view.Job = viewJob(state, now, secret)
	return view
}

func viewJob(state GoalState, now time.Time, secret *redactor) *operatorapi.Job {
	schedule := state.Goal.Workload.Schedule
	if schedule == nil {
		return nil
	}
	job := &operatorapi.Job{After: schedule.After, Once: schedule.Once, Protects: schedule.Protects}
	if schedule.After == "" && !schedule.Once {
		job.Cron = schedule.Cron
		if times, err := control.ParseCron(schedule.Cron); err == nil && state.Suspended == "" && !state.Leaving {
			job.Next, _ = times.Next(now)
		}
	}
	if run := state.Job; run != nil {
		job.StartedAt, job.Succeeded = run.StartedAt, run.Completed
		job.Running, job.Problem = run.Active(now), secret.text(run.Failure(now))
	}
	return job
}

// viewers returns the keys that may see the view: those of readers, and those of operators,
// who may see everything. An operator's comes last, so that no reader stands in for one.
func (a *API) viewers() map[string]ed25519.PublicKey {
	keys := maps.Clone(a.config.Readers)
	if keys == nil {
		keys = map[string]ed25519.PublicKey{}
	}
	maps.Copy(keys, a.server.OperatorKeys())
	return keys
}
