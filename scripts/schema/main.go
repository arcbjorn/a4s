// Command schema writes what a goal can say, from the types that read it: a JSON Schema for
// editors, and a reference for people. What it says about a field is the comment in the code,
// so the three cannot drift apart. A field without a comment is an error.
//
//	go run ./scripts/schema          writes docs/goal.schema.json and docs/goal-reference.md
//	go run ./scripts/schema -check   fails if they are not what it would write
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
)

const (
	schemaFile    = "docs/goal.schema.json"
	referenceFile = "docs/goal-reference.md"
	address       = "https://raw.githubusercontent.com/arcbjorn/a4s/master/docs/goal.schema.json"
)

func main() {
	check := flag.Bool("check", false, "compare, and write nothing")
	flag.Parse()
	files, err := generate("control")
	if err == nil {
		for _, name := range []string{schemaFile, referenceFile} {
			if *check {
				if present, readErr := os.ReadFile(name); readErr != nil || !bytes.Equal(present, files[name]) {
					err = fmt.Errorf("%s is not what the code says; run: go run ./scripts/schema", name)
				}
			} else if err = os.WriteFile(name, files[name], 0o644); err != nil {
				break
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "schema:", err)
		os.Exit(1)
	}
}

// choices are the values of fields that take only some. The rest of what is checked, such as
// how a name may look, is for a4s validate.
var choices = map[string][]string{
	"Goal.api_version":       {control.APIVersion},
	"RouteSpec.exposure":     {"tailnet", "public"},
	"WorkloadSpec.node_loss": {control.NodeLossReplace, control.NodeLossWait},
	"ContainerGroup.replace": {control.ReplaceStartFirst, control.ReplaceStopFirst},
	"Schedule.concurrency":   {string(control.ConcurrencyForbid), string(control.ConcurrencyReplace)},
	"ProbeSpec.kind":         {control.ProbeTCP, control.ProbeHTTP, control.ProbeExec, control.ProbeProcess},
}

// required are the fields without which nothing is accepted. Others depend on each other.
var required = map[string][]string{
	"Goal":         {"api_version", "id", "objective", "workload"},
	"WorkloadSpec": {"name"},
	"RouteSpec":    {"host", "port", "exposure"},
	"Resources":    {"cpu_millis", "memory_mb"},
}

// field is one entry of an object, as JSON has it.
type field struct {
	name, about string
	t           reflect.Type
}

type generator struct {
	comments map[string]map[string]string // by type and Go name of the field
	abouts   map[string]string            // by type
	names    []string                     // the objects, in the order they are met
	objects  map[string][]field
	missing  []string
}

func generate(directory string) (map[string][]byte, error) {
	g := &generator{objects: map[string][]field{}}
	if err := g.readComments(directory); err != nil {
		return nil, err
	}
	g.object(reflect.TypeFor[control.Goal]())
	if len(g.missing) > 0 {
		return nil, fmt.Errorf("these fields have no comment that says what they are:\n  %s", strings.Join(g.missing, "\n  "))
	}
	schema, err := g.schema()
	if err != nil {
		return nil, err
	}
	return map[string][]byte{schemaFile: schema, referenceFile: g.reference()}, nil
}

func (g *generator) readComments(directory string) error {
	g.comments, g.abouts = map[string]map[string]string{}, map[string]string{}
	files, err := filepath.Glob(filepath.Join(directory, "*.go"))
	if err != nil {
		return err
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		for _, declaration := range parsed.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range general.Specs {
				named, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				shape, ok := named.Type.(*ast.StructType)
				if !ok {
					continue
				}
				if about := cmp.Or(named.Doc, general.Doc); about != nil {
					g.abouts[named.Name.Name] = about.Text()
				}
				fields := map[string]string{}
				for _, each := range shape.Fields.List {
					for _, name := range each.Names {
						fields[name.Name] = cmp.Or(each.Doc.Text(), each.Comment.Text())
					}
				}
				g.comments[named.Name.Name] = fields
			}
		}
	}
	return nil
}

// element is what a type holds, without how many of it.
func element(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || t.Kind() == reflect.Slice && t != reflect.TypeFor[json.RawMessage]() {
		t = t.Elem()
	}
	return t
}

func plain(t reflect.Type) bool {
	return t.Kind() != reflect.Struct || t == reflect.TypeFor[time.Time]()
}

func (g *generator) object(t reflect.Type) {
	if plain(t) || g.objects[t.Name()] != nil {
		return
	}
	g.names = append(g.names, t.Name())
	g.objects[t.Name()] = []field{}
	fields := g.fields(t)
	g.objects[t.Name()] = fields
	for _, each := range fields {
		g.object(element(each.t))
	}
}

func (g *generator) fields(t reflect.Type) []field {
	var fields []field
	json := map[string]string{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		json[t.Field(i).Name] = name
	}
	for i := range t.NumField() {
		each := t.Field(i)
		name := json[each.Name]
		switch {
		case each.Anonymous && name == "":
			fields = append(fields, g.fields(each.Type)...)
		case name == "-" || !each.IsExported():
		default:
			about := said(g.comments[t.Name()][each.Name], json)
			if about == "" {
				g.missing = append(g.missing, t.Name()+"."+each.Name)
			}
			fields = append(fields, field{name: name, about: about, t: each.Type})
		}
	}
	return fields
}

var word = regexp.MustCompile(`\b[A-Z][A-Za-z]*\b`)

// pointer is where a comment sends whoever reads the code on to another part of it.
var pointer = regexp.MustCompile(`,? [Ss]ee (?:[A-Z][A-Za-z.]*[A-Za-z]|[a-z_]+\.go)\b\.?`)

// said is the first paragraph of a comment, with the names that a goal has for the fields.
func said(comment string, names map[string]string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(comment), "\n\n")
	first = strings.Join(strings.Fields(first), " ")
	first = strings.ReplaceAll(pointer.ReplaceAllString(first, "."), "..", ".")
	return word.ReplaceAllStringFunc(first, func(name string) string {
		if known := names[name]; known != "" && known != "-" && name != "Kubernetes" {
			return "`" + known + "`"
		}
		return name
	})
}

type object = map[string]any

func (g *generator) schema() ([]byte, error) {
	definitions := object{}
	for _, name := range g.names {
		properties := object{}
		for _, each := range g.objects[name] {
			value := valueOf(each.t)
			if allowed := choices[name+"."+each.name]; allowed != nil {
				value["enum"] = allowed
			}
			if _, refers := value["$ref"]; refers {
				value = object{"allOf": []any{value}}
			}
			value["description"] = strings.ReplaceAll(each.about, "`", "")
			properties[each.name] = value
		}
		definition := object{"type": "object", "additionalProperties": false, "properties": properties}
		if needs := required[name]; needs != nil {
			definition["required"] = needs
		}
		definitions[name] = definition
	}
	definitions["Goal"].(object)["properties"].(object)["$schema"] = object{"type": "string", "description": "URL of this schema, for editors."}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	err := encoder.Encode(object{
		"$schema": "https://json-schema.org/draft/2020-12/schema", "$id": address,
		"title": "a4s goal", "description": "A goal of a4s, API version " + control.APIVersion + ".",
		"$ref": "#/$defs/Goal", "$defs": definitions,
	})
	return out.Bytes(), err
}

func valueOf(t reflect.Type) object {
	switch {
	case t == reflect.TypeFor[json.RawMessage]():
		return object{}
	case t == reflect.TypeFor[time.Time]():
		return object{"type": "string", "format": "date-time"}
	case t == reflect.TypeFor[control.Duration]():
		return object{"type": "string", "examples": []string{"90s", "15m", "36h"}}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return valueOf(t.Elem())
	case reflect.Slice:
		return object{"type": "array", "items": valueOf(t.Elem())}
	case reflect.Map:
		return object{"type": "object", "additionalProperties": valueOf(t.Elem())}
	case reflect.Struct:
		return object{"$ref": "#/$defs/" + t.Name()}
	case reflect.Bool:
		return object{"type": "boolean"}
	case reflect.String:
		return object{"type": "string"}
	case reflect.Float32, reflect.Float64:
		return object{"type": "number"}
	default:
		return object{"type": "integer"}
	}
}

func (g *generator) reference() []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, `# Goal reference

All fields of a goal, API `+"`%s`"+`. The [control protocol](control-protocol.md) describes how the fields work
together. The [examples](../examples) contain complete goals.

a4s rejects a goal with an unknown field. To complete and check goals in an editor, refer to the
[JSON Schema](goal.schema.json):

`+"```json"+`
{"$schema": "%s"}
`+"```"+`

A field is optional unless its description says that it is required. A duration is a string such as `+"`90s`, `15m` or `36h`"+`.

This page is generated from the Go types in `+"`control/`"+`. To change it, edit their comments and run
`+"`go run ./scripts/schema`"+`.
`, control.APIVersion, address)
	for _, name := range g.names {
		fmt.Fprintf(&out, "\n## %s\n\n", name)
		if about := said(g.abouts[name], nil); about != "" {
			fmt.Fprintf(&out, "%s\n\n", about)
		}
		fmt.Fprint(&out, "| Field | Type | Description |\n| --- | --- | --- |\n")
		for _, each := range g.objects[name] {
			about := each.about
			if allowed := choices[name+"."+each.name]; len(allowed) > 0 {
				about += " One of `" + strings.Join(allowed, "`, `") + "`."
			}
			if slices.Contains(required[name], each.name) {
				about = "**Required.** " + about
			}
			fmt.Fprintf(&out, "| `%s` | %s | %s |\n", each.name, kindOf(each.t), strings.ReplaceAll(about, "|", "\\|"))
		}
	}
	return out.Bytes()
}

func kindOf(t reflect.Type) string {
	switch t {
	case reflect.TypeFor[json.RawMessage]():
		return "any"
	case reflect.TypeFor[time.Time]():
		return "time"
	case reflect.TypeFor[control.Duration]():
		return "duration"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return kindOf(t.Elem())
	case reflect.Slice:
		return "list of " + kindOf(t.Elem())
	case reflect.Map:
		return "map to " + kindOf(t.Elem())
	case reflect.Struct:
		return "[" + t.Name() + "](#" + strings.ToLower(t.Name()) + ")"
	case reflect.Bool, reflect.String:
		return t.Kind().String()
	case reflect.Float32, reflect.Float64:
		return "number"
	}
	return "integer"
}
