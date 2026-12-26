package node

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Init steps on this node.
//
// A step may be one that must not run twice, so its attempts are kept in a journal that is
// on disk before anything happens. "starting" means that the process may exist from now on.
// If this program ends right after that, or the machine loses its power, the journal says
// that the attempt was made, and nothing here makes it again. What became of it is read
// from the container, for as long as that is there to be read.

// StepState is how far one attempt has come.
type StepState string

const (
	stepStarting StepState = "starting"
	stepStarted  StepState = "started"
	stepExited   StepState = "exited"
	// stepLost means that the process is gone and left nothing to tell the end by.
	stepLost StepState = "lost"
)

// StepRecord is one attempt in the journal.
type StepRecord struct {
	UID        string    `json:"uid"`
	Allocation string    `json:"allocation"`
	Step       string    `json:"step"`
	Attempt    int       `json:"attempt"`
	State      StepState `json:"state"`
	At         time.Time `json:"at"`
	ExitCode   int       `json:"exit_code,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	// Spec identifies the step as it was then. A goal can change its steps and keep their
	// names.
	Spec string `json:"spec,omitempty"`
}

func (r StepRecord) key() string { return control.InitSubject(r.UID, r.Step, r.Attempt) }

// StepJournal is the durable list of attempts.
type StepJournal struct {
	mu      sync.Mutex
	path    string
	records map[string]StepRecord
}

// OpenStepJournal reads the journal. One that cannot be read stops the node: starting
// without it would mean not knowing which migrations were already made.
func OpenStepJournal(path string) (*StepJournal, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("init journal path must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create init journal directory: %w", err)
	}
	journal := &StepJournal{path: path, records: make(map[string]StepRecord)}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return journal, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open init journal: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		var record StepRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return nil, fmt.Errorf("decode init journal line %d: %w", line, err)
		}
		if record.UID == "" || record.Step == "" || record.Attempt < 1 {
			return nil, fmt.Errorf("init journal line %d names no attempt", line)
		}
		journal.records[record.key()] = record
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read init journal: %w", err)
	}
	return journal, nil
}

// save replaces the file as a whole. The caller holds the lock.
func (j *StepJournal) save(records map[string]StepRecord) error {
	err := fsutil.WriteAtomic(j.path, 0o600, func(w io.Writer) error {
		for _, key := range slices.Sorted(maps.Keys(records)) {
			raw, err := json.Marshal(records[key])
			if err != nil {
				return err
			}
			if _, err := w.Write(append(raw, '\n')); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("write init journal: %w", err)
	}
	j.records = records
	return nil
}

// Put writes one attempt down and returns once it is on disk.
func (j *StepJournal) Put(record StepRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	records := maps.Clone(j.records)
	records[record.key()] = record
	return j.save(records)
}

// Drop takes back an attempt of which it is certain that no process was started.
func (j *StepJournal) Drop(record StepRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	records := maps.Clone(j.records)
	delete(records, record.key())
	return j.save(records)
}

// Get returns what is known about an attempt.
func (j *StepJournal) Get(uid, step string, attempt int) (StepRecord, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	record, known := j.records[control.InitSubject(uid, step, attempt)]
	return record, known
}

// Before returns the last attempt at a step that a copy made which had this slot before.
//
// A copy that is deleted takes its attempts along, so there is one only where the server
// does not know of that copy: its history was restored from before it was made.
func (j *StepJournal) Before(uid, allocation, step string) (StepRecord, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var last StepRecord
	found := false
	for _, record := range j.records {
		if record.Allocation == allocation && record.Step == step && record.UID != uid &&
			(!found || record.At.After(last.At) || record.At.Equal(last.At) && record.Attempt > last.Attempt) {
			last, found = record, true
		}
	}
	return last, found
}

// Adopt writes an attempt down for the copy that has the slot now, and drops what the one
// before had for that step.
func (j *StepJournal) Adopt(record StepRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	records := maps.Clone(j.records)
	maps.DeleteFunc(records, func(_ string, held StepRecord) bool {
		return held.Allocation == record.Allocation && held.Step == record.Step && held.UID != record.UID
	})
	records[record.key()] = record
	return j.save(records)
}

// Forget drops the attempts of a copy that is gone. The server does not have a copy deleted
// while the end of an attempt is open, so nothing is lost with them.
func (j *StepJournal) Forget(allocation string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	records := maps.Clone(j.records)
	maps.DeleteFunc(records, func(_ string, record StepRecord) bool { return record.Allocation == allocation })
	if len(records) == len(j.records) {
		return nil
	}
	return j.save(records)
}

// open lists the attempts that have not ended.
func (j *StepJournal) open() []StepRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	var records []StepRecord
	for _, key := range slices.Sorted(maps.Keys(j.records)) {
		if state := j.records[key].State; state == stepStarting || state == stepStarted {
			records = append(records, j.records[key])
		}
	}
	return records
}

// InitSteps runs the steps and finds out how they end.
type InitSteps struct {
	Runtime *ContainerRuntime
	Desired *DesiredState
	Journal *StepJournal
	Now     func() time.Time

	// mu keeps a look at a step from falling into the middle of its start. Until the
	// process exists a look finds none, and that is not the end of the step.
	mu sync.Mutex
}

// Start makes one attempt, unless it was made before.
//
// What the containers need is in place by now, because the caller sees to it the way it
// does for a start of the allocation.
func (s *InitSteps) Start(ctx context.Context, entry DesiredAllocation, attempt control.InitAttempt) (control.Evidence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.Group == nil || entry.UID == "" {
		return control.Evidence{}, fmt.Errorf("allocation %q has no init steps here", entry.ID)
	}
	step, declared := entry.Group.Step(attempt.Step)
	if !declared {
		return control.Evidence{}, fmt.Errorf("allocation %q has no init step %q", entry.ID, attempt.Step)
	}
	evidence := control.Evidence{
		Kind: control.EvidenceInitStarted, Target: entry.ID, Observed: map[string]string{},
	}
	control.ObserveInit(evidence.Observed, attempt)
	if _, made := s.Journal.Get(entry.UID, step.Name, attempt.Attempt); made {
		// The answer to an earlier request was lost. How the attempt went is for the
		// next look to say.
		evidence.Observed["already_started"] = "true"
		return evidence, nil
	}
	spec, err := stepSpec(step)
	if err != nil {
		return control.Evidence{}, err
	}
	if before, made := s.Journal.Before(entry.UID, entry.ID, step.Name); made && !entry.Running {
		switch {
		case before.Spec == spec:
			// The same step was made for the copy before, which the server does not know
			// about. How that went, or goes, is how it is for this one. Making it again
			// would be the second time.
			before.UID, before.Attempt = entry.UID, attempt.Attempt
			evidence.Observed["already_started"] = "true"
			return evidence, s.Journal.Adopt(before)
		case before.State == stepStarting || before.State == stepStarted:
			return control.Evidence{}, fmt.Errorf("init step %q of %q is still at work for copy %s, which the server does not know; it is left to end",
				step.Name, entry.ID, before.UID)
		}
	}
	if entry.Running {
		// Its containers were started, so its steps were over by then. A server asks for
		// them that was restored from an older backup and has just taken this copy over.
		// Running them beside the application would be the second time.
		evidence.Observed["already_started"] = "true"
		return evidence, s.Journal.Put(StepRecord{
			UID: entry.UID, Allocation: entry.ID, Step: step.Name, Attempt: attempt.Attempt, State: stepExited, At: s.now(),
			Reason: "the containers were started before, so this step was over",
		})
	}
	container, err := s.Runtime.groupSpec(entry, step.WorkloadContainer)
	if err != nil {
		return control.Evidence{}, fmt.Errorf("init step %q of %q: %w", step.Name, entry.ID, err)
	}
	// What an earlier attempt left has an exit code of its own, which must not be taken
	// for the one of this attempt.
	if _, err := s.Runtime.backend.Delete(ctx, container.ID); err != nil {
		return control.Evidence{}, fmt.Errorf("init step %q of %q: clear the attempt before: %w", step.Name, entry.ID, err)
	}
	record := StepRecord{
		UID: entry.UID, Allocation: entry.ID, Step: step.Name, Attempt: attempt.Attempt,
		State: stepStarting, At: s.now(), Spec: spec,
	}
	if err := s.Journal.Put(record); err != nil {
		return control.Evidence{}, err
	}
	if err := s.run(ctx, container); err != nil {
		// Most starts fail before there is a process, and those may be tried again. If
		// it cannot be told, the attempt counts as made.
		if state, inspectErr := s.Runtime.backend.Inspect(ctx, container.ID); inspectErr == nil && !state.Running && !state.Exited {
			return control.Evidence{}, errors.Join(
				fmt.Errorf("init step %q of %q: %w", step.Name, entry.ID, err), s.Journal.Drop(record))
		}
		return control.Evidence{}, fmt.Errorf("init step %q of %q: %w", step.Name, entry.ID, err)
	}
	record.State = stepStarted
	return evidence, s.Journal.Put(record)
}

// stepSpec identifies what a step does. What vouches for its image is no part of that.
func stepSpec(step control.InitStep) (string, error) {
	step.Attestation, step.RollbackAttestation = nil, nil
	raw, err := json.Marshal(step)
	if err != nil {
		return "", fmt.Errorf("identify init step %q: %w", step.Name, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *InitSteps) run(ctx context.Context, spec ContainerSpec) error {
	if _, err := s.Runtime.backend.Create(ctx, spec); err != nil {
		return fmt.Errorf("build container: %w", err)
	}
	_, err := s.Runtime.backend.Start(ctx, spec.ID, spec.LogPath)
	return err
}

// Settle looks at every attempt that has not ended, ends those that take too long, and
// writes down what it finds. The supervisor calls it, so that a step is cut off in time
// also while the server is away.
func (s *InitSteps) Settle(ctx context.Context) error {
	if s == nil || s.Journal == nil || !s.mu.TryLock() {
		return nil
	}
	defer s.mu.Unlock()
	var failures []error
	for _, record := range s.Journal.open() {
		if _, err := s.settle(ctx, record, true); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// settle returns the record as it is after a look. The caller holds the lock. Only the
// supervisor ends a step that takes too long: that can last as long as a stop does, and
// whoever asks how the step is doing must not wait for it.
func (s *InitSteps) settle(ctx context.Context, record StepRecord, end bool) (StepRecord, error) {
	if record.State != stepStarting && record.State != stepStarted {
		return record, nil
	}
	id := control.ContainerID(record.Allocation, record.Step)
	state, err := s.Runtime.backend.Inspect(ctx, id)
	if err != nil {
		return record, fmt.Errorf("inspect init step %q: %w", id, err)
	}
	switch {
	case state.Running:
		limit := s.limit(record)
		if !end || s.now().Before(record.At.Add(limit)) {
			return record, nil
		}
		if _, err := s.Runtime.backend.Stop(ctx, id, DefaultKillDeadline); err != nil {
			return record, fmt.Errorf("end init step %q, which took over %s: %w", id, limit, err)
		}
		record.State, record.ExitCode = stepExited, -1
		record.Reason = fmt.Sprintf("it was ended after %s", limit)
	case state.Exited:
		record.State, record.ExitCode = stepExited, int(state.ExitCode)
	default:
		record.State = stepLost
		record.Reason = "its process is gone and left no exit code, as after a restart of the node"
	}
	return record, s.Journal.Put(record)
}

// limit is how long a step may take. For one whose copy this node does not know any more it
// is what a step without a limit of its own gets.
func (s *InitSteps) limit(record StepRecord) time.Duration {
	seconds := control.DefaultInitTimeoutSeconds
	if s.Desired != nil {
		if entry, known := s.Desired.Get(record.Allocation); known && entry.UID == record.UID && entry.Group != nil {
			if step, declared := entry.Group.Step(record.Step); declared {
				seconds = step.TimeoutLimit()
			}
		}
	}
	return time.Duration(seconds) * time.Second
}

// ObserveReadiness answers how one attempt is doing. An attempt that this node never made
// is waiting for it, which is something else than one whose end nobody knows.
func (s *InitSteps) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	if target.Init == nil {
		return false, nil, fmt.Errorf("a probe of an init step names an attempt")
	}
	entry, known := s.Desired.Get(target.Allocation)
	if !known || entry.UID == "" {
		return false, nil, fmt.Errorf("allocation %q was never created on this node", target.Allocation)
	}
	observed := map[string]string{"uid": entry.UID}
	control.ObserveInit(observed, *target.Init)
	answer := func(state control.InitPhase) (bool, map[string]string, error) {
		observed["state"] = string(state)
		return state != control.InitRunning, observed, nil
	}
	if !s.mu.TryLock() {
		// It is being started at this moment.
		return answer(control.InitRunning)
	}
	defer s.mu.Unlock()
	record, made := s.Journal.Get(entry.UID, target.Init.Step, target.Init.Attempt)
	if !made {
		return answer(control.InitWaiting)
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultProbeTimeout)
	defer cancel()
	record, err := s.settle(ctx, record, false)
	if err != nil {
		return false, nil, err
	}
	if record.Reason != "" {
		observed["reason"] = record.Reason
	}
	switch record.State {
	case stepExited:
		observed["exit_code"] = strconv.Itoa(record.ExitCode)
		if record.ExitCode == 0 {
			return answer(control.InitSucceeded)
		}
		return answer(control.InitFailed)
	case stepLost:
		return answer(control.InitUnknown)
	}
	return answer(control.InitRunning)
}

func (s *InitSteps) now() time.Time {
	if s.Now == nil {
		return time.Now().UTC()
	}
	return s.Now().UTC()
}
