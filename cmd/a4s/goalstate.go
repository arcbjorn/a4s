package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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

func (c *cli) goalStatus(client *operatorClient, goalID string, asJSON bool) error {
	state, err := client.goalState(goalID)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(c.stdout).Encode(state)
	}
	fmt.Fprintf(c.stdout, "goal %s, generation %d\n", goalID, state.Generation)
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
