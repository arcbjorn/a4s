// Command replay finds out whether a build still reads what the release before it wrote.
// scripts/check-replay.sh runs it with the sources of both.
//
//	replay write EVENTLOG DIRECTORY...    a history with the goals in these directories
//	replay shape                          every field of an event, in the order it is written
//	replay compare BEFORE AFTER           two of those: what was written before must stay
//
// A history is checked by encoding every event again. So a change of how something is
// written, such as leaving out a field that is empty, makes histories unreadable that were
// written before it, and no test of one build alone can show that.
package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/source"
)

func main() {
	err := fmt.Errorf("say write, shape or compare")
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "write":
			err = write(os.Args[2:])
		case "shape":
			shape("event", reflect.TypeFor[control.Event](), nil)
			err = nil
		case "compare":
			err = compare(os.Args[2:])
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "replay:", err)
		os.Exit(1)
	}
}

// shape prints the fields of a type as they are encoded: path, options and kind.
func shape(path string, t reflect.Type, above []reflect.Type) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	marshaler := reflect.TypeFor[json.Marshaler]()
	if t.Kind() != reflect.Struct || slices.Contains(above, t) || t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
		return
	}
	above = append(slices.Clone(above), t)
	for i := range t.NumField() {
		field := t.Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch {
		case field.Anonymous && name == "":
			shape(path, field.Type, above)
		case !field.IsExported() || name == "-":
		default:
			if name == "" {
				name = field.Name
			}
			fmt.Printf("%s.%s %s %s\n", path, name, cmp.Or(options, "always"), kindOf(field.Type))
			shape(path+"."+name, field.Type, above)
		}
	}
}

// kindOf is what a value looks like in JSON. A type may get another name.
func kindOf(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Pointer:
		return "*" + kindOf(t.Elem())
	case reflect.Slice, reflect.Array:
		return "[]" + kindOf(t.Elem())
	case reflect.Map:
		return "map." + kindOf(t.Elem())
	}
	return t.Kind().String()
}

// compare checks that every field that was written before is written the same, in the same
// order, and that those in between are left out when they are empty.
func compare(files []string) error {
	if len(files) != 2 {
		return fmt.Errorf("compare needs two files")
	}
	var fields [2][]string
	for i, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		fields[i] = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	before, after := fields[0], fields[1]
	if len(before) < 100 {
		return fmt.Errorf("only %d fields were found in the release before", len(before))
	}
	known := make(map[string]bool, len(before))
	for _, field := range before {
		known[strings.Fields(field)[0]] = true
	}
	var wrong []string
	for _, field := range after {
		if len(before) > 0 && field == before[0] {
			before = before[1:]
			continue
		}
		// What is part of something new is only written with it.
		path, options := strings.Fields(field)[0], strings.Fields(field)[1]
		part := path[:strings.LastIndex(path, ".")]
		if !strings.HasPrefix(options, "omit") && (part == "event" || known[part]) {
			wrong = append(wrong, field)
		}
	}
	if len(before) > 0 {
		return fmt.Errorf("a field is gone, was moved, or is written in another way: %s", before[0])
	}
	if len(wrong) > 0 {
		return fmt.Errorf("new fields have to be left out when they are empty: %s", strings.Join(wrong, "; "))
	}
	fmt.Println(len(fields[0]), "fields are written as before, and", len(after)-len(fields[0]), "are new")
	return nil
}

func write(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("name the new event log, and directories with goals")
	}
	if _, err := os.Stat(args[0]); !os.IsNotExist(err) {
		return fmt.Errorf("%s has to be new", args[0])
	}
	log, err := eventlog.Open(args[0])
	if err != nil {
		return err
	}
	defer log.Close()
	at := time.Unix(1700000000, 0).UTC()
	add := func(goal control.Goal, kind string) error {
		at = at.Add(time.Minute)
		event := control.Event{At: at, Actor: "test", Type: control.EventGoalSubmitted, GoalID: goal.ID, Message: kind, Goal: &goal}
		_, err := log.AppendNext(event)
		return err
	}
	count := 0
	for _, directory := range args[1:] {
		err := filepath.WalkDir(directory, func(name string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !source.IsGoalDocument(name) {
				return err
			}
			raw, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			// An example is a goal, or a scenario with one in it.
			var scenario struct {
				Goal json.RawMessage `json:"goal"`
			}
			if json.Unmarshal(raw, &scenario) == nil && len(scenario.Goal) > 0 {
				raw = scenario.Goal
			}
			goal, err := source.DecodeGoal(raw)
			if err != nil {
				return nil // written for another version, or something else than a goal
			}
			count++
			return add(goal, filepath.Base(name))
		})
		if err != nil {
			return err
		}
	}
	// What no example says: every form that is mostly empty, which is where encodings differ.
	image := "registry.example.com/job@sha256:" + strings.Repeat("0", 64)
	for index, schedule := range []*control.Schedule{
		{Cron: "0 2 * * *"}, {After: "copy"}, {After: "copy", Protects: []string{"db"}, Retries: 2, Deadline: control.Duration(time.Hour)},
	} {
		name := fmt.Sprintf("job-%d", index)
		count++
		if err := add(control.Goal{APIVersion: control.APIVersion, ID: name, Objective: "Run it.", Workload: control.WorkloadSpec{
			Name: name, Image: image, Replicas: 1, Schedule: schedule, Resources: control.Resources{CPUMillis: 50, MemoryMB: 64}}}, name); err != nil {
			return err
		}
	}
	fmt.Println(count, "goals are in", args[0])
	return nil
}
