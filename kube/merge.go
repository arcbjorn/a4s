package kube

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/arcbjorn/a4s/control"
)

// Goals are compared and merged as the documents they are written as. A list whose entries
// have a name is one of named things, whatever their order.
var keyed = map[string]string{
	"containers": "name", "init": "name", "env": "name", "volumes": "name", "secrets": "name", "configs": "name",
	"scratch": "name", "host_paths": "name", "ports": "port", "mounts": "path",
}

// sets are lists of which each entry counts for itself.
var sets = map[string]bool{"ingress": true, "egress": true, "readers": true, "aliases": true}

// tree is a goal as a document, without what a conversion keeps in it.
func tree(goal control.Goal) (map[string]any, error) {
	goal.Kubernetes = nil
	raw, err := json.Marshal(goal)
	if err != nil {
		return nil, err
	}
	var document map[string]any
	return document, json.Unmarshal(raw, &document)
}

func goalOf(document map[string]any) (control.Goal, error) {
	raw, err := json.Marshal(document)
	if err != nil {
		return control.Goal{}, err
	}
	return decodeGoal(raw)
}

// decodeGoal reads a goal strictly, as the server does.
func decodeGoal(raw []byte) (control.Goal, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var goal control.Goal
	if err := decoder.Decode(&goal); err != nil {
		return goal, fmt.Errorf("decode goal: %w", err)
	}
	if decoder.More() {
		return goal, fmt.Errorf("goal document has trailing content")
	}
	return goal, nil
}

// absent stands for a field that is not there.
type absent struct{}

func lookup(object map[string]any, key string) any {
	if value, there := object[key]; there {
		return value
	}
	return absent{}
}

// merger puts what has changed from base to theirs into ours.
type merger struct {
	// strict reports what both sides have changed. Otherwise their change counts, which is
	// right where ours differs from base only because base cannot say it.
	strict bool
	// clashes are the paths of what both have changed.
	clashes []string
}

func (m *merger) merge(path, field string, base, ours, theirs any) any {
	if reflect.DeepEqual(base, theirs) {
		return ours
	}
	if reflect.DeepEqual(base, ours) || reflect.DeepEqual(ours, theirs) {
		return theirs
	}
	mine, isObject := ours.(map[string]any)
	other, isObjectToo := theirs.(map[string]any)
	if isObject && isObjectToo {
		before, _ := base.(map[string]any)
		merged := make(map[string]any)
		names := make(map[string]bool)
		for name := range mine {
			names[name] = true
		}
		for name := range other {
			names[name] = true
		}
		for _, name := range sortedKeys(names) {
			value := m.merge(joinPath(path, name), name, lookup(before, name), lookup(mine, name), lookup(other, name))
			if _, gone := value.(absent); !gone {
				merged[name] = value
			}
		}
		return merged
	}
	// A list that is empty is not written, so nothing is an empty list here.
	list := func(value any) ([]any, bool) {
		if _, nothing := value.(absent); nothing {
			return nil, true
		}
		entries, is := value.([]any)
		return entries, is
	}
	was, wasList := list(base)
	is, isList := list(ours)
	will, willList := list(theirs)
	if wasList && isList && willList {
		var merged []any
		switch {
		case keyed[field] != "":
			merged = m.named(path, keyed[field], was, is, will)
		case sets[field]:
			merged = joined(was, is, will)
		}
		if keyed[field] != "" || sets[field] {
			if len(merged) == 0 {
				return absent{}
			}
			return merged
		}
	}
	m.clashes = append(m.clashes, path)
	if m.strict {
		return ours
	}
	return theirs
}

func entryKey(entry any, key string) string {
	object, _ := entry.(map[string]any)
	return fmt.Sprint(object[key])
}

func (m *merger) named(path, key string, base, ours, theirs []any) []any {
	find := func(list []any, name string) any {
		for _, entry := range list {
			if entryKey(entry, key) == name {
				return entry
			}
		}
		return absent{}
	}
	var names []string
	for _, entry := range slices.Concat(ours, theirs) {
		if name := entryKey(entry, key); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	var merged []any
	for _, name := range names {
		value := m.merge(fmt.Sprintf("%s[%s]", path, name), "", find(base, name), find(ours, name), find(theirs, name))
		if _, gone := value.(absent); !gone {
			merged = append(merged, value)
		}
	}
	return merged
}

func holds(list []any, entry any) bool {
	return slices.ContainsFunc(list, func(each any) bool { return reflect.DeepEqual(each, entry) })
}

func joined(base, ours, theirs []any) []any {
	var merged []any
	for _, entry := range ours {
		if !holds(base, entry) || holds(theirs, entry) {
			merged = append(merged, entry)
		}
	}
	for _, entry := range theirs {
		if !holds(base, entry) && !holds(merged, entry) {
			merged = append(merged, entry)
		}
	}
	return merged
}

// differences lists the paths where two documents say different things.
func differences(path, field string, a, b any) []string {
	if reflect.DeepEqual(a, b) {
		return nil
	}
	one, isObject := a.(map[string]any)
	other, isObjectToo := b.(map[string]any)
	if isObject && isObjectToo {
		var found []string
		names := make(map[string]bool)
		for name := range one {
			names[name] = true
		}
		for name := range other {
			names[name] = true
		}
		for _, name := range sortedKeys(names) {
			found = append(found, differences(joinPath(path, name), name, lookup(one, name), lookup(other, name))...)
		}
		return found
	}
	left, isList := a.([]any)
	right, isListToo := b.([]any)
	if isList && isListToo && (keyed[field] != "" || sets[field]) {
		if sets[field] {
			if len(left) == len(right) && !slices.ContainsFunc(left, func(entry any) bool { return !holds(right, entry) }) {
				return nil
			}
			return []string{path}
		}
		index := func(list []any) map[string]any {
			entries := make(map[string]any)
			for _, entry := range list {
				entries[entryKey(entry, keyed[field])] = entry
			}
			return entries
		}
		return differences(path, "", index(left), index(right))
	}
	return []string{path}
}
