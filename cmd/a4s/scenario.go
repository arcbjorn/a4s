package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
)

func (c *cli) validate(args []string) error {
	flags := c.flagSet("validate")
	file := flags.String("file", "", "goal, or scenario with a goal and the world it is for")
	if err := parse(flags, args, "file"); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("file is required")
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	if parts["world"] == nil {
		goal, err := loadGoal(*file)
		if err == nil {
			err = validateAlone(goal)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "valid goal %q; whether a server has room for it and allows it, a4s check says\n", goal.ID)
		return nil
	}
	scenario, err := loadScenario(*file)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "valid goal %q against %d observed nodes\n", scenario.Goal.ID, len(scenario.World.Nodes))
	return nil
}

func (c *cli) simulate(args []string) error {
	flags := c.flagSet("simulate")
	file := flags.String("file", "scenario.json", "goal and observed world scenario")
	jsonOutput := flags.Bool("json", false, "emit JSON events")
	maxRounds := flags.Int("max-rounds", 10, "maximum reconciliation rounds")
	eventLog := flags.String("event-log", "", "absolute path for durable event records")
	workloadPolicy := flags.String("workload-policy", "", "file with what the server grants to single workloads")
	if err := parse(flags, args, "file"); err != nil {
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
	executor := control.NewMemoryExecutor(scenario.World)
	engine := control.NewEngine(executor,
		control.RolloutAgent{}, control.PlacementAgent{}, control.NetworkAgent{})
	engine.Kernel.Policy.Workloads = workloads
	// A world that says when it was observed is simulated from that moment on,
	// so a schedule can be tried without waiting for it.
	if observed := scenario.World.ObservedAt; !observed.IsZero() {
		began := time.Now()
		engine.WithClock(func() time.Time { return observed.Add(time.Since(began)) })
	}
	if *eventLog != "" {
		store, err := eventlog.Open(*eventLog)
		if err != nil {
			return err
		}
		defer store.Close()
		engine.WithEventSink(store)
	}
	runErr := engine.Run(scenario.Goal, *maxRounds)
	if *jsonOutput {
		encoder := json.NewEncoder(c.stdout)
		for _, event := range engine.Events {
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
	} else {
		for _, event := range engine.Events {
			fmt.Fprintf(c.stdout, "%02d  %-20s  %-16s  %s\n", event.Sequence, event.Type, event.Actor, event.Message)
		}
		world := executor.World()
		fmt.Fprintf(c.stdout, "\nworld revision %d: %d allocations, %d routes\n", world.Revision, len(world.Allocations), len(world.Routes))
	}
	return runErr
}

// validateAlone checks what a goal says, and nothing about any servers.
func validateAlone(goal control.Goal) error {
	room := control.Resources{CPUMillis: 1 << 30, MemoryMB: 1 << 30}
	world := control.World{Nodes: map[string]*control.Node{}}
	names := append([]string{"any"}, goal.Constraints.AllowedNodes...)
	if goal.Route != nil && goal.Route.Node != "" {
		names = append(names, goal.Route.Node)
	}
	for _, name := range names {
		world.Nodes[name] = &control.Node{ID: name, Healthy: true, Capacity: room}
	}
	scenario := control.Scenario{Goal: goal, World: world}
	return scenario.NormalizeAndValidate()
}

func loadScenario(path string) (*control.Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read scenario: %w", err)
	}
	var scenario control.Scenario
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&scenario); err != nil {
		return nil, fmt.Errorf("decode scenario: %w", err)
	}
	if err := scenario.NormalizeAndValidate(); err != nil {
		return nil, fmt.Errorf("validate scenario: %w", err)
	}
	return &scenario, nil
}

// loadInventory reads what a server starts from: its nodes, and the goal in the
// same file if there is one. Without a goal it is still an inventory, and goals
// are submitted later.
func loadInventory(path string) (control.World, *control.Goal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return control.World{}, nil, fmt.Errorf("read inventory: %w", err)
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return control.World{}, nil, fmt.Errorf("decode inventory: %w", err)
	}
	if _, ok := parts["goal"]; ok {
		scenario, err := loadScenario(path)
		if err != nil {
			return control.World{}, nil, err
		}
		return scenario.World, &scenario.Goal, nil
	}
	var inventory struct {
		World control.World `json:"world"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&inventory); err != nil {
		return control.World{}, nil, fmt.Errorf("decode inventory: %w", err)
	}
	if err := inventory.World.NormalizeAndValidate(); err != nil {
		return control.World{}, nil, fmt.Errorf("validate inventory: %w", err)
	}
	return inventory.World, nil, nil
}
