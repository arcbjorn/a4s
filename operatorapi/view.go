package operatorapi

import "time"

// The view is what somebody may see who may not decide anything: a dashboard, or an agent that
// answers questions. It says what runs and why something does not. It leaves out what a goal
// holds besides: the content of settings files, commands, environment variables, and which
// secrets there are. Where a message quoted one of them, it has an ellipsis.
//
// A field that was there once stays, with its name and its meaning. New ones are added.

// Overview is a control plane and all of its goals.
type Overview struct {
	// Version is the release of a4s that the control plane runs, and Environment what it is
	// for: production or test.
	Version     string `json:"version"`
	Environment string `json:"environment"`
	// At is when this was put together, on the clock of the control plane.
	At time.Time `json:"at"`
	// Source is the repository that the goals come from. It is nil without one.
	Source *Source `json:"source,omitempty"`
	Nodes  []Node  `json:"nodes"`
	Goals  []Goal  `json:"goals"`
}

// Source is the repository that a control plane reads its goals from.
type Source struct {
	// Repository is its address without a user or password, such as example.com/team/servers.
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	// Commit is the one that was read last, and ReadAt when the repository last answered.
	Commit string    `json:"commit,omitempty"`
	ReadAt time.Time `json:"read_at,omitzero"`
	// Problem says why the last try to read it failed. It is empty if that worked.
	Problem string `json:"problem,omitempty"`
	// Rejected are the files of Commit that were refused, with the reason.
	Rejected map[string]string `json:"rejected,omitempty"`
	// Commits are the newest ones that changed a goal, or a file that one uses, newest first.
	Commits []Commit `json:"commits,omitempty"`
}

// Commit is one change of the repository.
type Commit struct {
	ID      string    `json:"id"`
	Subject string    `json:"subject"`
	Author  string    `json:"author,omitempty"`
	At      time.Time `json:"at"`
	// Goals are the ones whose document or files it changed.
	Goals []string `json:"goals,omitempty"`
}

// Node is a server that runs replicas.
type Node struct {
	ID string `json:"id"`
	// Connected says that the control plane can reach it now.
	Connected bool `json:"connected"`
	// Cordoned says that it gets no new replicas.
	Cordoned bool `json:"cordoned,omitempty"`
	// CPUMillis and MemoryMB are what goals may use of it, and Requested what they ask for.
	CPUMillis       int `json:"cpu_millis"`
	MemoryMB        int `json:"memory_mb"`
	RequestedCPU    int `json:"requested_cpu_millis"`
	RequestedMemory int `json:"requested_memory_mb"`
}

// The states of a goal, in the words of `a4s status`.
const (
	StateMet       = "met"
	StateWorking   = "working"   // on the way, and nothing is wrong
	StateNotMet    = "not met"   // Reason says why
	StateNew       = "new"       // not driven yet
	StateLeaving   = "leaving"   // being taken away
	StateSuspended = "suspended" // recorded, and not valid any more
)

// Goal is one goal and how it is.
type Goal struct {
	ID        string `json:"id"`
	Objective string `json:"objective,omitempty"`
	State     string `json:"state"`
	// Reason says why it is not met, and Since when the state began.
	Reason string    `json:"reason,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	// Held says that its file is gone from the repository, and that it goes on until an
	// operator approves its end.
	Held bool `json:"held,omitempty"`
	// Generation counts its versions. AcceptedAt is when the current one came.
	Generation uint64      `json:"generation"`
	AcceptedAt time.Time   `json:"accepted_at,omitzero"`
	Conditions []Condition `json:"conditions,omitempty"`
	// Serving of Wanted replicas serve. Both are 0 for a job.
	Serving int      `json:"serving"`
	Wanted  int      `json:"wanted"`
	Nodes   []string `json:"nodes,omitempty"`
	// Address is where it can be reached: a URL, or a name and port for other goals.
	Address string `json:"address,omitempty"`
	// Public says that the address is for everybody on the internet.
	Public     bool        `json:"public,omitempty"`
	Containers []Container `json:"containers,omitempty"`
	Volumes    []string    `json:"volumes,omitempty"`
	Replicas   []Replica   `json:"replicas,omitempty"`
	// Job is nil for a goal that runs all the time.
	Job *Job `json:"job,omitempty"`
}

// Condition is one thing that is looked at to say whether a goal is met.
type Condition struct {
	Name    string    `json:"name"`
	Holds   bool      `json:"holds"`
	Reason  string    `json:"reason,omitempty"`
	Message string    `json:"message,omitempty"`
	Since   time.Time `json:"since,omitzero"`
}

// Container is one program of a goal.
type Container struct {
	Name  string `json:"name,omitempty"`
	Image string `json:"image"`
	// CPUMillis and MemoryMB are its limits. 0 means that it has none.
	CPUMillis int `json:"cpu_millis,omitempty"`
	MemoryMB  int `json:"memory_mb,omitempty"`
}

// Replica is one running copy of a goal.
type Replica struct {
	ID    string `json:"id"`
	Node  string `json:"node"`
	Phase string `json:"phase"`
	Ready bool   `json:"ready"`
	// Current says that it runs the version that the goal asks for.
	Current   bool      `json:"current"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// Restarts counts how often it was started again, as far as the control plane was told.
	Restarts int `json:"restarts,omitempty"`
}

// Job is when a goal runs that does not run all the time, and how that went.
type Job struct {
	// Cron is its schedule in UTC. After is the workload of the job that it follows instead.
	Cron  string `json:"cron,omitempty"`
	After string `json:"after,omitempty"`
	Once  bool   `json:"once,omitempty"`
	// Next is when it runs again. It is zero for one without a schedule of its own.
	Next time.Time `json:"next,omitzero"`
	// StartedAt is when the latest run began, and Running whether it goes on.
	StartedAt time.Time `json:"started_at,omitzero"`
	Running   bool      `json:"running,omitempty"`
	// Succeeded is when a run last ended well, this one or one before.
	Succeeded time.Time `json:"succeeded,omitzero"`
	// Problem says why the latest run failed.
	Problem string `json:"problem,omitempty"`
	// Protects are the workloads whose backup a good run proves.
	Protects []string `json:"protects,omitempty"`
}

// Detail is one goal with its history.
type Detail struct {
	Goal Goal `json:"goal"`
	// Findings say what stands in its way, the most likely first. Suggestion is the next step.
	Findings   []Finding `json:"findings,omitempty"`
	Suggestion string    `json:"suggestion,omitempty"`
	// Events are the newest entries of the log about it, newest first.
	Events []Event `json:"events,omitempty"`
}

// Finding is one cause, and what shows it.
type Finding struct {
	Cause  string `json:"cause"`
	Detail string `json:"detail,omitempty"`
}

// Event is one entry of the event log.
type Event struct {
	Sequence uint64    `json:"sequence"`
	At       time.Time `json:"at"`
	Type     string    `json:"type"`
	Actor    string    `json:"actor,omitempty"`
	Kind     string    `json:"kind,omitempty"`
	Target   string    `json:"target,omitempty"`
	Message  string    `json:"message,omitempty"`
}
