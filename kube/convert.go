package kube

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"sigs.k8s.io/yaml"

	"github.com/arcbjorn/a4s/control"
)

// workloadKinds are the objects that a goal stands for. The others belong to one of them.
var workloadKinds = []string{"Deployment", "StatefulSet", "DaemonSet", "CronJob", "Job"}

func (o *Object) isWorkload() bool { return slices.Contains(workloadKinds, o.Kind) }

// onlyRead reports whether an object is there to know something and is never written: a Secret
// for the names of its entries, and a pod for what it runs.
func (o *Object) onlyRead() bool { return o.Kind == "Secret" || o.Kind == "Pod" }

func (o *Object) scope() string { return o.Namespace + "/" + o.Name }

// known maps the objects that already have a goal to it, by namespace/name. What was decided for
// that goal once, such as its id or the version of a secret, counts again.
type known map[string]control.Goal

// knownBy finds the objects that goals were made from.
func knownBy(goals []control.Goal) known {
	names := make(known)
	for _, goal := range goals {
		if goal.Kubernetes == nil {
			continue
		}
		for _, raw := range goal.Kubernetes.Objects {
			read, err := readObject(raw, goal.Kubernetes.Namespace, nil, newReport())
			if err == nil && len(read) == 1 && read[0].isWorkload() {
				names[read[0].scope()] = goal
			}
		}
	}
	return names
}

// undecided leaves out the options that decide something about a goal, so that only what was
// decided before counts.
func (o Options) undecided() Options {
	o.Secrets, o.IDs, o.ScratchMB, o.RouteNode = nil, nil, 0, ""
	return o
}

// convert makes goals of objects, with what is known about them.
func convert(objects []*Object, options Options, names known, report *report) *importer {
	options.known = names
	return importObjects(objects, options, report)
}

// app returns the one that was made from an object.
func (i *importer) app(object *Object) *app {
	for _, a := range i.apps {
		if a.object.key() == object.key() {
			return a
		}
	}
	return nil
}

// ToGoals makes goals from objects.
//
// An object that was made from a goal holds it. What has been changed about the object since is
// then changed in that goal, and everything that an object cannot say stays as it was. All
// other goals are new, and keep the objects they were made from.
//
// Current are the goals as they are now, if somebody may have changed them in the meantime.
// What was changed on both sides is refused.
func ToGoals(objects []*Object, current []control.Goal, options Options) ([]control.Goal, []Finding) {
	report := newReport()
	held := make(known)
	for _, object := range objects {
		if goal, there := heldGoal(object, options, report); there {
			held[object.scope()] = goal
		}
	}
	names := knownBy(current)
	for scope, goal := range held {
		names[scope] = goal
	}
	found := newReport()
	given := convert(objects, options, names, found)
	base, before := &importer{}, newReport()
	if len(held) > 0 {
		base = convert(contextOf(given, held, options, report), options.undecided(), names, before)
	}
	for _, finding := range found.findings {
		// What was the case with the goal already is not news.
		if !before.seen[finding] {
			report.add(finding)
		}
	}

	var goals []control.Goal
	changed := make(known)
	for _, a := range given.apps {
		goal := a.goal
		if original, there := held[a.object.scope()]; there {
			goal = changeGoal(report.on(a.object.String()), original, base.app(a.object), a)
			changed[a.object.scope()] = goal
		} else if !options.Plain {
			goal.Kubernetes = &control.KubernetesForm{Namespace: a.namespace()}
			sources := a.sources
			if told, err := a.testimony(); err != nil {
				report.on(a.object.String()).refuse("", "%v", err)
			} else if told != nil {
				sources = append(slices.Clone(sources), told)
			}
			for _, source := range sources {
				goal.Kubernetes.Objects = append(goal.Kubernetes.Objects, source.Raw)
			}
		}
		goals = append(goals, goal)
	}
	if len(held) > 0 && !Failed(report.findings) {
		checkGoals(given, changed, options, names, report)
	}
	goals = ontoGoals(goals, held, current, options, report)
	if !Failed(report.findings) {
		validate(goals, report)
	}
	if Failed(report.findings) {
		return nil, report.sorted()
	}
	slices.SortFunc(goals, func(a, b control.Goal) int { return strings.Compare(a.ID, b.ID) })
	return goals, report.sorted()
}

// heldGoal returns the goal that an object was made from.
func heldGoal(object *Object, options Options, report *report) (control.Goal, bool) {
	text := object.typed.GetAnnotations()[GoalAnnotation]
	if text == "" || options.Plain || !object.isWorkload() {
		return control.Goal{}, false
	}
	goal, err := decodeGoal([]byte(text))
	if err != nil {
		report.on(object.String()).refuse("metadata.annotations["+GoalAnnotation+"]", "%v (--plain does without it)", err)
		return control.Goal{}, false
	}
	return goal, true
}

// contextOf puts together the objects as they were made from the goals that are held, together
// with everything else that was given. Converting them again shows what a goal looks like when
// nothing has been changed.
func contextOf(given *importer, held known, options Options, report *report) []*Object {
	var goals []control.Goal
	for _, scope := range sortedKeys(held) {
		goals = append(goals, held[scope])
	}
	maker := newExporter(goals, plainly(options), newReport())
	var objects []*Object
	have := make(map[string]bool)
	for _, a := range given.apps {
		goal, there := held[a.object.scope()]
		if !there {
			continue
		}
		goal = inNamespace(goal, a.namespace())
		made := maker.objects(goal, a.object.Kind)
		if a.goal.Route == nil {
			// Without an Ingress the route is as the goal has it. Leaving it out is a
			// choice that can be made on the way there.
			made.ingress = nil
		}
		for _, typed := range made.list() {
			object, err := fromTyped(typed)
			if err != nil {
				report.on(a.object.String()).refuse("", "%v", err)
				continue
			}
			if given.byName[object.key()] == nil {
				report.on(a.object.String()).refuse("", "%s was made together with it and is not here; give all of them. "+
					"To take something away, change the goal", object)
			}
			objects = append(objects, object)
			have[object.key()] = true
		}
	}
	for _, object := range given.objects {
		if have[object.key()] {
			continue
		}
		keep := object.Kind == "Namespace" || object.onlyRead()
		for _, a := range given.apps {
			if _, there := held[a.object.scope()]; !there && slices.Contains(a.sources, object) {
				keep = true
			}
		}
		if keep {
			objects = append(objects, object)
		}
	}
	return objects
}

func plainly(options Options) Options {
	options.Plain = true
	options.WithoutRoute = false
	return options
}

func inNamespace(goal control.Goal, namespace string) control.Goal {
	form := control.KubernetesForm{}
	if goal.Kubernetes != nil {
		form = *goal.Kubernetes
	}
	form.Namespace = namespace
	goal.Kubernetes = &form
	return goal
}

// changeGoal puts into a goal what has been changed about its objects: the difference between
// what they were made as and what they are.
func changeGoal(on subject, original control.Goal, base, now *app) control.Goal {
	if base == nil {
		on.refuse("", "its goal cannot be converted any more")
		return original
	}
	before, err1 := tree(base.goal)
	after, err2 := tree(now.goal)
	ours, err3 := tree(long(original))
	if err1 != nil || err2 != nil || err3 != nil {
		on.refuse("", "its goal cannot be read")
		return original
	}
	if len(differences("", "", before, after)) == 0 {
		return original
	}
	merged, _ := new(merger).merge("", "", before, ours, after).(map[string]any)
	goal, err := goalOf(merged)
	if err != nil {
		on.refuse("", "what was changed does not fit into its goal: %v", err)
		return original
	}
	goal.Kubernetes = original.Kubernetes
	return asWritten(on, goal, original)
}

// asWritten puts a goal back into the form that it had before.
func asWritten(on subject, goal, original control.Goal) control.Goal {
	if original.Workload.Grouped() {
		return goal
	}
	brief, fits := short(goal)
	if !fits {
		on.change("", "the goal has its containers written out now, because the short form cannot say this; all copies are replaced once")
		return goal
	}
	return brief
}

// checkGoals makes objects from the changed goals and compares them with the ones that were
// given. A change that did not arrive shows here.
func checkGoals(given *importer, changed known, options Options, names known, report *report) {
	again := convert(contextOf(given, changed, options, report), options, names, newReport())
	for _, a := range given.apps {
		if _, there := changed[a.object.scope()]; !there {
			continue
		}
		on := report.on(a.object.String())
		second := again.app(a.object)
		if second == nil {
			on.refuse("", "its goal cannot be converted any more")
			continue
		}
		wanted, _ := tree(a.goal)
		got, _ := tree(second.goal)
		for _, path := range differences("", "", wanted, got) {
			on.refuse("", "%s was changed in a way that cannot be put into its goal; change the goal instead", path)
		}
	}
}

// ontoGoals puts what is new into the goals as they are now.
func ontoGoals(goals []control.Goal, held known, current []control.Goal, options Options, report *report) []control.Goal {
	if len(current) == 0 {
		return goals
	}
	now := make(map[string]control.Goal)
	var kept []*Object
	seen := make(map[string]bool)
	for _, goal := range current {
		now[goal.ID] = goal
		if goal.Kubernetes == nil {
			continue
		}
		for _, raw := range goal.Kubernetes.Objects {
			objects, err := readObject(raw, goal.Kubernetes.Namespace, nil, newReport())
			if err == nil && len(objects) == 1 && !seen[objects[0].key()] {
				seen[objects[0].key()] = true
				kept = append(kept, objects[0])
			}
		}
	}
	origins := make(map[string]control.Goal)
	for _, goal := range held {
		origins[goal.ID] = goal
	}
	for _, a := range convert(kept, options.undecided(), knownBy(current), newReport()).apps {
		if _, there := origins[a.goal.ID]; !there {
			origins[a.goal.ID] = a.goal
		}
	}
	merged := make([]control.Goal, 0, len(goals))
	for _, goal := range goals {
		on := report.on("goal " + goal.ID)
		mine, there := now[goal.ID]
		origin, stems := origins[goal.ID]
		switch {
		case !there:
		case !stems:
			if theirs, _ := tree(goal); len(differences("", "", mustTree(mine), theirs)) > 0 {
				on.refuse("", "there is another goal of this name already, which was not made from these objects")
			}
		default:
			before, ours, theirs := mustTree(long(origin)), mustTree(long(mine)), mustTree(long(goal))
			strict := &merger{strict: true}
			document, _ := strict.merge("", "", before, ours, theirs).(map[string]any)
			for _, path := range strict.clashes {
				on.refuse(path, "it was changed here and there; decide which one counts")
			}
			result, err := goalOf(document)
			if err != nil {
				on.refuse("", "%v", err)
				break
			}
			result.Kubernetes = goal.Kubernetes
			goal = asWritten(on, result, mine)
		}
		merged = append(merged, goal)
	}
	return merged
}

func mustTree(goal control.Goal) map[string]any {
	document, err := tree(goal)
	if err != nil {
		return nil
	}
	return document
}

// validate asks the kernel whether it would take the goals, each by itself and all together.
func validate(goals []control.Goal, report *report) {
	var before []control.Goal
	for _, goal := range goals {
		on := report.on("goal " + goal.ID)
		world := control.World{Nodes: make(map[string]*control.Node)}
		nodes := slices.Clone(goal.Constraints.AllowedNodes)
		for number := len(nodes); number < max(1, goal.Workload.Replicas); number++ {
			nodes = append(nodes, fmt.Sprintf("node-%d", number))
		}
		for _, id := range nodes {
			// Whether there is room, and a node with these labels, is for a4s check to say.
			world.Nodes[id] = &control.Node{ID: id, Healthy: true, Labels: goal.Constraints.RequiredLabels, Capacity: control.Resources{CPUMillis: 1 << 30, MemoryMB: 1 << 30}}
		}
		scenario := control.Scenario{Goal: goal.Clone(), World: world}
		if err := scenario.NormalizeAndValidate(); err != nil {
			on.refuse("", "%v", err)
		}
		if err := control.CheckOwnership(goal, before); err != nil {
			on.refuse("", "%v", err)
		}
		before = append(before, goal)
	}
}

// ToObjects makes objects from goals.
//
// A goal that was made from objects keeps them. What has been changed about the goal since is
// then changed in those objects, and everything else in them stays as it was. All other
// objects are new, and hold the goal they were made from.
//
// Current are the objects as they are now, if somebody may have changed them in the meantime.
func ToObjects(goals []control.Goal, current []*Object, options Options) ([]*Object, []Finding) {
	report := newReport()
	validate(goals, report)
	maker := newExporter(goals, options, report)
	var objects []*Object
	var kept []control.Goal
	for _, goal := range goals {
		if goal.Kubernetes != nil && len(goal.Kubernetes.Objects) > 0 && !options.Plain {
			kept = append(kept, goal)
			continue
		}
		for _, typed := range maker.objects(goal, "").list() {
			object, err := fromTyped(typed)
			if err != nil {
				report.on("goal "+goal.ID).refuse("", "%v", err)
				continue
			}
			objects = append(objects, object)
		}
	}
	if len(kept) > 0 {
		objects = append(objects, changeObjects(kept, goals, objects, current, options, report)...)
	}
	if Failed(report.findings) {
		return nil, report.sorted()
	}
	return objects, report.sorted()
}

// changeObjects puts into the objects that goals were made from what has been changed about the
// goals.
func changeObjects(kept, goals []control.Goal, others, current []*Object, options Options, report *report) []*Object {
	var originals []*Object
	byKey := make(map[string]*Object)
	owner := make(map[string]control.Goal)
	names := make(known)
	for _, goal := range kept {
		on := report.on("goal " + goal.ID)
		for _, raw := range goal.Kubernetes.Objects {
			read, err := readObject(raw, goal.Kubernetes.Namespace, nil, report)
			if err != nil || len(read) != 1 {
				on.refuse("kubernetes.objects", "one of them cannot be read: %v", err)
				continue
			}
			object := read[0]
			if other := byKey[object.key()]; other != nil {
				if string(other.Raw) != string(object.Raw) {
					on.refuse("kubernetes.objects", "%s is another one than goal %s has", object, owner[object.key()].ID)
				}
				continue
			}
			byKey[object.key()], owner[object.key()] = object, goal
			originals = append(originals, object)
			if object.isWorkload() {
				names[object.scope()] = goal
			}
		}
	}
	here := make(map[string]bool)
	for _, goal := range goals {
		here[goal.Workload.Name] = true
	}
	for _, goal := range kept {
		if policy := goal.Workload.Policy; policy != nil {
			for _, rule := range policy.Ingress {
				if rule.FromWorkload != "" && !here[rule.FromWorkload] {
					report.on("goal "+goal.ID).refuse("workload.policy", "it names %q, so that goal is needed as well", rule.FromWorkload)
				}
			}
			for _, rule := range policy.Egress {
				if rule.ToWorkload != "" && !here[rule.ToWorkload] {
					report.on("goal "+goal.ID).refuse("workload.policy", "it names %q, so that goal is needed as well", rule.ToWorkload)
				}
			}
		}
	}
	if Failed(report.findings) {
		return nil
	}

	before := convert(append(slices.Clone(originals), others...), options, names, newReport())
	results := make(map[string]json.RawMessage)
	for _, object := range originals {
		results[object.key()] = object.Raw
	}
	var extra []*Object
	for _, object := range originals {
		if goal, there := names[object.scope()]; there && object.isWorkload() {
			extra = append(extra, changeOne(goal, goals, before, object, results, options, report)...)
		}
	}
	if Failed(report.findings) {
		return nil
	}

	var changed []*Object
	for _, object := range originals {
		if object.onlyRead() {
			changed = append(changed, object)
			continue
		}
		again, err := readObject(results[object.key()], object.Namespace, nil, report)
		if err != nil || len(again) != 1 {
			report.on(object.String()).refuse("", "it cannot be read any more: %v", err)
			continue
		}
		changed = append(changed, again[0])
	}
	changed = append(changed, extra...)
	checkObjects(names, goals, changed, others, options, report)
	if len(current) > 0 && !Failed(report.findings) {
		changed = ontoObjects(byKey, changed, current, report)
	}
	return slices.DeleteFunc(changed, (*Object).onlyRead)
}

// pair makes the objects of a goal as it was and as it is, in the same way.
func pair(was *app, goal control.Goal, goals []control.Goal, called map[string]calledAs, options Options, old, now *report) (before, after *made) {
	kind := was.object.Kind
	make := func(goal control.Goal, report *report) *made {
		maker := newExporter(goals, plainly(options), report)
		maker.called = called
		return maker.objects(inNamespace(goal, was.namespace()), kind)
	}
	before, after = make(was.goal, old), make(goal, now)
	earlier, isDeployment := before.workload.(*appsv1.Deployment)
	later, stillDeployment := after.workload.(*appsv1.Deployment)
	if isDeployment && stillDeployment && was.goal.Workload.Replace == goal.Workload.Replace {
		// It follows from the number of copies here, and somebody else may see it otherwise.
		later.Spec.Strategy = earlier.Spec.Strategy
	}
	return before, after
}

func changeOne(goal control.Goal, goals []control.Goal, before *importer, object *Object, results map[string]json.RawMessage, options Options, report *report) []*Object {
	on := report.on("goal " + goal.ID)
	was := before.app(object)
	old, now := newReport(), newReport()
	first, second := pair(was, goal, goals, before.names(), options, old, now)
	for _, finding := range now.findings {
		if !old.seen[finding] {
			report.add(finding)
		}
	}
	apply := func(target *Object, from, to metav1.Object) {
		result, err := patched(results[target.key()], from, to)
		if err != nil {
			on.refuse("", "%s cannot be changed: %v", target, err)
			return
		}
		results[target.key()] = result
	}
	apply(object, first.workload, second.workload)

	if len(objectDifferences(first.policy, second.policy)) > 0 {
		on.refuse("workload.policy", "it was changed, and in Kubernetes it is put together from every NetworkPolicy that counts for the app; change those")
	}
	if len(objectDifferences(first.ingress, second.ingress)) > 0 {
		on.refuse("route", "it was changed, and in Kubernetes other apps can be in the same Ingress; change that")
	}
	oldConfigs := configsOf(first)
	newConfigs := configsOf(second)
	for _, name := range sortedKeys(newConfigs) {
		content, there := oldConfigs[name]
		if there && content == newConfigs[name] {
			continue
		}
		origin, known := was.configs[name]
		if !there || !known {
			on.refuse("workload.configs", "%q is new, and it is not clear which ConfigMap it belongs into; add it there", name)
			continue
		}
		result, err := withEntry(results[origin.object.key()], origin.key, newConfigs[name])
		if err != nil {
			on.refuse("workload.configs", "%v", err)
			continue
		}
		results[origin.object.key()] = result
	}
	if first.service != nil && second.service != nil && !same(first.service, second.service) {
		from, to := first.service.Spec.Ports[0].Port, second.service.Spec.Ports[0].Port
		for _, source := range was.sources {
			service, is := source.typed.(*corev1.Service)
			if !is {
				continue
			}
			changed := service.DeepCopy()
			for index := range changed.Spec.Ports {
				port := &changed.Spec.Ports[index]
				if port.TargetPort.Type == intstr.String || port.TargetPort.IntVal != from && (port.TargetPort.IntVal != 0 || port.Port != from) {
					continue
				}
				port.TargetPort = intstr.FromInt32(to)
			}
			apply(source, service, changed)
		}
	}
	var extra []*Object
	for _, claim := range second.claims {
		if !slices.ContainsFunc(first.claims, func(each *corev1.PersistentVolumeClaim) bool { return each.Name == claim.Name }) {
			made, err := fromTyped(claim)
			if err != nil {
				on.refuse("workload.volumes", "%v", err)
				continue
			}
			extra = append(extra, made)
		}
	}
	return extra
}

func configsOf(m *made) map[string]string {
	if m.config == nil {
		return nil
	}
	return m.config.Data
}

// patched applies the difference between two objects to a third one, with the rules that
// kubectl apply has for lists: containers go by their name, ports by their number.
func patched(original json.RawMessage, from, to metav1.Object) (json.RawMessage, error) {
	before, err := json.Marshal(from)
	if err != nil {
		return nil, err
	}
	after, err := json.Marshal(to)
	if err != nil {
		return nil, err
	}
	patch, err := strategicpatch.CreateTwoWayMergePatch(before, after, from)
	if err != nil {
		return nil, err
	}
	if string(patch) == "{}" {
		return original, nil
	}
	return applied(original, patch, from)
}

// applied applies a patch and takes out its directives. They are meant for what is there
// already, and stay behind in what the patch has added.
func applied(original json.RawMessage, patch []byte, typed any) (json.RawMessage, error) {
	raw, err := strategicpatch.StrategicMergePatch(original, patch, typed)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	withoutDirectives(object)
	return json.Marshal(object)
}

func withEntry(raw json.RawMessage, key, content string) (json.RawMessage, error) {
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	data, _ := object["data"].(map[string]any)
	if data == nil {
		return nil, fmt.Errorf("the ConfigMap has no entries")
	}
	data[key] = content
	return json.Marshal(object)
}

func same(a, b any) bool {
	one, err1 := json.Marshal(a)
	other, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(one) == string(other)
}

// checkObjects makes goals from the changed objects and compares what those become with what
// the goals become.
func checkObjects(names known, goals []control.Goal, changed, others []*Object, options Options, report *report) {
	again := convert(append(slices.Clone(changed), others...), options, names, newReport())
	for _, object := range changed {
		goal, there := names[object.scope()]
		if !there || !object.isWorkload() {
			continue
		}
		a := again.app(object)
		got, wanted := pair(a, goal, goals, again.names(), options, newReport(), newReport())
		for _, each := range []struct {
			name string
			a, b any
		}{
			{object.Kind, got.workload, wanted.workload}, {"ConfigMap", got.config, wanted.config},
			{"Service", got.service, wanted.service}, {"NetworkPolicy", got.policy, wanted.policy},
		} {
			for _, path := range objectDifferences(each.a, each.b) {
				report.on("goal "+goal.ID).refuse("", "a change that shows in %s %s cannot be put into the objects it was made from; change those instead", each.name, path)
			}
		}
	}
}

func objectDifferences(a, b any) []string {
	var one, other any
	for _, each := range []struct {
		from any
		to   *any
	}{{a, &one}, {b, &other}} {
		raw, err := json.Marshal(each.from)
		if err != nil || json.Unmarshal(raw, each.to) != nil {
			return []string{"(unreadable)"}
		}
	}
	return differences("", "", sortedLists(one), sortedLists(other))
}

// sortedLists puts named entries into one order, because it means nothing in an object.
func sortedLists(value any) any {
	switch value := value.(type) {
	case map[string]any:
		for key, each := range value {
			value[key] = sortedLists(each)
		}
	case []any:
		for index := range value {
			value[index] = sortedLists(value[index])
		}
		name := func(entry any) string {
			object, _ := entry.(map[string]any)
			for _, key := range []string{"name", "mountPath", "containerPort"} {
				if text, there := object[key]; there {
					return fmt.Sprint(text)
				}
			}
			return ""
		}
		slices.SortStableFunc(value, func(a, b any) int { return strings.Compare(name(a), name(b)) })
	}
	return value
}

// ontoObjects puts what is new into the objects as they are now.
func ontoObjects(originals map[string]*Object, changed, current []*Object, report *report) []*Object {
	now := make(map[string]*Object)
	for _, object := range current {
		now[object.key()] = object
	}
	var merged []*Object
	for _, object := range changed {
		original, mine := originals[object.key()], now[object.key()]
		if original == nil || object.onlyRead() {
			merged = append(merged, object)
			continue
		}
		on := report.on(object.String())
		if mine == nil {
			on.refuse("", "it is not among the objects as they are now")
			continue
		}
		raw, err := mergedRaw(original.Raw, object.Raw, mine.Raw, object.typed)
		if err != nil {
			on.refuse("", "%v", err)
			continue
		}
		result, err := readObject(raw, object.Namespace, nil, report)
		if err != nil || len(result) != 1 {
			on.refuse("", "it cannot be read any more: %v", err)
			continue
		}
		merged = append(merged, result[0])
	}
	return merged
}

// mergedRaw applies the change from one version of an object to another one to a third, which
// somebody else has made of the first. CreateThreeWayMergePatch does something else: it is
// made for kubectl apply, where what is in the file counts and the rest is put back.
func mergedRaw(original, changed, current json.RawMessage, typed metav1.Object) (json.RawMessage, error) {
	patch, err := strategicpatch.CreateTwoWayMergePatch(original, changed, typed)
	if err != nil {
		return nil, err
	}
	other, err := strategicpatch.CreateTwoWayMergePatch(original, current, typed)
	if err != nil {
		return nil, err
	}
	var ours, theirs map[string]any
	if err := json.Unmarshal(patch, &ours); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(other, &theirs); err != nil {
		return nil, err
	}
	schema, err := strategicpatch.NewPatchMetaFromStruct(typed)
	if err != nil {
		return nil, err
	}
	// The order of a list is written into a patch, and the check does not know what that is.
	withoutDirectives(ours)
	withoutDirectives(theirs)
	clash, err := strategicpatch.MergingMapsHaveConflicts(ours, theirs, schema)
	if err != nil {
		return nil, err
	}
	if clash {
		return nil, fmt.Errorf("it was changed here and there; decide which one counts: %s and %s", patch, other)
	}
	return applied(current, patch, typed)
}

func withoutDirectives(patch map[string]any) {
	for key, value := range patch {
		if strings.HasPrefix(key, "$setElementOrder/") || key == "$retainKeys" {
			delete(patch, key)
			continue
		}
		switch value := value.(type) {
		case map[string]any:
			withoutDirectives(value)
		case []any:
			for _, each := range value {
				if object, is := each.(map[string]any); is {
					withoutDirectives(object)
				}
			}
		}
	}
}

// fromTyped turns an object that was made here into one like those that are read, through the
// same strict reader.
func fromTyped(typed metav1.Object) (*Object, error) {
	raw, err := json.Marshal(typed)
	if err != nil {
		return nil, err
	}
	var content map[string]any
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, err
	}
	tidy(content)
	if raw, err = json.Marshal(content); err != nil {
		return nil, err
	}
	checked := newReport()
	objects, err := readObject(raw, DefaultNamespace, nil, checked)
	if err != nil {
		return nil, err
	}
	if len(checked.findings) > 0 {
		return nil, fmt.Errorf("%s", checked.findings[0])
	}
	objects[0].document = raw
	return objects[0], nil
}

// tidy takes out what the types write although nobody has said it.
func tidy(content map[string]any) {
	delete(content, "status")
	for key, value := range content {
		switch value := value.(type) {
		case nil:
			delete(content, key)
		case map[string]any:
			tidy(value)
			if len(value) == 0 && (key == "resources" || key == "strategy" || key == "updateStrategy") {
				delete(content, key)
			}
		case []any:
			for _, each := range value {
				if object, is := each.(map[string]any); is {
					tidy(object)
				}
			}
		}
	}
}

// JSON returns the object as it is to be written.
func (o *Object) JSON() json.RawMessage {
	if o.document != nil {
		return o.document
	}
	return o.Raw
}

// Write writes objects as one stream of YAML documents.
func Write(to io.Writer, objects []*Object) error {
	for index, object := range objects {
		text, err := yaml.JSONToYAML(object.JSON())
		if err != nil {
			return fmt.Errorf("write %s: %w", object, err)
		}
		if index > 0 {
			if _, err := io.WriteString(to, "---\n"); err != nil {
				return err
			}
		}
		if _, err := to.Write(text); err != nil {
			return err
		}
	}
	return nil
}
