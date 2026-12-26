package kube

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/arcbjorn/a4s/control"
)

// empties are fields of a goal that are always written, and say nothing when they are empty.
// In a workload with containers most of them are.
var empties = map[string]bool{"image": true, "port": true, "resources": true, "mount_path": true, "workload": true}

// Document writes a goal the way a person would: in the order of its fields and without the
// empty ones.
func Document(goal control.Goal) ([]byte, error) {
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	// Otherwise an & in an address is written as \u0026.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(goal); err != nil {
		return nil, fmt.Errorf("encode goal %q: %w", goal.ID, err)
	}
	brief, err := withoutEmpties(raw.Bytes())
	if err != nil {
		return nil, fmt.Errorf("encode goal %q: %w", goal.ID, err)
	}
	var text bytes.Buffer
	if err := json.Indent(&text, brief, "", "  "); err != nil {
		return nil, fmt.Errorf("encode goal %q: %w", goal.ID, err)
	}
	text.WriteByte('\n')
	return text.Bytes(), nil
}

func withoutEmpties(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' && raw[0] != '[' {
		return raw, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteByte(raw[0])
	for first := true; decoder.More(); {
		key := ""
		if raw[0] == '{' {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key = token.(string)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if key == "kubernetes" {
			// Those are the objects of somebody else, and stay as they are.
		} else if inner, err := withoutEmpties(value); err != nil {
			return nil, err
		} else {
			value = inner
		}
		if empties[key] && (string(value) == `""` || string(value) == "0" || string(value) == `{"cpu_millis":0,"memory_mb":0}`) {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		if raw[0] == '{' {
			name, err := json.Marshal(key)
			if err != nil {
				return nil, err
			}
			out.Write(name)
			out.WriteByte(':')
		}
		out.Write(value)
	}
	out.WriteByte(raw[0] + 2)
	return out.Bytes(), nil
}
