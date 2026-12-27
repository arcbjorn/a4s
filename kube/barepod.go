package kube

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/arcbjorn/a4s/control"
)

// Pods that somebody creates directly, as operators do. Each is one goal with one copy.
//
// They differ from the pods of a template in two ways. Their name is their own, and the program
// that is in them knows it. And their labels and annotations change while they run, by which an
// operator says for example which of its databases is the primary one. Kubernetes restarts nothing
// for that, so nothing that follows from them may be part of what a copy is recognized by.

// GoalID is what the goal of an object is called, unless somebody chose another name.
func GoalID(namespace, name string) string { return scoped(namespace, name) }

func (i *importer) barePod(object *Object, p *corev1.Pod) {
	made := string(p.UID)
	template := &corev1.PodTemplateSpec{Spec: p.Spec}
	template.Labels = p.Labels
	annotations := p.Annotations
	a := i.newApp(object, &p.ObjectMeta, template, "")
	a.path, a.bare, a.annotations = "spec", true, annotations
	// The next pod with this name is another one: it begins at the beginning, and runs again if
	// the one before was over.
	a.workload().Revision = made
	take(&a.pod.NodeName)
	if policy := a.pod.RestartPolicy; policy == corev1.RestartPolicyNever || policy == corev1.RestartPolicyOnFailure {
		// It runs once and is over then.
		a.job = true
		schedule := &control.Schedule{Once: true, Deadline: control.Duration(defaultJobDeadline), Concurrency: control.ConcurrencyForbid}
		if policy == corev1.RestartPolicyOnFailure {
			schedule.Retries = 5
		}
		a.workload().Schedule = schedule
	}
	a.leftovers = func() { leftovers(&corev1.Pod{Spec: *a.pod}, "", a.on) }
}

// about answers a question for something that changes while a pod runs.
func (a *app) about(name, field string) (control.ContainerEnv, bool) {
	for prefix, values := range map[string]map[string]string{"metadata.annotations['": a.annotations, "metadata.labels['": a.labels} {
		key, is := strings.CutPrefix(field, prefix)
		if !is {
			continue
		}
		value, there := values[strings.TrimSuffix(key, "']")]
		if !there || value == "" {
			return control.ContainerEnv{Name: name, From: control.EnvFromNothing, Live: true}, true
		}
		return control.ContainerEnv{Name: name, Value: value, Live: true}, true
	}
	return control.ContainerEnv{}, false
}

// known gives a pod the name of a Service that selects it, which others can have as well.
func (a *app) known(on subject, object *Object, ports []corev1.ServicePort) {
	if name := clusterName(object.Name, object.Namespace); !slices.Contains(a.workload().Names, name) {
		a.workload().Names = append(a.workload().Names, name)
	}
	for index, port := range ports {
		path := fmt.Sprintf("spec.ports[%d]", index)
		target, found := a.targetPort(port)
		switch {
		case port.Protocol != "" && port.Protocol != corev1.ProtocolTCP:
			on.change(path, "a4s leads TCP to an app, and not %s, so this port is left out", port.Protocol)
		case !found:
			on.refuse(path+".targetPort", "no container of %s has a port %q", a.object, port.TargetPort.String())
		case target != port.Port:
			on.change(path, "for a pod that was created directly, a Service leads to the port of the container, which is %d and not %d", target, port.Port)
		}
	}
}
