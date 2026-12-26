package control

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schedule declares when a workload should run and how a run completes.
//
// A scheduled workload is not a service with replicas held up forever. It starts
// when its schedule says a run is due, and it is done when the container exits
// successfully. Declaring the schedule is what lets the kernel treat it that
// way: a service that exits is a failure, and a batch job that exits is a
// success, and nothing but the goal can distinguish them.
//
// Evaluation is a pure function of the observed world's time, never of a wall
// clock inside an agent. A schedule that consulted time.Now would make placement
// non-deterministic and untestable, and two agents evaluating it a second apart
// could disagree about whether a run had already started.
type Schedule struct {
	// Cron is a five-field expression: minute hour day-of-month month day-of-week.
	// Only the subset a deployment actually needs is supported: numbers, commas,
	// ranges, steps, and a wildcard. Named months and weekdays are deliberately
	// absent, because "JAN" and "1" meaning the same thing is a second parser for
	// no additional expressiveness.
	Cron string `json:"cron,omitempty"`
	// After names the workload of another job, in place of Cron. This one then runs once
	// for every run of that one that succeeded, as soon as it has.
	//
	// It is what holds a backup together: one job writes a copy, the next takes it off
	// the machine, and the last one restores it. By the clock alone, a copy that takes
	// longer than usual would have the others send and check the one from the day before,
	// and report that all is well.
	After string `json:"after,omitempty"`
	// Once has the job run one time, as soon as the goal is there, in place of Cron. It runs
	// again when the workload changes, and not because the server or a node was restarted.
	Once bool `json:"once,omitempty"`
	// Protects lists the workloads whose data a success of this job proves to be
	// restorable. It belongs on the job that has restored a copy and looked at it, not on
	// the one that has written it.
	Protects []string `json:"protects,omitempty"`
	// Deadline bounds how long one run may take before it is considered failed.
	// Zero means DefaultRunDeadline. A batch job with no deadline can wedge a
	// schedule forever by never finishing.
	Deadline Duration `json:"deadline,omitempty"`
	// Concurrency decides what happens when a run is due while one is active.
	Concurrency ConcurrencyPolicy `json:"concurrency,omitempty"`
	// Completions is how many copies have to succeed to make one run complete.
	// Zero means one. A parallel batch job declares more, and as many replicas:
	// every copy has its own share and has to finish it.
	Completions int `json:"completions,omitempty"`
	// Retries is how many failed copies one run may replace before it has failed.
	// Zero means the first failure ends it, which is the safe default: a job that
	// failed for a real reason should not be repeated silently.
	Retries int `json:"retries,omitempty"`
}

// ConcurrencyPolicy decides what a due run does about a run already going.
type ConcurrencyPolicy string

const (
	// ConcurrencyForbid skips the due run. The default, because a job that
	// overlaps itself is usually a bug rather than an intent: two copies of a
	// nightly export writing the same file corrupt it.
	ConcurrencyForbid ConcurrencyPolicy = "forbid"
	// ConcurrencyAllow would start the due run alongside the active one. It is
	// refused: copies are named after their workload, so two runs of one workload
	// cannot exist side by side, and pretending to allow it would skip runs.
	ConcurrencyAllow ConcurrencyPolicy = "allow"
	// ConcurrencyReplace stops the active run and starts the due one.
	ConcurrencyReplace ConcurrencyPolicy = "replace"
)

// DefaultRunDeadline bounds a scheduled run that declares no deadline.
const DefaultRunDeadline = time.Hour

// Duration is a JSON-friendly time.Duration accepting "30s" or "1h30m".
//
// The standard library marshals a Duration as an integer nanosecond count, which
// is unreadable in a goal document an operator edits by hand.
type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote(time.Duration(d).String())), nil
}

func (d *Duration) UnmarshalJSON(raw []byte) error {
	text, err := strconv.Unquote(string(raw))
	if err != nil {
		// Also accept a bare number of seconds, since that is what someone who
		// has not read the schema will write.
		seconds, numErr := strconv.ParseFloat(string(raw), 64)
		if numErr != nil {
			return fmt.Errorf("duration must be a string like \"30s\": %w", err)
		}
		*d = Duration(time.Duration(seconds * float64(time.Second)))
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", text, err)
	}
	*d = Duration(parsed)
	return nil
}

// Validate checks a schedule is usable before anything is authorized against it.
func (s *Schedule) Validate() error {
	if s == nil {
		return nil
	}
	switch {
	case s.Once && (s.After != "" || s.Cron != ""):
		return fmt.Errorf("a job that runs once follows neither the clock nor another job")
	case s.Once:
	case s.After != "" && s.Cron != "":
		return fmt.Errorf("a schedule follows either the clock or another job, and names both")
	case s.After != "" && !namePattern.MatchString(s.After):
		return fmt.Errorf("schedule after %q is not the name of a workload", s.After)
	case s.After == "":
		if _, err := ParseCron(s.Cron); err != nil {
			return err
		}
	}
	for i, workload := range s.Protects {
		if !namePattern.MatchString(workload) || contained(s.Protects[:i], workload) {
			return fmt.Errorf("schedule protects %q, which is not the name of a workload, or named twice", workload)
		}
	}
	if s.Deadline < 0 {
		return fmt.Errorf("schedule deadline cannot be negative")
	}
	if s.Completions < 0 {
		return fmt.Errorf("schedule completions cannot be negative")
	}
	if s.Retries < 0 {
		return fmt.Errorf("schedule retries cannot be negative")
	}
	switch s.Concurrency {
	case "", ConcurrencyForbid, ConcurrencyReplace:
	case ConcurrencyAllow:
		return fmt.Errorf("concurrency %q is not supported: two runs of one workload cannot exist side by side; "+
			"use %q or %q, or a second workload", ConcurrencyAllow, ConcurrencyForbid, ConcurrencyReplace)
	default:
		return fmt.Errorf("unknown concurrency policy %q", s.Concurrency)
	}
	return nil
}

// RunDeadline reports the effective deadline for one run.
func (s *Schedule) RunDeadline() time.Duration {
	if s == nil || s.Deadline <= 0 {
		return DefaultRunDeadline
	}
	return s.Deadline.Duration()
}

// RequiredCompletions reports how many successful exits complete a run.
func (s *Schedule) RequiredCompletions() int {
	if s == nil || s.Completions <= 0 {
		return 1
	}
	return s.Completions
}

// ConcurrencyPolicyOrDefault resolves the effective policy.
func (s *Schedule) ConcurrencyPolicyOrDefault() ConcurrencyPolicy {
	if s == nil || s.Concurrency == "" {
		return ConcurrencyForbid
	}
	return s.Concurrency
}

// CronSchedule is a parsed cron expression.
type CronSchedule struct {
	minutes   []int
	hours     []int
	days      []int
	months    []int
	weekdays  []int
	eitherDay bool
}

// ParseCron parses a five-field cron expression.
func ParseCron(expression string) (CronSchedule, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return CronSchedule{}, fmt.Errorf(
			"cron expression needs five fields (minute hour day month weekday), got %d", len(fields))
	}
	minutes, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("cron minute: %w", err)
	}
	hours, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("cron hour: %w", err)
	}
	days, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("cron day of month: %w", err)
	}
	months, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("cron month: %w", err)
	}
	weekdays, err := parseCronField(fields[4], 0, 6)
	if err != nil {
		return CronSchedule{}, fmt.Errorf("cron day of week: %w", err)
	}
	return CronSchedule{
		minutes: minutes, hours: hours, days: days,
		months: months, weekdays: weekdays,
		// Cron uses the spelling of the day fields. A wildcard step and
		// an explicit range with the same values have different semantics.
		eitherDay: !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*"),
	}, nil
}

// Matches reports whether a time falls on this schedule.
//
// The time is always evaluated in UTC. A schedule interpreted in a local zone
// would silently run twice or not at all across a daylight-saving transition,
// which is exactly the kind of failure nobody notices until the night it
// happens.
func (c CronSchedule) Matches(at time.Time) bool {
	at = at.UTC()
	if !contains(c.minutes, at.Minute()) || !contains(c.hours, at.Hour()) {
		return false
	}
	return c.matchesDate(at)
}

// matchesDate reports whether a date falls on this schedule, ignoring the time
// of day. It is separate so Next can reject a whole day at once.
func (c CronSchedule) matchesDate(at time.Time) bool {
	if !contains(c.months, int(at.Month())) {
		return false
	}
	dayMatch := contains(c.days, at.Day())
	weekdayMatch := contains(c.weekdays, int(at.Weekday()))
	if c.eitherDay {
		return dayMatch || weekdayMatch
	}
	return dayMatch && weekdayMatch
}

// Next reports the first matching time strictly after the given time.
//
// It searches at most four years, which terminates on an impossible schedule
// such as February 30th rather than looping forever. A day whose date does not
// match is skipped whole rather than a minute at a time: an impossible schedule
// is evaluated on every reconciliation, and walking four years in one-minute
// steps costs milliseconds each time for an answer that is always the same.
func (c CronSchedule) Next(after time.Time) (time.Time, bool) {
	candidate := after.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := candidate.AddDate(4, 0, 0)
	for candidate.Before(limit) {
		if !c.matchesDate(candidate) {
			candidate = time.Date(candidate.Year(), candidate.Month(),
				candidate.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if c.Matches(candidate) {
			return candidate, true
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, false
}

// Latest reports the last matching time that is neither after now nor before
// the earliest one the caller accepts. Like Next, it gives up after four years
// and skips days that do not match whole.
func (c CronSchedule) Latest(now, earliest time.Time) (time.Time, bool) {
	candidate := now.UTC().Truncate(time.Minute)
	earliest = later(earliest, candidate.AddDate(-4, 0, 0))
	for !candidate.Before(earliest) {
		if !c.matchesDate(candidate) {
			candidate = candidate.Truncate(24 * time.Hour).Add(-time.Minute)
			continue
		}
		if c.Matches(candidate) {
			return candidate, true
		}
		candidate = candidate.Add(-time.Minute)
	}
	return time.Time{}, false
}

// parseCronField parses one field into the set of values it matches.
func parseCronField(field string, min, max int) ([]int, error) {
	if field == "" {
		return nil, fmt.Errorf("empty field")
	}
	set := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		step := 1
		if slash := strings.Index(part, "/"); slash >= 0 {
			parsed, err := strconv.Atoi(part[slash+1:])
			if err != nil || parsed <= 0 {
				return nil, fmt.Errorf("invalid step in %q", part)
			}
			step = parsed
			part = part[:slash]
		}
		low, high := min, max
		switch {
		case part == "*":
		case strings.Contains(part, "-"):
			bounds := strings.SplitN(part, "-", 2)
			var err error
			if low, err = strconv.Atoi(bounds[0]); err != nil {
				return nil, fmt.Errorf("invalid range start in %q", part)
			}
			if high, err = strconv.Atoi(bounds[1]); err != nil {
				return nil, fmt.Errorf("invalid range end in %q", part)
			}
		default:
			value, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("invalid value %q", part)
			}
			low, high = value, value
		}
		if low < min || high > max || low > high {
			return nil, fmt.Errorf("value %q is outside %d-%d", part, min, max)
		}
		for value := low; value <= high; value += step {
			set[value] = true
			// Stop before the increment can pass high. A step near the integer
			// limit would otherwise wrap value negative and keep the loop
			// going, adding values far outside the field's range.
			if high-value < step {
				break
			}
		}
	}
	values := make([]int, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	sort.Ints(values)
	return values, nil
}

func contained(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func contains(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
