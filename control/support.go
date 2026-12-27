package control

import "fmt"

// Fields that a goal can have and that nothing carries out yet.
//
// They are part of the format, so that it does not have to change once they work. A goal
// that uses one is refused by the name of the field. Accepting it would be worse than not
// knowing it: whoever wrote "live" believes that somebody looks.
var unsupported = []struct {
	field string
	used  func(WorkloadSpec) bool
	why   string
}{
	{"startup", eachContainer(func(c WorkloadContainer) bool { return c.Startup != nil }),
		"a copy that is not ready yet is waited for, so ready is enough for most"},
	{"live", eachContainer(func(c WorkloadContainer) bool { return c.Live != nil }),
		"a container that ends is started again, and one that hangs is not"},
	{"pre_stop_seconds", eachContainer(func(c WorkloadContainer) bool { return c.PreStopSeconds != 0 }),
		"a copy gets no more requests before it is stopped"},
	{"ready.period_seconds", eachContainer(func(c WorkloadContainer) bool { return c.Ready != nil && c.Ready.PeriodSeconds != 0 }),
		"the server decides how often it asks"},
	{"dns.servers", func(w WorkloadSpec) bool { return w.DNS != nil && len(w.DNS.Servers) > 0 },
		"containers ask the name server of their node"},
	{"schedule", func(w WorkloadSpec) bool {
		return w.Schedule != nil && (len(w.Containers) != 1 || len(w.Init) > 0)
	}, "a job is one container without init steps; what comes before or after it is a job of its own"},
	{"ready", func(w WorkloadSpec) bool { return w.Schedule != nil && w.all()[0].Ready != nil },
		"a job is judged by how it ends"},
	{"runtime", func(w WorkloadSpec) bool { return w.Runtime != nil },
		"an agent workload is written in the short form"},
	{"init.run", func(w WorkloadSpec) bool {
		for _, step := range w.Init {
			if step.perChange() && (w.Replicas > 1 || w.Placement != nil && w.Placement.EveryNode) {
				return true
			}
		}
		return false
	}, "per_change needs a workload with one replica"},
}

func eachContainer(used func(WorkloadContainer) bool) func(WorkloadSpec) bool {
	return func(w WorkloadSpec) bool {
		for _, container := range w.all() {
			if used(container) {
				return true
			}
		}
		return false
	}
}

// checkSupported refuses a workload with containers for a field that is not carried out.
func checkSupported(w WorkloadSpec) error {
	for _, each := range unsupported {
		if each.used(w) {
			return fmt.Errorf("%s is not supported yet for a workload with containers: %s", each.field, each.why)
		}
	}
	return nil
}
