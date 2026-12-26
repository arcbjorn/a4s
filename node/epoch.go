package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// ControllerEpochs remembers the latest controller that this node has served.
//
// A controller that was lost and restored elsewhere has a successor with the same
// key, the same history and the same nodes. If the first one comes back, nothing it
// could prove tells the two apart, except that the successor has started a new epoch.
// The node is where that has to be remembered, because the node is what both of
// them want to change.
type ControllerEpochs struct {
	path string

	mu   sync.Mutex
	last controllerRecord
}

type controllerRecord struct {
	Epoch string    `json:"epoch"`
	KeyID string    `json:"key_id,omitempty"`
	Since time.Time `json:"since"`
}

// OpenControllerEpochs reads what a node remembers. A damaged file is an error and
// not a fresh start: forgetting would let a replaced controller back in.
func OpenControllerEpochs(path string) (*ControllerEpochs, error) {
	epochs := &ControllerEpochs{path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return epochs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read controller epoch: %w", err)
	}
	if err := json.Unmarshal(raw, &epochs.last); err != nil {
		return nil, fmt.Errorf("decode controller epoch %s: %w", path, err)
	}
	return epochs, nil
}

// Latest returns the epoch of the latest controller served, and nothing for none.
func (e *ControllerEpochs) Latest() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.last.Epoch
}

// Advance records a later controller before anything it asks for is done.
func (e *ControllerEpochs) Advance(epoch, keyID string, at time.Time) error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if epoch == e.last.Epoch {
		return nil
	}
	if control.Outranks(e.last.Epoch, epoch) {
		return fmt.Errorf("this node has served controller epoch %q since", e.last.Epoch)
	}
	record := controllerRecord{Epoch: epoch, KeyID: keyID, Since: at.UTC()}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode controller epoch: %w", err)
	}
	if err := writeAtomic(e.path, append(raw, '\n')); err != nil {
		return fmt.Errorf("remember controller epoch %q: %w", epoch, err)
	}
	e.last = record
	return nil
}
