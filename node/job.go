package node

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// JobExit is how a copy of a job ended. It is part of the node's record because
// the container runtime forgets an exit code when the machine restarts.
type JobExit struct {
	Code int       `json:"code"`
	At   time.Time `json:"at"`
	// Reason says why nobody knows the exit code. It is empty when Code is one.
	Reason string `json:"reason,omitempty"`
}

// Jobs starts copies that run once, and finds out how they ended.
//
// A service that stops is started again. A job that stops is done, and doing it
// again is a decision for the control plane, which counts the attempts. So the
// node promises one thing: the process of a copy is started at most once,
// whatever is interrupted and however often the start is asked for.
type Jobs struct {
	Runtime *ContainerRuntime
	Desired *DesiredState
	Now     func() time.Time

	mu sync.Mutex
	// busy holds a lock for each copy. A copy is not looked at while it is being
	// started: until the process exists a look finds none, and that is not the
	// end of the job.
	busy map[string]*sync.Mutex
}

func NewJobs(runtime *ContainerRuntime, desired *DesiredState) *Jobs {
	return &Jobs{Runtime: runtime, Desired: desired, Now: time.Now, busy: make(map[string]*sync.Mutex)}
}

func (j *Jobs) lock(id string) *sync.Mutex {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.busy[id] == nil {
		j.busy[id] = &sync.Mutex{}
	}
	return j.busy[id]
}

// Start launches a copy, unless that was tried before.
//
// The attempt is recorded first. If this process ends before the answer is out,
// the record says that the job may have run, and nothing will run it again.
func (j *Jobs) Start(ctx context.Context, launcher Launcher, id string) (control.Evidence, error) {
	busy := j.lock(id)
	busy.Lock()
	defer busy.Unlock()
	entry, known := j.Desired.Get(id)
	if !known || !entry.Job {
		return control.Evidence{}, fmt.Errorf("this node holds no job %q", id)
	}
	if entry.Launched {
		// The answer to an earlier start was lost. What became of the copy is
		// for the next measurement to say.
		return control.Evidence{
			Kind: control.EvidenceAllocationRunning, Target: entry.ID,
			Observed: map[string]string{"already_started": "true"},
		}, nil
	}
	if err := j.Desired.SetLaunched(entry.ID, true); err != nil {
		return control.Evidence{}, err
	}
	evidence, err := launcher.Launch(ctx, entry)
	if err == nil {
		return evidence, nil
	}
	// Most starts fail before there is a process, and those may be tried again.
	if state, inspectErr := j.Runtime.Inspect(ctx, entry.ID); inspectErr == nil && !state.Running && !state.Exited {
		if err := j.Desired.SetLaunched(entry.ID, false); err != nil {
			return control.Evidence{}, err
		}
	}
	return control.Evidence{}, err
}

// Settle reports how a copy ended, or nil while it has not. The first time it
// finds the end it records it, and says so.
func (j *Jobs) Settle(ctx context.Context, id string) (exit *JobExit, found bool, err error) {
	busy := j.lock(id)
	if !busy.TryLock() {
		return nil, false, nil
	}
	defer busy.Unlock()
	entry, known := j.Desired.Get(id)
	if !known || !entry.Job {
		return nil, false, fmt.Errorf("this node holds no job %q", id)
	}
	if entry.Exit != nil {
		return entry.Exit, false, nil
	}
	if !entry.Launched {
		return nil, false, nil
	}
	state, err := j.Runtime.Inspect(ctx, id)
	if err != nil {
		return nil, false, fmt.Errorf("inspect %q: %w", id, err)
	}
	if state.Running {
		return nil, false, nil
	}
	exit = &JobExit{Code: int(state.ExitCode), At: state.ExitedAt.UTC()}
	if !state.Exited {
		*exit = JobExit{Reason: "its process is gone and left no exit code, as after a restart of the node"}
	}
	if exit.At.IsZero() {
		exit.At = j.Now().UTC()
	}
	return exit, true, j.Desired.SetExit(id, *exit)
}

// observed is the exit as it is reported.
func (e JobExit) observed() map[string]string {
	report := map[string]string{"finished_at": e.At.UTC().Format(time.RFC3339Nano)}
	if e.Reason != "" {
		report["reason"] = e.Reason
	} else {
		report["exit_code"] = strconv.Itoa(e.Code)
	}
	return report
}

// ObserveReadiness reports whether a copy has finished, and how.
func (j *Jobs) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultProbeTimeout)
	defer cancel()
	exit, _, err := j.Settle(ctx, target.Allocation)
	if err != nil || exit == nil {
		return false, nil, err
	}
	return true, exit.observed(), nil
}
