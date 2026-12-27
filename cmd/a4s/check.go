package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/source"
	"github.com/arcbjorn/a4s/update"
)

// finding is one thing that a check of goals has to say.
type finding struct {
	// Kind is "error" for what a server would refuse or could never do, and "disruptive"
	// for a change that takes something away.
	Kind    string `json:"kind"`
	Goal    string `json:"goal,omitempty"`
	File    string `json:"file,omitempty"`
	Message string `json:"message"`
}

func (f finding) String() string {
	return fmt.Sprintf("%s: %s: %s", f.Kind, cmp.Or(f.File, f.Goal), f.Message)
}

// goalFile is a goal and where it was read.
type goalFile struct {
	file string
	goal control.Goal
}

// check judges a directory of goals the way a server would, without one.
//
// It is for the pipeline of the repository the goals are kept in. A server refuses a bad
// goal as well, but one after the other and after the merge, and it cannot see that a
// goal has disappeared by mistake or that two of them do not fit together.
func (c *cli) check(args []string) error {
	flags := c.flagSet("check")
	directory := flags.String("goals", "", "directory of goal documents")
	inventoryPath := flags.String("inventory", "", "file with the node inventory")
	environmentName := flags.String("environment", string(control.Production), "environment of the control plane: production or test")
	workloadPolicy := flags.String("workload-policy", "", "workload policy file of the server")
	copies := flags.String("copies", "", "comma-separated workloads that need no backup, such as a backup store")
	against := flags.String("against", "", "directory with the previous goals, to report what a change removes")
	allow := flags.Bool("allow-disruptive", false, "do not fail if a change removes something")
	releaseFile := flags.String("git-release", "", "file with the wanted a4s release")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *directory == "" || *inventoryPath == "" {
		return fmt.Errorf("goals and inventory are required")
	}
	environment, err := control.ParseEnvironment(*environmentName)
	if err != nil {
		return err
	}
	world, _, err := loadInventory(*inventoryPath)
	if err != nil {
		return err
	}
	workloads, err := loadWorkloadPolicy(*workloadPolicy)
	if err != nil {
		return err
	}
	goals, findings, err := readGoals(*directory)
	if err != nil {
		return err
	}
	findings = append(findings, checkGoals(goals, world, environment, workloads, splitList(*copies))...)
	if *releaseFile != "" {
		raw, err := os.ReadFile(*releaseFile)
		if err != nil {
			return err
		}
		if _, err := update.ParseWanted(raw); err != nil {
			findings = append(findings, finding{Kind: "error", File: *releaseFile, Message: err.Error()})
		}
	}
	if *against != "" {
		before, _, err := readGoals(*against)
		if err != nil {
			return err
		}
		findings = append(findings, compareGoals(before, goals)...)
	}

	if *jsonOutput {
		if findings == nil {
			findings = []finding{}
		}
		encoder := json.NewEncoder(c.stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(findings); err != nil {
			return err
		}
	} else {
		for _, each := range findings {
			fmt.Fprintln(c.stdout, each)
		}
	}
	failed := 0
	for _, each := range findings {
		if each.Kind == "error" || !*allow {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d findings in %d goals have to be looked at", failed, len(findings), len(goals))
	}
	if !*jsonOutput {
		fmt.Fprintf(c.stdout, "%d goals are fine for %s\n", len(goals), environment)
	}
	return nil
}

func readGoals(directory string) ([]goalFile, []finding, error) {
	var goals []goalFile
	var findings []finding
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(directory, path)
		if err != nil || entry.IsDir() || !source.IsGoalDocument(name) {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		goal, err := source.DecodeGoal(raw)
		if err == nil {
			goal, err = goal.Inlined(beside(path))
		}
		if err != nil {
			findings = append(findings, finding{Kind: "error", File: name, Message: err.Error()})
			return nil
		}
		goals = append(goals, goalFile{name, goal})
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("read goals: %w", err)
	}
	return goals, findings, nil
}

// checkGoals finds what is wrong with goals, each by itself and all together.
func checkGoals(goals []goalFile, world control.World, environment control.Environment, workloads *control.WorkloadPolicy, copies []string) []finding {
	var findings []finding
	report := func(each goalFile, err error) {
		if err == nil {
			return
		}
		for _, line := range strings.Split(err.Error(), "\n") {
			findings = append(findings, finding{Kind: "error", Goal: each.goal.ID, File: each.file, Message: line})
		}
	}
	jobs, names := make(map[string]control.Goal), make(map[string]bool)
	for _, each := range goals {
		names[each.goal.Workload.Name] = true
		if each.goal.Workload.Schedule != nil {
			jobs[each.goal.Workload.Name] = each.goal
		}
	}
	protected := make(map[string]bool)
	for _, job := range jobs {
		for _, workload := range job.Workload.Schedule.Protects {
			protected[workload] = true
		}
	}
	var before []control.Goal
	ids := make(map[string]string)
	for _, each := range goals {
		goal := each.goal
		scenario := control.Scenario{Goal: goal.Clone(), World: world}
		report(each, scenario.NormalizeAndValidate())
		if other, taken := ids[goal.ID]; taken {
			report(each, fmt.Errorf("goal %q is also in %s", goal.ID, other))
		}
		ids[goal.ID] = each.file
		if goal.Updated != nil {
			report(each, errors.New("updated is kept by the server and cannot be submitted"))
		}
		report(each, workloads.Check(goal))
		report(each, control.CheckOwnership(goal, before))
		before = append(before, goal)
		if environment == control.Production {
			report(each, control.CheckProduction(goal, workloads))
		}
		for _, node := range goal.Constraints.AllowedNodes {
			if world.Nodes[node] == nil {
				report(each, fmt.Errorf("constraints.allowed_nodes names %q, which is not in the inventory", node))
			}
		}
		if route := goal.Route; route != nil && route.Node != "" && world.Nodes[route.Node] == nil {
			report(each, fmt.Errorf("route node %q is not in the inventory", route.Node))
		}
		report(each, checkChain(goal, jobs))
		if schedule := goal.Workload.Schedule; schedule != nil {
			for _, workload := range schedule.Protects {
				if !names[workload] {
					report(each, fmt.Errorf("schedule protects %q, and there is no such workload", workload))
				}
			}
		}
		if keepsData(goal) && !protected[goal.Workload.Name] && !slices.Contains(copies, goal.Workload.Name) && environment == control.Production {
			report(each, fmt.Errorf("workload %q keeps data, and no job has it in schedule.protects", goal.Workload.Name))
		}
	}
	return append(findings, checkRoom(goals, world)...)
}

// checkChain follows schedule.after back to a job that goes by the clock.
func checkChain(goal control.Goal, jobs map[string]control.Goal) error {
	seen := make(map[string]bool)
	for at := goal; at.Workload.Schedule != nil && at.Workload.Schedule.After != ""; {
		if seen[at.Workload.Name] {
			return fmt.Errorf("job %q follows itself in the end, so none of them ever runs", goal.Workload.Name)
		}
		seen[at.Workload.Name] = true
		next, known := jobs[at.Workload.Schedule.After]
		if !known {
			return fmt.Errorf("schedule after %q, and there is no such job", at.Workload.Schedule.After)
		}
		at = next
	}
	return nil
}

// keepsData reports whether a service has a volume of its own. What a job writes into one
// is a copy or a cache, and its next run makes it again.
func keepsData(goal control.Goal) bool {
	return goal.Workload.Schedule == nil && slices.ContainsFunc(goal.Workload.Volumes, func(ref control.VolumeRef) bool { return !ref.Shared })
}

// checkRoom adds up what the goals want on every node that some of them are bound to, and
// in all. Jobs do not run at the same time as a rule, so the largest of them counts.
func checkRoom(goals []goalFile, world control.World) []finding {
	var findings []finding
	check := func(name string, capacity control.Resources, wanted []control.Goal) {
		var services, job control.Resources
		for _, goal := range wanted {
			for range goal.Workload.Replicas {
				if goal.Workload.Schedule == nil {
					services = services.Add(goal.Workload.Resources)
				}
			}
			if goal.Workload.Schedule != nil {
				job.CPUMillis = max(job.CPUMillis, goal.Workload.Resources.CPUMillis*goal.Workload.Replicas)
				job.MemoryMB = max(job.MemoryMB, goal.Workload.Resources.MemoryMB*goal.Workload.Replicas)
			}
		}
		if total := services.Add(job); !total.Fits(capacity) {
			findings = append(findings, finding{Kind: "error", Goal: name, Message: fmt.Sprintf(
				"the goals want %d millicores and %d MB there, and it has %d and %d",
				total.CPUMillis, total.MemoryMB, capacity.CPUMillis, capacity.MemoryMB)})
		}
	}
	services := make([]control.Goal, 0, len(goals))
	for _, each := range goals {
		// A job gives its GPU back, so whether it finds one is known when it is due.
		if each.goal.Workload.Schedule == nil {
			services = append(services, each.goal)
		} else if err := control.PlaceGPUs(world, []control.Goal{each.goal}); err != nil {
			findings = append(findings, finding{Kind: "error", Goal: each.goal.ID, Message: err.Error()})
		}
	}
	if err := control.PlaceGPUs(world, services); err != nil {
		findings = append(findings, finding{Kind: "error", Goal: "all", Message: err.Error()})
	}
	var all []control.Goal
	bound := make(map[string][]control.Goal)
	for _, each := range goals {
		all = append(all, each.goal.Sized(world))
		nodes, one := each.goal.Constraints.AllowedNodes, each.goal.Effective()
		if placement := one.Workload.Placement; placement != nil && placement.EveryNode {
			// Each of its nodes has one.
			nodes = control.NodesFor(each.goal, world)
		} else if len(nodes) != 1 {
			continue
		}
		for _, node := range nodes {
			bound[node] = append(bound[node], one)
		}
	}
	var total control.Resources
	for _, node := range world.Nodes {
		total = total.Add(node.Capacity)
	}
	for _, id := range slices.Sorted(maps.Keys(bound)) {
		if node := world.Nodes[id]; node != nil {
			check("node "+id, node.Capacity, bound[id])
		}
	}
	check("all nodes", total, all)
	return findings
}

// compareGoals finds what a change of the goals takes away from what runs.
func compareGoals(before, after []goalFile) []finding {
	var findings []finding
	report := func(each goalFile, format string, values ...any) {
		findings = append(findings, finding{Kind: "disruptive", Goal: each.goal.ID, File: each.file, Message: fmt.Sprintf(format, values...)})
	}
	byID, byWorkload := make(map[string]goalFile), make(map[string]goalFile)
	for _, each := range after {
		byID[each.goal.ID], byWorkload[each.goal.Workload.Name] = each, each
	}
	for _, old := range before {
		now, stays := byID[old.goal.ID]
		if !stays {
			if renamed, ok := byWorkload[old.goal.Workload.Name]; ok {
				report(old, "goal %q is now %q, so workload %q is taken away and started again",
					old.goal.ID, renamed.goal.ID, old.goal.Workload.Name)
				continue
			}
			report(old, "goal %q is gone, and what it runs is taken away", old.goal.ID)
			continue
		}
		if now.goal.Workload.Name != old.goal.Workload.Name {
			report(now, "workload %q is now %q; the old one is left running by nobody", old.goal.Workload.Name, now.goal.Workload.Name)
		}
		volumes := make(map[string]bool)
		for _, ref := range now.goal.Workload.Volumes {
			volumes[ref.Name] = true
		}
		for _, ref := range old.goal.Workload.Volumes {
			if !ref.Shared && !volumes[ref.Name] {
				report(now, "volume %q is not mounted any more", ref.Name)
			}
		}
		if keepsData(old.goal) && !slices.Equal(old.goal.Constraints.AllowedNodes, now.goal.Constraints.AllowedNodes) {
			report(now, "it keeps data and may run on %v instead of %v; data does not move along",
				now.goal.Constraints.AllowedNodes, old.goal.Constraints.AllowedNodes)
		}
		if (old.goal.Workload.Schedule == nil) != (now.goal.Workload.Schedule == nil) {
			report(now, "a service becomes a job, or a job a service, and what runs is taken away")
		}
		if len(old.goal.Workload.Init) > 0 && !reflect.DeepEqual(old.goal.Workload.Init, now.goal.Workload.Init) {
			report(now, "its init steps are others now, so each of them runs again, a migration as well")
		}
		if old.goal.Route == nil {
			continue
		}
		var hosts []string
		if now.goal.Route != nil {
			hosts = append([]string{now.goal.Route.Host}, now.goal.Route.Aliases...)
			if old.goal.Route.Login != nil && now.goal.Route.Login == nil {
				report(now, "route %q no longer asks for a password", now.goal.Route.Key())
			}
		}
		for _, host := range append([]string{old.goal.Route.Host}, old.goal.Route.Aliases...) {
			if !slices.Contains(hosts, host) {
				report(now, "host %q is no longer served", host)
			}
		}
		if now.goal.Route != nil && old.goal.Route.Path != now.goal.Route.Path {
			report(now, "path %q of host %q is no longer served", old.goal.Route.Path, old.goal.Route.Host)
		}
	}
	return findings
}
