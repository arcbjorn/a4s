package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Reading JSON that a workload wrote.
//
// A request can have 32 MB, and what a decoder makes of it can have a hundred times that. So
// nothing here copies: a field is a name and the part of the request that is its value. The
// functions expect valid JSON, which json.Valid tells without taking any memory.

const (
	// Far more than any client sends.
	maxJSONFields  = 256
	maxJSONEntries = 4096
	maxJSONName    = 256
)

type jsonField struct {
	name  string
	value []byte
}

func skipSpace(raw []byte, at int) int {
	for at < len(raw) && (raw[at] == ' ' || raw[at] == '\t' || raw[at] == '\n' || raw[at] == '\r') {
		at++
	}
	return at
}

// skipString returns where the string that begins here ends.
func skipString(raw []byte, at int) int {
	for at++; at < len(raw); at++ {
		switch raw[at] {
		case '\\':
			at++
		case '"':
			return at + 1
		}
	}
	return len(raw)
}

// skipValue returns where the value that begins here ends.
func skipValue(raw []byte, at int) int {
	for depth := 0; at < len(raw); {
		switch raw[at] {
		case '"':
			at = skipString(raw, at)
		case '{', '[':
			depth++
			at++
		case '}', ']':
			if depth == 0 {
				return at
			}
			depth--
			at++
		case ',', ' ', '\t', '\n', '\r':
			if depth == 0 {
				return at
			}
			at++
			continue
		default:
			at++
			continue
		}
		if depth == 0 {
			return at
		}
	}
	return at
}

// fieldsOf returns the fields of an object. A name that is there twice is refused: whoever
// reads it next might take the other one.
func fieldsOf(raw []byte) ([]jsonField, error) {
	at := skipSpace(raw, 0)
	if at == len(raw) || raw[at] != '{' {
		return nil, errors.New("not a JSON object")
	}
	var fields []jsonField
	seen := make(map[string]bool)
	for at = skipSpace(raw, at+1); at < len(raw) && raw[at] == '"'; at = skipSpace(raw, at) {
		end := skipString(raw, at)
		if end-at > maxJSONName {
			return nil, errors.New("a field has a name that is too long")
		}
		var name string
		if err := json.Unmarshal(raw[at:end], &name); err != nil {
			return nil, errors.New("a field has a name that cannot be read")
		}
		if seen[name] {
			return nil, fmt.Errorf("the field %q is there twice", name)
		}
		if seen[name] = true; len(seen) > maxJSONFields {
			return nil, fmt.Errorf("an object has more than %d fields", maxJSONFields)
		}
		at = skipSpace(raw, skipSpace(raw, end)+1) // the colon
		end = skipValue(raw, at)
		fields = append(fields, jsonField{name, raw[at:end]})
		if at = skipSpace(raw, end); at < len(raw) && raw[at] == ',' {
			at++
		}
	}
	return fields, nil
}

// entriesOf returns the entries of a list.
func entriesOf(raw []byte) ([][]byte, error) {
	at := skipSpace(raw, 0)
	if at == len(raw) || raw[at] != '[' {
		return nil, errors.New("not a list")
	}
	var entries [][]byte
	for at = skipSpace(raw, at+1); at < len(raw) && raw[at] != ']'; at = skipSpace(raw, at) {
		if len(entries) == maxJSONEntries {
			return nil, fmt.Errorf("a list has more than %d entries", maxJSONEntries)
		}
		end := skipValue(raw, at)
		entries = append(entries, raw[at:end])
		if at = skipSpace(raw, end); at < len(raw) && raw[at] == ',' {
			at++
		}
	}
	return entries, nil
}

func isNull(raw []byte) bool { return len(raw) == 0 || bytes.Equal(raw, []byte("null")) }

// usageFinder finds the usage in an answer while it passes, and keeps nothing else of it. An
// answer has it at the top, and an event in the object that it is about.
type usageFinder struct {
	depth             int
	inString, escaped bool
	// wantsKey says that the next string at this depth is a name, and inKey that this one is.
	wantsKey, inKey bool
	key             []byte
	// parent is the name at the top that the present object belongs to.
	parent    string
	capturing int
	captured  []byte
	found     [][]byte
}

// maxUsage is far more than a report about usage has.
const maxUsage = 64 << 10

// usageParents are the objects in an event that have a usage of their own.
var usageParents = map[string]bool{"message": true, "response": true, "x_groq": true}

func (f *usageFinder) Write(data []byte) (int, error) {
	for _, b := range data {
		f.next(b)
	}
	return len(data), nil
}

func (f *usageFinder) next(b byte) {
	if f.capturing > 0 && !f.inString && f.depth == f.capturing && (b == ',' || b == '}') {
		f.found = append(f.found, f.captured)
		f.capturing, f.captured = 0, nil
	}
	if f.capturing > 0 {
		if f.captured = append(f.captured, b); len(f.captured) > maxUsage {
			f.capturing, f.captured = 0, nil
		}
	}
	if f.inString {
		switch {
		case f.escaped:
			f.escaped = false
		case b == '\\':
			f.escaped = true
		case b == '"':
			f.inString, f.inKey = false, false
			return
		}
		if f.inKey && len(f.key) < maxJSONName {
			f.key = append(f.key, b)
		}
		return
	}
	switch b {
	case '"':
		f.inString = true
		if f.wantsKey && f.depth <= 2 {
			f.inKey, f.wantsKey, f.key = true, false, f.key[:0]
		}
	case '{', '[':
		if f.depth == 1 {
			f.parent = string(f.key)
		}
		f.depth++
		f.wantsKey = b == '{'
	case '}', ']':
		f.depth--
		f.wantsKey = false
	case ',':
		f.wantsKey = f.depth == 1 || f.depth == 2 && usageParents[f.parent]
	case ':':
		if f.capturing == 0 && len(f.found) < 8 && string(f.key) == "usage" && (f.depth == 1 || f.depth == 2 && usageParents[f.parent]) {
			f.capturing, f.captured = f.depth, make([]byte, 0, 256)
		}
	}
}

// usage returns what was found last.
func (f *usageFinder) usage() *reportedUsage {
	for i := len(f.found) - 1; i >= 0; i-- {
		var usage *reportedUsage
		if json.Unmarshal(f.found[i], &usage) == nil && usage != nil {
			return usage
		}
	}
	return nil
}
