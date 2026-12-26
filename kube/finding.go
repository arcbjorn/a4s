package kube

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// Level says how bad a finding is.
type Level string

const (
	// Refused is something that the other side cannot do. There is no result with it.
	Refused Level = "error"
	// Changed is something that is different on the other side. The result can be used,
	// and whoever uses it should know.
	Changed Level = "warning"
)

// Finding is one thing that a conversion has to say.
type Finding struct {
	Level Level `json:"level"`
	// Subject is the object or goal it is about, like "Deployment shop/web".
	Subject string `json:"subject"`
	// Path is the field, in the notation of kubectl explain.
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

func (f Finding) String() string {
	where := f.Subject
	if f.Path != "" {
		where += ": " + f.Path
	}
	return fmt.Sprintf("%s: %s: %s", f.Level, where, f.Message)
}

// report collects findings. The same one is kept once.
type report struct {
	findings []Finding
	seen     map[Finding]bool
}

func newReport() *report { return &report{seen: make(map[Finding]bool)} }

func (r *report) add(finding Finding) {
	if !r.seen[finding] {
		r.seen[finding] = true
		r.findings = append(r.findings, finding)
	}
}

// on returns what reports about one subject.
func (r *report) on(name string) subject { return subject{report: r, name: name} }

type subject struct {
	report *report
	name   string
}

func (s subject) refuse(path, format string, values ...any) {
	s.report.add(Finding{Refused, s.name, path, fmt.Sprintf(format, values...)})
}

func (s subject) change(path, format string, values ...any) {
	s.report.add(Finding{Changed, s.name, path, fmt.Sprintf(format, values...)})
}

// sorted returns the findings, errors first and otherwise in the order they were found.
func (r *report) sorted() []Finding {
	findings := slices.Clone(r.findings)
	slices.SortStableFunc(findings, func(a, b Finding) int { return cmp.Compare(rank(a.Level), rank(b.Level)) })
	return findings
}

func rank(level Level) int {
	if level == Refused {
		return 0
	}
	return 1
}

// Failed reports whether there is an error among findings.
func Failed(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Level == Refused })
}

// Summary renders findings for a person: what is said about several fields or objects in the
// same words is said once, with all of them after it.
func Summary(findings []Finding) string {
	type group struct {
		level   Level
		message string
		where   []string
	}
	var groups []*group
	for _, finding := range findings {
		where := finding.Subject
		if finding.Path != "" {
			where += " " + finding.Path
		}
		at := slices.IndexFunc(groups, func(g *group) bool { return g.level == finding.Level && g.message == finding.Message })
		if at < 0 {
			groups = append(groups, &group{level: finding.Level, message: finding.Message})
			at = len(groups) - 1
		}
		groups[at].where = append(groups[at].where, where)
	}
	var text strings.Builder
	for _, each := range groups {
		fmt.Fprintf(&text, "%s: %s\n", each.level, each.message)
		for _, where := range each.where {
			fmt.Fprintf(&text, "    %s\n", where)
		}
	}
	return text.String()
}
