package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWhatIsInDocsIsWhatTheCodeSays(t *testing.T) {
	t.Chdir("../..")
	files, err := generate("control")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is old; run: go run ./scripts/schema (%v)", name, err)
		}
	}
}

// The schema is for editors, and must not mark what a server takes.
func TestExamplesFollowTheSchema(t *testing.T) {
	t.Chdir("../..")
	raw, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob("examples/*.json")
	if err != nil {
		t.Fatal(err)
	}
	goals := 0
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		if inner, ok := document["goal"].(map[string]any); ok {
			document = inner
		}
		if document["api_version"] == nil {
			continue
		}
		goals++
		for _, problem := range follow(schema.Defs, schema.Defs["Goal"], document, "") {
			t.Errorf("%s: %s", name, problem)
		}
	}
	if goals < 5 {
		t.Errorf("only %d examples have a goal", goals)
	}
	broken := map[string]any{"api_version": "a4s.io/v1alpha1", "id": 5, "objective": "x", "wrkload": map[string]any{},
		"route": map[string]any{"host": "a", "port": 443.0, "exposure": "everybody"}}
	if got := follow(schema.Defs, schema.Defs["Goal"], broken, ""); len(got) != 4 {
		t.Errorf("it finds %d mistakes of 4: %q", len(got), got)
	}
}

// follow knows as much of JSON Schema as this one uses.
func follow(defs map[string]map[string]any, schema map[string]any, value any, at string) []string {
	var wrong []string
	if refers, ok := schema["$ref"].(string); ok {
		return follow(defs, defs[strings.TrimPrefix(refers, "#/$defs/")], value, at)
	}
	if all, ok := schema["allOf"].([]any); ok {
		return follow(defs, all[0].(map[string]any), value, at)
	}
	if allowed, ok := schema["enum"].([]any); ok && !slices.Contains(allowed, value) {
		wrong = append(wrong, fmt.Sprintf("%s is %v", at, value))
	}
	kinds := map[string]string{"string": "string", "integer": "float64", "number": "float64", "boolean": "bool", "array": "[]interface {}", "object": "map[string]interface {}"}
	kind, _ := schema["type"].(string)
	if kind == "" {
		return wrong
	}
	if got := fmt.Sprintf("%T", value); got != kinds[kind] {
		return append(wrong, fmt.Sprintf("%s is a %s and not a %s", at, got, kind))
	}
	switch value := value.(type) {
	case []any:
		for i, each := range value {
			wrong = append(wrong, follow(defs, schema["items"].(map[string]any), each, fmt.Sprintf("%s[%d]", at, i))...)
		}
	case map[string]any:
		known, _ := schema["properties"].(map[string]any)
		for name, each := range value {
			inner, ok := known[name].(map[string]any)
			if !ok {
				inner, ok = schema["additionalProperties"].(map[string]any)
			}
			if !ok {
				wrong = append(wrong, at+"."+name+" is not known")
				continue
			}
			wrong = append(wrong, follow(defs, inner, each, at+"."+name)...)
		}
		needed, _ := schema["required"].([]any)
		for _, name := range needed {
			if _, there := value[name.(string)]; !there {
				wrong = append(wrong, fmt.Sprintf("%s has no %s", at, name))
			}
		}
	}
	return wrong
}
