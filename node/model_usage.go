package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// ModelCount is what one workload used of one model on one day.
type ModelCount struct {
	control.ModelUsage
	Requests int64 `json:"requests"`
	// Estimated counts the requests among them whose usage the provider did not report.
	Estimated int64 `json:"estimated,omitempty"`
	CostNanos int64 `json:"cost_nanos,omitempty"`
}

// ModelDay is what a workload used on one day, by provider and model as in openai/gpt-5.
type ModelDay struct {
	Tokens    int64                 `json:"tokens"`
	CostNanos int64                 `json:"cost_nanos,omitempty"`
	Models    map[string]ModelCount `json:"models"`
}

// ModelUsageFile is what this node keeps about the use of models.
type ModelUsageFile struct {
	// Day is the date in UTC that the counts are about.
	Day       string               `json:"day"`
	Workloads map[string]*ModelDay `json:"workloads"`
	// Before holds the days before, the latest first.
	Before []ModelUsageDay `json:"before,omitempty"`
}

// ModelUsageDay is a day that is over.
type ModelUsageDay struct {
	Day       string               `json:"day"`
	Workloads map[string]*ModelDay `json:"workloads"`
}

// modelDaysKept is how many days that are over stay in the file.
const modelDaysKept = 30

// ReadModelUsage reads the file. Without one nothing was used.
func ReadModelUsage(path string) (ModelUsageFile, error) {
	var file ModelUsageFile
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		return file, fmt.Errorf("read model usage: %w", err)
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return file, fmt.Errorf("decode model usage %s: %w", path, err)
	}
	return file, nil
}

// ModelMeter counts what workloads use of models, and says when they have used enough.
//
// The counts belong to the workload and not to a copy, so replacing a copy gives nobody a new
// budget. They are kept across a restart for the same reason.
type ModelMeter struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	file ModelUsageFile
	// held is what requests under way may still use, by workload.
	held map[string]modelHold
	// changed says that the file is behind, and news tells whoever writes it.
	changed bool
	news    chan struct{}
}

type modelHold struct {
	requests          int
	tokens, costNanos int64
}

// OpenModelMeter goes on with the counts in a file. One that cannot be read is an error, since
// starting over would hand out every budget once more.
func OpenModelMeter(path string) (*ModelMeter, error) {
	file, err := ReadModelUsage(path)
	if err != nil {
		return nil, err
	}
	meter := &ModelMeter{path: path, now: time.Now, file: file, held: make(map[string]modelHold), news: make(chan struct{}, 1)}
	if meter.file.Workloads == nil {
		meter.file.Workloads = make(map[string]*ModelDay)
	}
	return meter, nil
}

// today begins a new day if there is one. A clock that goes back does not: a day that came
// before the current one would hand out a budget again.
func (m *ModelMeter) today() {
	day := m.now().UTC().Format(time.DateOnly)
	if day <= m.file.Day {
		return
	}
	if len(m.file.Workloads) > 0 {
		m.file.Before = append([]ModelUsageDay{{Day: m.file.Day, Workloads: m.file.Workloads}}, m.file.Before...)
		m.file.Before = m.file.Before[:min(len(m.file.Before), modelDaysKept)]
	}
	m.file.Day, m.file.Workloads, m.changed = day, make(map[string]*ModelDay), true
}

// BudgetReached says that a workload has used what it may on this day.
type BudgetReached struct {
	Limit string
	// Until is when the next day begins.
	Until time.Time
}

func (e *BudgetReached) Error() string {
	return "the model budget of this workload is used up: " + e.Limit
}

// ErrBudgetHeld says that requests under way may still use the rest of a budget.
var ErrBudgetHeld = errors.New("requests that are under way may use the rest of the model budget of this workload")

// maxModelRequests is how many requests of one workload the gateway has under way at most.
const maxModelRequests = 128

var errTooManyModelRequests = fmt.Errorf("this workload has %d requests under way, which is the most that the model gateway takes", maxModelRequests)

// modelTicket is one request under way.
type modelTicket struct {
	meter    *ModelMeter
	workload string
	budget   *control.ModelBudget
	held     modelHold
	charges  []modelCharge
}

// begin admits a request, before anything of it is read.
func (m *ModelMeter) begin(workload string, budget *control.ModelBudget) (*modelTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	held := m.held[workload]
	if held.requests >= maxModelRequests {
		return nil, errTooManyModelRequests
	}
	if err := m.room(workload, budget); err != nil {
		return nil, err
	}
	held.requests++
	m.held[workload] = held
	return &modelTicket{meter: m, workload: workload, budget: budget, held: modelHold{requests: 1}}, nil
}

// room reports why a workload can make no request now: what it used and what others under way
// may still use reach the budget. A request does not count against itself, so one that asks
// for a long answer is not refused at the end of a budget. The budget can be exceeded by that
// one request and not by many at the same time.
func (m *ModelMeter) room(workload string, budget *control.ModelBudget) error {
	m.today()
	if budget == nil {
		return nil
	}
	var used ModelDay
	if day := m.file.Workloads[workload]; day != nil {
		used = *day
	}
	held := m.held[workload]
	year, month, date := m.now().UTC().Date()
	reached := &BudgetReached{Until: time.Date(year, month, date+1, 0, 0, 0, 0, time.UTC)}
	busy := false
	if limit := budget.TokensPerDay; limit > 0 {
		if used.Tokens >= limit {
			reached.Limit = fmt.Sprintf("%d tokens per day", limit)
			return reached
		}
		busy = addUp(used.Tokens, held.tokens) >= limit
	}
	if limit := budget.CostMillisPerDay; limit > 0 {
		if used.CostNanos >= limit*control.NanosPerMilli {
			reached.Limit = fmt.Sprintf("a cost of %d.%03d per day", limit/1000, limit%1000)
			return reached
		}
		busy = busy || addUp(used.CostNanos, held.costNanos) >= limit*control.NanosPerMilli
	}
	if busy {
		return ErrBudgetHeld
	}
	return nil
}

// hold keeps what the request may use at most, now that this is known.
func (t *modelTicket) hold(tokens, costNanos int64) error {
	m := t.meter
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.room(t.workload, t.budget); err != nil {
		return err
	}
	held := m.held[t.workload]
	t.held.tokens, t.held.costNanos = tokens, costNanos
	m.held[t.workload] = modelHold{held.requests, held.tokens + tokens, held.costNanos + costNanos}
	return nil
}

// modelCharge is what a request used of one model.
type modelCharge struct {
	// model is provider and model, as in openai/gpt-5.
	model     string
	usage     control.ModelUsage
	costNanos int64
	estimated bool
}

// end gives back what was held, and records what was really used.
func (t *modelTicket) end() {
	m := t.meter
	m.mu.Lock()
	defer m.mu.Unlock()
	m.today()
	held := m.held[t.workload]
	held = modelHold{held.requests - 1, held.tokens - t.held.tokens, held.costNanos - t.held.costNanos}
	if m.held[t.workload] = held; held.requests <= 0 {
		delete(m.held, t.workload)
	}
	for _, charge := range t.charges {
		day := m.file.Workloads[t.workload]
		if day == nil {
			day = &ModelDay{Models: make(map[string]ModelCount)}
			m.file.Workloads[t.workload] = day
		}
		count, known := day.Models[charge.model]
		if !known && len(day.Models) >= maxModelsCounted {
			// A server that takes any name would let a workload fill the file with them.
			charge.model = otherModels
			count = day.Models[charge.model]
		}
		count.ModelUsage = count.Add(charge.usage)
		count.CostNanos = addUp(count.CostNanos, charge.costNanos)
		count.Requests++
		if charge.estimated {
			count.Estimated++
		}
		day.Models[charge.model] = count
		day.Tokens = addUp(day.Tokens, charge.usage.Total())
		day.CostNanos = addUp(day.CostNanos, charge.costNanos)
		m.changed = true
	}
	if m.changed {
		m.Again()
	}
}

// maxModelsCounted is how many models of a workload are counted by name on one day.
const (
	maxModelsCounted = 100
	otherModels      = "other"
)

// addUp adds two costs and stays at the highest number there is, instead of starting below zero.
func addUp(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// Usage returns a copy of the counts of today.
func (m *ModelMeter) Usage() map[string]ModelDay {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.today()
	used := make(map[string]ModelDay, len(m.file.Workloads))
	for workload, day := range m.file.Workloads {
		copied := *day
		copied.Models = maps.Clone(day.Models)
		used[workload] = copied
	}
	return used
}

// News has something when there are counts that the file does not have.
func (m *ModelMeter) News() <-chan struct{} { return m.news }

// Again has News say so once more, after a Save that failed.
func (m *ModelMeter) Again() {
	select {
	case m.news <- struct{}{}:
	default:
	}
}

// Save writes the counts to the file if there are new ones.
func (m *ModelMeter) Save() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.changed || m.path == "" {
		return nil
	}
	raw, err := json.Marshal(m.file)
	if err != nil {
		return fmt.Errorf("encode model usage: %w", err)
	}
	if err := writeAtomic(m.path, raw); err != nil {
		return fmt.Errorf("keep model usage: %w", err)
	}
	m.changed = false
	return nil
}
