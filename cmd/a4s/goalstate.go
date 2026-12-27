package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/server"
)

// goalState asks a running server for one goal, the version it is at, and how it is.
func (c *operatorClient) goalState(goalID string) (server.GoalState, error) {
	var state server.GoalState
	answer, err := c.do(http.MethodGet, "/v1/goals/"+url.PathEscape(goalID), nil)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(answer, &state); err != nil {
		return state, fmt.Errorf("decode the state of goal %q: %w", goalID, err)
	}
	return state, nil
}

// goalTable says for every goal how it is, and below that why one is not as it should be.
func (c *cli) goalTable(client *operatorClient) error {
	answer, err := client.do(http.MethodGet, "/v1/states", nil)
	if err != nil {
		return err
	}
	var states []server.GoalState
	if err := json.Unmarshal(answer, &states); err != nil {
		return fmt.Errorf("decode the states of the goals: %w", err)
	}
	if len(states) == 0 {
		fmt.Fprintln(c.stdout, "There are no goals yet. a4s new writes one, and a4s submit hands it over.")
		return nil
	}
	now := time.Now()
	table := tabwriter.NewWriter(c.stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(table, "GOAL\tSTATE\tCOPIES\tNODE\tSERVES")
	var why []string
	for _, state := range states {
		word, reason := stateWord(state)
		if reason != "" {
			why = append(why, fmt.Sprintf("%s: %s", state.Goal.ID, reason))
		}
		copies := "-"
		if state.Goal.Workload.Schedule == nil {
			copies = fmt.Sprintf("%d/%d", state.Serving, state.Wanted)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", state.Goal.ID, word, copies,
			cmp.Or(strings.Join(state.Nodes, ","), "-"), servesWhat(state, now))
	}
	if err := table.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout)
	for _, line := range why {
		fmt.Fprintln(c.stdout, line)
	}
	if len(why) > 0 {
		fmt.Fprintln(c.stdout)
	}
	return nil
}

// awaitGoal returns when a goal is met. What it says on the way is what changes.
func (c *cli) awaitGoal(ctx context.Context, client *operatorClient, goalID string, timeout, every time.Duration) error {
	deadline := time.Now().Add(timeout)
	said := ""
	for {
		state, err := client.goalState(goalID)
		if err != nil {
			return err
		}
		word, why := stateWord(state)
		if schedule := state.Goal.Workload.Schedule; schedule != nil && schedule.Once {
			// Nothing is wrong before it has run either, and that is not what is waited for.
			run := state.Job
			if run != nil && run.Slot.Before(state.AcceptedAt.Truncate(time.Second)) {
				run = nil // that was the version before this one
			}
			switch {
			case run.Done():
				fmt.Fprintf(c.stdout, "%s has run; a4s logs %s has what it printed\n", goalID, goalID)
				return nil
			case run.Failure(time.Now()) != "":
				return fmt.Errorf("%s failed: %s; a4s logs %s has what it printed", goalID, run.Failure(time.Now()), goalID)
			}
			word = "working"
		}
		if word == "met" {
			met := goalID + " is met"
			if where := servesWhat(state, time.Now()); where != "-" {
				met += ": " + where
			}
			fmt.Fprintln(c.stdout, met)
			return nil
		}
		if word == "suspended" {
			return fmt.Errorf("%s is suspended: %s", goalID, why)
		}
		if why != "" && why != said {
			fmt.Fprintf(c.stdout, "  %s\n", why)
			said = why
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is not met after %s; a4s diagnose %s says more", goalID, timeout, goalID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// stateWord puts the conditions of a goal into one word, and says why if it is not met.
func stateWord(state server.GoalState) (word, reason string) {
	switch {
	case state.Suspended != "":
		return "suspended", state.Suspended
	case state.Leaving:
		if state.Status != nil {
			reason = state.Status.Conditions[control.ConditionBlocked].Message
		}
		return "leaving", reason
	case state.Status == nil || state.Status.Generation != state.Generation:
		return "new", ""
	}
	switch blocked := state.Status.Conditions[control.ConditionBlocked]; {
	case blocked.Reason == "Met":
		return "met", ""
	case blocked.Status:
		return "not met", blocked.Message
	default:
		return "working", blocked.Message
	}
}

// servesWhat is where an app can be reached, or when a job runs and last did.
func servesWhat(state server.GoalState, now time.Time) string {
	if schedule := state.Goal.Workload.Schedule; schedule != nil {
		when := schedule.Cron
		switch {
		case schedule.After != "":
			when = "after " + schedule.After
		case schedule.Once:
			when = "once"
		}
		if state.Job == nil || state.Job.Completed.IsZero() {
			return when + ", no good run yet"
		}
		return fmt.Sprintf("%s, last good run %s ago", when, ago(now.Sub(state.Job.Completed)))
	}
	route := state.Goal.Route
	if route == nil {
		name := state.Goal.Workload.Name
		if port := control.WorkloadPorts([]control.Goal{state.Goal})[name]; port > 0 {
			return name + "." + control.ServiceDomain + ":" + strconv.Itoa(port) // for the other apps
		}
		return "-"
	}
	switch route.Port {
	case 443:
		return "https://" + route.Host + route.Path
	case 80:
		return "http://" + route.Host + route.Path // the one port without a certificate
	}
	return "https://" + route.Host + ":" + strconv.Itoa(route.Port) + route.Path
}

// ago is short, and exact enough for somebody who looks.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func (c *cli) goalStatus(client *operatorClient, goalID string, asJSON bool) error {
	state, err := client.goalState(goalID)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(c.stdout).Encode(state)
	}
	fmt.Fprintf(c.stdout, "goal %s, generation %d: %s\n", goalID, state.Generation, servesWhat(state, time.Now()))
	if state.Goal.Workload.Schedule == nil {
		fmt.Fprintf(c.stdout, "%d of %d copies serve, on %s\n", state.Serving, state.Wanted, cmp.Or(strings.Join(state.Nodes, ", "), "no node"))
	}
	switch {
	case state.Suspended != "":
		fmt.Fprintf(c.stdout, "suspended: %s\n", state.Suspended)
	case state.Leaving:
		fmt.Fprintln(c.stdout, "it is being removed")
	}
	if state.Status == nil {
		fmt.Fprintln(c.stdout, "it has not been driven yet")
		return nil
	}
	if state.Status.Generation != state.Generation {
		fmt.Fprintf(c.stdout, "what follows is about generation %d\n", state.Status.Generation)
	}
	for _, name := range control.Conditions {
		condition, has := state.Status.Conditions[name]
		if !has {
			continue
		}
		fmt.Fprintf(c.stdout, "  %-10s %-5t %-20s since %s\n",
			name, condition.Status, condition.Reason, condition.LastTransition.UTC().Format(time.RFC3339))
		if condition.Message != "" {
			fmt.Fprintf(c.stdout, "             %s\n", condition.Message)
		}
	}
	return nil
}
