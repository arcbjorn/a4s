package kube

import (
	"bytes"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
)

// through writes objects as YAML and reads them again, as a file does.
func through(t testing.TB, objects []*Object) []*Object {
	t.Helper()
	var text bytes.Buffer
	if err := Write(&text, objects); err != nil {
		t.Fatal(err)
	}
	read, findings, err := Read(&text, "", nil)
	if err != nil || len(findings) > 0 {
		t.Fatalf("read what was written: %v %v\n%s", err, findings, text.String())
	}
	return read
}

func fine(t testing.TB, findings []Finding) {
	t.Helper()
	if Failed(findings) {
		t.Fatalf("refused:\n%s", Summary(slices.DeleteFunc(findings, func(f Finding) bool { return f.Level != Refused })))
	}
}

func equalGoals(t testing.TB, want, got []control.Goal) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%d goals became %d", len(want), len(got))
	}
	for i := range want {
		if !want[i].Equal(got[i]) {
			a, _ := Document(want[i])
			b, _ := Document(got[i])
			t.Fatalf("goal %s came back as another one\nwas:\n%s\nis:\n%s", want[i].ID, a, b)
		}
	}
}

// podOf finds the pod of a workload that was read.
func podOf(object metav1.Object) *corev1.PodSpec {
	switch typed := object.(type) {
	case *appsv1.Deployment:
		return &typed.Spec.Template.Spec
	case *appsv1.StatefulSet:
		return &typed.Spec.Template.Spec
	case *appsv1.DaemonSet:
		return &typed.Spec.Template.Spec
	case *batchv1.Job:
		return &typed.Spec.Template.Spec
	case *batchv1.CronJob:
		return &typed.Spec.JobTemplate.Spec.Template.Spec
	}
	return nil
}

// edited changes an object the way kubectl edit does.
func edited(t testing.TB, objects []*Object, change func(metav1.Object)) []*Object {
	t.Helper()
	result := slices.Clone(objects)
	for i, object := range result {
		typed := reflect.ValueOf(object.typed).MethodByName("DeepCopy").Call(nil)[0].Interface().(metav1.Object)
		change(typed)
		made, err := fromTyped(typed)
		if err != nil {
			t.Fatal(err)
		}
		result[i] = made
	}
	return result
}

func FuzzGoalsComeBack(f *testing.F) {
	for seed := range uint64(60) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		t.Parallel()
		r := random{rand.New(rand.NewPCG(seed, 7))}
		goals := r.goals()
		validated := newReport()
		if validate(goals, validated); Failed(validated.findings) {
			t.Fatalf("seed %d makes no goal that a server takes: %s", seed, Summary(validated.findings))
		}
		options := Options{IngressNamespace: "ingress"}
		objects, findings := ToObjects(goals, nil, options)
		fine(t, findings)
		objects = through(t, objects)

		back, findings := ToGoals(objects, nil, Options{})
		fine(t, findings)
		equalGoals(t, goals, back)

		// Somebody changes the image and the memory of one app in Kubernetes.
		target := goals[r.IntN(len(goals))]
		image := "registry.example.com/new@sha256:" + strings.Repeat("a", 64)
		changed := edited(t, objects, func(object metav1.Object) {
			pod := podOf(object)
			if pod == nil || object.GetName() != target.Workload.Name {
				return
			}
			pod.Containers[0].Image = image
			pod.Containers[0].Resources.Limits[corev1.ResourceMemory] = mebibytes(9000)
			pod.Containers[0].Resources.Requests[corev1.ResourceMemory] = mebibytes(9000)
		})
		back, findings = ToGoals(through(t, changed), nil, Options{})
		fine(t, findings)
		want := slices.Clone(goals)
		for i := range want {
			if want[i].ID != target.ID {
				continue
			}
			want[i] = want[i].Clone()
			w := &want[i].Workload
			if !w.Grouped() {
				w.Image, w.Resources.MemoryMB = image, 9000
				continue
			}
			c := &w.Containers[0]
			if c.Limits == (control.Resources{}) {
				// The limits are written out in Kubernetes. Raising both is the same goal.
				continue
			}
			c.Image, c.Requests.MemoryMB, c.Limits.MemoryMB = image, 9000, 9000
		}
		for i := range want {
			if want[i].ID == target.ID && want[i].Workload.Grouped() && want[i].Workload.Containers[0].Image != image {
				c := back[i].Workload.Containers[0]
				if c.Image != image || c.Requests.MemoryMB != 9000 || c.UsableResources().MemoryMB != 9000 {
					t.Fatalf("the change did not arrive: %+v", c)
				}
				want[i] = back[i]
			}
		}
		equalGoals(t, want, back)
	})
}

// FuzzObjectsComeBack starts from Kubernetes: the objects are the original, and a goal keeps them.
func FuzzObjectsComeBack(f *testing.F) {
	for seed := range uint64(60) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		t.Parallel()
		r := random{rand.New(rand.NewPCG(seed, 11))}
		goals := r.goals()
		for i := range goals {
			// What Kubernetes leaves open is refused when a goal is made from it.
			w := &goals[i].Workload
			if !w.Grouped() {
				w.User = "1000:1000"
			}
			goals[i].Constraints.RequiredLabels = nil
		}
		// Made without the goal in it, they are objects like anybody writes them.
		made, findings := ToObjects(goals, nil, Options{Plain: true, IngressNamespace: "ingress"})
		fine(t, findings)
		objects := through(t, made)
		versions := map[string]string{"login": sealed, "key.file": sealed, "raw": sealed}
		options := Options{Secrets: versions, RouteNode: "one"}
		first, findings := ToGoals(objects, nil, options)
		fine(t, findings)

		// Through a file, and back without any change.
		var read []control.Goal
		for _, goal := range first {
			text, err := Document(goal)
			if err != nil {
				t.Fatal(err)
			}
			again, err := decodeGoal(text)
			if err != nil {
				t.Fatal(err)
			}
			read = append(read, again)
		}
		back, findings := ToObjects(read, nil, Options{})
		fine(t, findings)
		sameObjects(t, objects, back)

		// Somebody changes the image of one goal. Only that is another one in Kubernetes.
		at := r.IntN(len(read))
		image := "registry.example.com/new@sha256:" + strings.Repeat("b", 64)
		read[at] = read[at].Clone()
		read[at].Workload.Containers[0].Image = image
		back, findings = ToObjects(read, nil, Options{})
		fine(t, findings)
		want := edited(t, objects, func(object metav1.Object) {
			pod := podOf(object)
			if pod == nil || !isOf(read[at], object) {
				return
			}
			// The first container of a goal is the one that a Service leads to.
			for i := range pod.Containers {
				if pod.Containers[i].Name == read[at].Workload.Containers[0].Name {
					pod.Containers[i].Image = image
				}
			}
		})
		sameObjects(t, want, back)
	})
}

func isOf(goal control.Goal, object metav1.Object) bool {
	namespace := object.GetNamespace()
	if namespace == "" {
		namespace = DefaultNamespace
	}
	return goal.Workload.Name == scoped(namespace, object.GetName())
}

func sameObjects(t testing.TB, want, got []*Object) {
	t.Helper()
	index := make(map[string]*Object)
	for _, object := range got {
		index[object.key()] = object
	}
	if len(want) != len(got) {
		t.Fatalf("%d objects became %d", len(want), len(got))
	}
	for _, object := range want {
		other := index[object.key()]
		if other == nil {
			t.Fatalf("%s is gone", object)
		}
		if paths := objectDifferences(object.Raw, other.Raw); len(paths) > 0 {
			t.Fatalf("%s is another one in %v\nwas: %s\nis:  %s", object, paths, object.Raw, other.Raw)
		}
	}
}

// FuzzShort holds that the two forms of a workload can be turned into each other.
func FuzzShort(f *testing.F) {
	for seed := range uint64(200) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		t.Parallel()
		r := random{rand.New(rand.NewPCG(seed, 13))}
		for _, goal := range r.goals() {
			if goal.Workload.Grouped() {
				continue
			}
			back, fits := short(long(goal))
			if !fits {
				t.Fatalf("seed %d: the long form cannot be shortened again", seed)
			}
			equalGoals(t, []control.Goal{goal}, []control.Goal{back})
		}
	})
}

func FuzzEscape(f *testing.F) {
	for _, text := range []string{"", "$", "$$", "$(A)", "$$(A)", "$$$(A)", "a$(A", "$(A)$$", "$()", "$ (A)"} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		got := expand(escape(text), func(string) (string, bool) { return "WRONG", true })
		if got != text {
			t.Fatalf("%q was written as %q and is read as %q", text, escape(text), got)
		}
	})
}
