package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
)

// loadWorkloadPolicy reads what the server grants to single workloads. A file that cannot be
// read stops the server. Going on without it would refuse the workloads that depend on it one
// restart at a time.
func loadWorkloadPolicy(path string) (*control.WorkloadPolicy, error) {
	if path == "" {
		return nil, nil
	}
	policy := new(control.WorkloadPolicy)
	if err := readStrict(path, policy); err != nil {
		return nil, fmt.Errorf("workload policy: %w", err)
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("workload policy %s: %w", path, err)
	}
	return policy, nil
}

// loadCeiling reads what this node lets any container have, whatever the server grants.
func loadCeiling(path string) (a4snode.Ceiling, error) {
	var ceiling a4snode.Ceiling
	if path == "" {
		return ceiling, nil
	}
	if err := readStrict(path, &ceiling); err != nil {
		return ceiling, fmt.Errorf("container ceiling: %w", err)
	}
	if err := ceiling.Validate(); err != nil {
		return ceiling, fmt.Errorf("container ceiling %s: %w", path, err)
	}
	return ceiling, nil
}

// readStrict decodes a file and refuses what it does not know. A misspelled field in a file
// about permissions must not read as "nothing was said".
func readStrict(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode %s: there is something after the document", path)
	}
	return nil
}
