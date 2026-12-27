package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/reason"
)

// explain reconstructs why a target is in its current state from durable
// history. It is read-only: it opens the log, walks the causal chain, and
// mutates nothing.
func (c *cli) explain(args []string) error {
	flags := c.flagSet("explain")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	target := flags.String("target", "", "allocation id or route host to explain")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventLog == "" || *target == "" {
		return fmt.Errorf("event-log and target are required")
	}
	events, err := readEvents(*eventLog)
	if err != nil {
		return err
	}
	explanation := control.Explain(events, *target)
	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(explanation)
	}
	fmt.Fprint(c.stdout, explanation)
	if !explanation.Found {
		return fmt.Errorf("no history for %q", *target)
	}
	return nil
}

// plan reports what reconciliation would do without touching anything.
func (c *cli) plan(args []string) error {
	flags := c.flagSet("plan")
	file := flags.String("file", "scenario.json", "goal and observed world scenario")
	eventLog := flags.String("event-log", "", "optional event log to rebuild the world from")
	workloadPolicy := flags.String("workload-policy", "", "file with what the server grants to single workloads")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	scenario, err := loadScenario(*file)
	if err != nil {
		return err
	}
	workloads, err := loadWorkloadPolicy(*workloadPolicy)
	if err != nil {
		return err
	}

	world := scenario.World
	if *eventLog != "" {
		// Planning against recorded history rather than a declared world shows
		// what would happen to the cluster as it actually is.
		store, err := eventlog.OpenReader(*eventLog)
		if err != nil {
			return err
		}
		defer store.Close()
		projector, err := control.NewDurableProjector(scenario.World, store)
		if err != nil {
			return err
		}
		world = projector.World().At(time.Now())
		// The server knows since when a schedule has been standing, and a run
		// that was missed since then is due.
		events, err := store.ReplayEvents()
		if err != nil {
			return err
		}
		standing, last := control.LatestGoal(events, scenario.Goal.ID)
		if standing != nil {
			// And it goes on with the image that following a registry has led to.
			scenario.Goal = scenario.Goal.Continues(standing).AcceptedAfter(standing, time.Now())
		}
		// An approval in the log is for one version of the goal. If this file says something
		// else than that version did, the server would ask for another one.
		scenario.Goal = scenario.Goal.Succeeds(last)
	}

	kernel := control.Kernel{Policy: control.DefaultPolicy()}
	kernel.Policy.Workloads = workloads
	result := control.DryRun(kernel, world, scenario.Goal,
		control.RemediationAgent{}, control.RolloutAgent{},
		control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(result)
	}
	fmt.Fprint(c.stdout, result)
	return nil
}

// diagnose explains why a goal is not converging. The diagnoser reads history
// and writes text; it holds no capability grants and proposes no actions.
// diagnoseRemotely has a running server say it. It asks no model.
func (c *cli) diagnoseRemotely(connection clientFlags, goalID string, asJSON bool) error {
	client, err := connection.client()
	if err != nil {
		return err
	}
	// A server explains any name, and one that it does not know looks like one that is well.
	if _, err := client.goalState(goalID); err != nil {
		return err
	}
	answer, err := client.do(http.MethodGet, "/v1/diagnose/"+url.PathEscape(goalID), nil)
	if err != nil {
		return err
	}
	if asJSON {
		_, err := c.stdout.Write(answer)
		return err
	}
	var result control.Diagnosis
	if err := json.Unmarshal(answer, &result); err != nil {
		return fmt.Errorf("decode the diagnosis: %w", err)
	}
	fmt.Fprint(c.stdout, result)
	return nil
}

func (c *cli) diagnose(args []string) error {
	flags := c.flagSet("diagnose")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	goalID := flags.String("goal", "", "goal id to diagnose")
	file := flags.String("file", "", "optional scenario supplying node inventory")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	// Deterministic mode is an explicit escape hatch rather than the default,
	// so an operator debugging an explanation can remove the model from the
	// picture without unsetting credentials.
	deterministic := flags.Bool("deterministic", false,
		"explain without consulting a model, even if one is configured")
	model := flags.String("model", reason.DefaultModel, "model to consult")
	connection := registerClientFlags(flags)
	if err := parse(flags, args, "goal"); err != nil {
		return err
	}
	if *goalID == "" {
		return fmt.Errorf("goal is required")
	}
	if *eventLog == "" {
		return c.diagnoseRemotely(connection, *goalID, *jsonOutput)
	}

	base := control.World{}
	if *file != "" {
		scenario, err := loadScenario(*file)
		if err != nil {
			return err
		}
		base = scenario.World
	}
	store, err := eventlog.OpenReader(*eventLog)
	if err != nil {
		return err
	}
	defer store.Close()
	projector, err := control.NewDurableProjector(base, store)
	if err != nil {
		return err
	}
	events, err := store.ReplayEvents()
	if err != nil {
		return err
	}

	world := projector.World()
	if *deterministic {
		result := control.LogDiagnoser{}.Diagnose(*goalID, events, world)
		if *jsonOutput {
			return json.NewEncoder(c.stdout).Encode(result)
		}
		fmt.Fprint(c.stdout, result)
		return nil
	}

	// The goal supplies the objective and workload shape a diagnosis reasons
	// over. Without a scenario there is still a useful explanation to give, so
	// an id-only goal is enough rather than an error.
	goal := control.Goal{ID: *goalID}
	if *file != "" {
		scenario, err := loadScenario(*file)
		if err != nil {
			return err
		}
		if scenario.Goal.ID == *goalID {
			goal = scenario.Goal
		}
	}

	// The flag sets the model the client actually calls, not only the one the
	// provenance names. Recording one model while consulting another would make
	// the attribution an explanation carries untrue.
	client := reason.NewAnthropic()
	client.Model = *model
	diagnoser := reason.New(client, *model)
	audited := diagnoser.ExplainAudited(context.Background(), goal, world, events)

	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(audited)
	}
	fmt.Fprint(c.stdout, audited.Diagnosis)
	// Provenance is printed rather than optional: an explanation whose origin
	// is unknown cannot be audited, and a thin answer is only explicable once
	// an operator can see it came from a fallback.
	fmt.Fprintf(c.stdout, "\nsource: %s\n", audited.Provenance)
	return nil
}

// readEvents opens an event log read-only and returns its recorded events.
func readEvents(path string) ([]control.Event, error) {
	store, err := eventlog.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return store.ReplayEvents()
}
