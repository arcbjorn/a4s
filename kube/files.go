package kube

import "github.com/arcbjorn/a4s/control"

// Refiled puts the names of files back into a goal that was read together with them.
//
// A goal can name a file beside it for the text of a config or for an encrypted secret. A
// conversion works with what is in them. Where that is still the same, the goal names the file
// again. Where it is not, the new text stays in the goal, and there is a warning: the file would
// say something else, and it is not for a conversion to write over it.
//
// Written is the goal as its document has it, and read is the same with the files taken in.
func Refiled(goal, written, read control.Goal) (control.Goal, []Finding) {
	report := newReport()
	on := report.on("goal " + goal.ID)
	goal = goal.Clone()
	text := func(what, from string, was string, content, name *string) {
		switch {
		case from == "":
		case *content == was:
			*content, *name = "", from
		default:
			on.change(what, "it was in the file %s and has changed, so it is in the goal now; put it into the file and name that again", from)
		}
	}
	for i, config := range written.Workload.Configs {
		for j := range goal.Workload.Configs {
			if own := &goal.Workload.Configs[j]; own.Name == config.Name {
				text("workload.configs["+own.Name+"]", config.From, read.Workload.Configs[i].Content, &own.Content, &own.From)
			}
		}
	}
	for i, file := range written.Workload.Files {
		for j := range goal.Workload.Files {
			if own := &goal.Workload.Files[j]; own.Path == file.Path {
				text("workload.files["+own.Path+"]", file.From, read.Workload.Files[i].Content, &own.Content, &own.From)
			}
		}
	}
	for i, secret := range written.Workload.Secrets {
		for j := range goal.Workload.Secrets {
			if own := &goal.Workload.Secrets[j]; own.Name == secret.Name {
				text("workload.secrets["+own.Name+"]", secret.From, read.Workload.Secrets[i].Version, &own.Version, &own.From)
			}
		}
	}
	if route := goal.Route; route != nil && route.Login != nil && written.Route != nil && written.Route.Login != nil {
		text("route.login", written.Route.Login.From, read.Route.Login.Version, &route.Login.Version, &route.Login.From)
	}
	return goal, report.sorted()
}
