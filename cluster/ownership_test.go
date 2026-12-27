package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttest "k8s.io/client-go/testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/server"
)

// stepped is a controller that only does something when it is told to, so that a test decides what
// happens between two steps.
type stepped struct {
	*Controller
	t       *testing.T
	client  *fake.Clientset
	plane   *inMemory
	watcher *Watcher
	// ends says how a copy that runs once ends, and copies which ones there have been of each app.
	ends   map[string]int
	copies map[string]map[string]bool
}

func newStepped(t *testing.T, objects ...runtime.Object) *stepped {
	t.Helper()
	client := fake.NewClientset(append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}})...)
	statusOnly(client)
	plane := newControlPlane(t, func(config *server.Config) {
		all := &config.Workloads.Grants[0]
		all.Goal, all.Workload, all.ReplaceStateful, all.EndStateful = "*", "*", true, true
	})
	watcher, err := NewWatcher(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	s := &stepped{Controller: newController(t, client, plane), t: t, client: client, plane: plane, watcher: watcher}
	s.ends, s.copies = map[string]int{}, map[string]map[string]bool{}
	plane.executor.JobExit = func(allocation control.Allocation) (bool, int) {
		code, over := s.ends[allocation.ID]
		return over, code
	}
	s.Now, s.told, s.missing = time.Now, map[string]string{}, map[string]time.Time{}
	return s
}

// statusOnly lets a status bring nothing but the status, as the API does. The fake one would also take back
// what somebody else has changed in the meantime.
func statusOnly(client *fake.Clientset) {
	client.PrependReactor("update", "pods", func(action clienttest.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		given := action.(clienttest.UpdateAction).GetObject().(*corev1.Pod)
		pods := corev1.SchemeGroupVersion.WithResource("pods")
		held, err := client.Tracker().Get(pods, given.Namespace, given.Name)
		if err != nil {
			return true, nil, err
		}
		stored := held.(*corev1.Pod).DeepCopy()
		stored.Status = given.Status
		return true, stored, client.Tracker().Update(pods, stored, given.Namespace)
	})
}

// look converts what there is, and step brings everything together once.
func (s *stepped) look() { s.convert(s.watcher.Snapshot()) }

func (s *stepped) step() {
	s.t.Helper()
	if err := s.round(s.t.Context(), s.watcher); err != nil {
		s.t.Fatal(err)
	}
	for id, held := range s.plane.Server.World().Allocations {
		if s.copies[id] == nil {
			s.copies[id] = map[string]bool{}
		}
		s.copies[id][held.UID] = true
	}
}

// until repeats both until something holds.
func (s *stepped) until(what string, holds func() bool) {
	s.t.Helper()
	for range 60 {
		s.look()
		s.step()
		if holds() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.t.Fatalf("never: %s", what)
}

func (s *stepped) seen(what string, holds func() bool) {
	s.t.Helper()
	for range 200 {
		if holds() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("the watcher never saw: %s", what)
}

func (s *stepped) pod(namespace, name string) *corev1.Pod {
	pod, err := s.client.CoreV1().Pods(namespace).Get(s.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return pod
}

func (s *stepped) put(pod *corev1.Pod) {
	s.t.Helper()
	if err := s.client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), pod, pod.Namespace); err != nil {
		s.t.Fatal(err)
	}
}

// mark deletes a pod the way the API does it for one on a node.
func (s *stepped) mark(namespace, name string) {
	s.t.Helper()
	marked := s.pod(namespace, name).DeepCopy()
	marked.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	s.put(marked)
	s.seen("the deletion", func() bool {
		held := s.watcher.Pod(namespace, name)
		return held != nil && held.DeletionTimestamp != nil
	})
}

func (s *stepped) replace(namespace, name string, next *corev1.Pod) {
	s.t.Helper()
	if err := s.client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), namespace, name); err != nil {
		s.t.Fatal(err)
	}
	if err := s.client.Tracker().Add(next); err != nil {
		s.t.Fatal(err)
	}
	s.seen("the next pod", func() bool { held := s.watcher.Pod(namespace, name); return held != nil && held.UID == next.UID })
}

func onNode(namespace, name, uid string, policy corev1.RestartPolicy) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uid), Labels: map[string]string{"app": name}},
		Spec: corev1.PodSpec{NodeName: "one", RestartPolicy: policy, Containers: []corev1.Container{{Name: "a", Image: "example.com/web:1"}}}}
}

func (s *stepped) runs(name string) int { return len(s.copies[name+"-0"]) }

// A job runs once, whatever changes about its goal later: a token, a Service that selects it, or the version
// of this program.
func TestWhatRanOnceNeverRunsAgain(t *testing.T) {
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "migrate", Namespace: "shop", UID: "a"}}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "migrate", Namespace: "shop", UID: "1", Generation: 1}, Spec: batchv1.JobSpec{
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"job": "migrate"}}, Spec: corev1.PodSpec{
			ServiceAccountName: "migrate", RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "a", Image: "example.com/web:1"}}}}}}
	s := newStepped(t, account, job, onNode("shop", "once", "2", corev1.RestartPolicyNever))
	s.client.PrependReactor("create", "serviceaccounts", func(action clienttest.Action) (bool, runtime.Object, error) {
		return action.GetSubresource() == "token", &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: "word",
			ExpirationTimestamp: metav1.Time{Time: s.Now().Add(365 * 24 * time.Hour)}}}, nil
	})
	s.until("both run", func() bool { return s.runs("shop-migrate") == 1 && s.runs("shop-once") == 1 })

	// While it runs, the API becomes reachable. The job goes on as it began.
	s.Options.API, s.Options.Accounts = "172.30.42.1:6443", s.watcher.Accounts
	before := s.plane.Server.World().Allocations["shop-migrate-0"]
	for range 4 {
		s.look()
		s.step()
	}
	if now := s.plane.Server.World().Allocations["shop-migrate-0"]; before == nil || now == nil || now.UID != before.UID {
		t.Fatalf("a job that runs was replaced: %+v, %+v", before, now)
	}
	s.ends["shop-migrate-0"], s.ends["shop-once-0"] = 0, 0
	s.until("both are over", func() bool {
		held, err := s.client.BatchV1().Jobs("shop").Get(t.Context(), "migrate", metav1.GetOptions{})
		return err == nil && finished(held) && s.pod("shop", "once").Status.Phase == corev1.PodSucceeded
	})

	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: "shop"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "once"}, Ports: []corev1.ServicePort{{Port: 80}}}}
	if _, err := s.client.CoreV1().Services("shop").Create(t.Context(), service, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return time.Now().Add(310 * 24 * time.Hour) } // a new token is due
	for range 6 {
		s.look()
		s.step()
		time.Sleep(20 * time.Millisecond)
	}
	// Nor does it when a4s has lost the goals.
	for _, goal := range s.plane.Server.Goals() {
		if err := s.plane.Remove(goal.ID, "lost"); err != nil {
			t.Fatal(err)
		}
	}
	s.until("they are gone", func() bool { return len(s.plane.Server.Goals()) == 0 })
	for range 4 {
		s.look()
		s.step()
	}
	if goals := s.plane.Server.Goals(); len(goals) != 0 {
		t.Errorf("%s was given to a4s again", goals[0].ID)
	}
	if first, second := s.runs("shop-migrate"), s.runs("shop-once"); first != 1 || second != 1 {
		t.Errorf("the job ran %d times, and the pod %d times", first, second)
	}
}

// Whoever creates a pod again wants another one, even if nothing about it is different.
func TestTheNextPodOfANameIsAnotherOne(t *testing.T) {
	s := newStepped(t, onNode("shop", "once", "1", corev1.RestartPolicyNever), onNode("shop", "db", "2", corev1.RestartPolicyAlways))
	ready := func(pod *corev1.Pod) bool {
		return pod != nil && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue })
	}
	s.until("both run", func() bool { return s.runs("shop-once") == 1 && ready(s.pod("shop", "db")) })
	s.ends["shop-once-0"] = 0
	s.until("it has ended", func() bool { return s.pod("shop", "once").Status.Phase == corev1.PodSucceeded })
	first := s.plane.Server.World().Allocations["shop-db-0"].UID
	delete(s.ends, "shop-once-0")

	next := onNode("shop", "once", "3", corev1.RestartPolicyNever)
	next.CreationTimestamp = metav1.Now()
	s.replace("shop", "once", next)
	same := onNode("shop", "db", "4", corev1.RestartPolicyAlways)
	same.CreationTimestamp = metav1.Now()
	s.replace("shop", "db", same)
	s.look()
	s.step()
	if phase := s.pod("shop", "once").Status.Phase; phase == corev1.PodSucceeded {
		t.Error("the next pod is said to have ended as the one before did")
	}
	s.until("they run", func() bool {
		return s.runs("shop-once") == 2 && ready(s.pod("shop", "db"))
	})
	if s.plane.Server.World().Allocations["shop-db-0"].UID == first {
		t.Error("the next pod was given the copy of the one before")
	}
	s.ends["shop-once-0"] = 0
	s.until("it is over", func() bool { return s.pod("shop", "once").Status.Phase == corev1.PodSucceeded })
}

// a4s still knows of a run and of a copy when their goal has gone. The next pod of that name has nothing to do
// with either.
func TestTheRestOfThePodBefore(t *testing.T) {
	pod := onNode("shop", "once", "2", corev1.RestartPolicyNever)
	pod.CreationTimestamp, pod.Status.Phase = metav1.Now(), corev1.PodPending
	s := newStepped(t, pod)
	s.look()
	a, before := s.apps[0], time.Now().Add(-time.Minute)
	a.held, a.state = true, server.GoalState{Goal: a.Goal, AcceptedAt: time.Now()}
	world := control.World{ObservedAt: time.Now(), Jobs: map[string]*control.JobRun{"shop-once": {JobTerms: control.JobTerms{Slot: before, Completions: 1, Deadline: control.Duration(time.Hour)},
		StartedAt: before, Succeeded: []int{0}}}}
	show := func() corev1.PodStatus {
		t.Helper()
		if err := s.barePod(t.Context(), a, a.pod(), world, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		return s.pod("shop", "once").Status
	}
	if status := show(); status.Phase != corev1.PodPending {
		t.Errorf("it has the end of the run before: %s", status.Phase)
	}
	world.Allocations = map[string]*control.Allocation{"shop-once-0": {ID: "shop-once-0", Workload: "shop-once", Phase: control.AllocationRunning, Address: "10.0.0.9", CreatedAt: before}}
	if status := show(); status.Phase != corev1.PodPending || status.PodIP != "" {
		t.Errorf("it is shown with the copy before: %+v", status)
	}
	world.Allocations["shop-once-0"].CreatedAt = time.Now()
	if status := show(); status.Phase != corev1.PodRunning || status.PodIP != "10.0.0.9" {
		t.Errorf("its own copy is not shown: %+v", status)
	}
}

// The API answers a moment before it has made its first namespaces.
func TestAnAPIThatHasJustBegun(t *testing.T) {
	client := fake.NewClientset()
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "a"}}, metav1.CreateOptions{})
	}()
	if same, err := SameStore(t.Context(), client, newControlPlane(t), t.TempDir()+"/store", false); err != nil || !same {
		t.Errorf("same %t, %v", same, err)
	}
}

// The API lets a pod go at once that has ended. So one that is to run always never says that it has.
func TestAPodThatIsToRunAlwaysNeverEnds(t *testing.T) {
	s := newStepped(t)
	for policy, want := range map[corev1.RestartPolicy]corev1.PodPhase{"": corev1.PodRunning, corev1.RestartPolicyAlways: corev1.PodRunning, corev1.RestartPolicyOnFailure: corev1.PodRunning} {
		pod := onNode("shop", "db", "1", policy)
		stopped := &control.Allocation{ID: "shop-db-0", Phase: control.AllocationStopped, ExitCode: 1, Restarts: 3}
		s.podStatus(pod, &app{typed: pod}, stopped, control.World{ObservedAt: time.Now()})
		if state := pod.Status.ContainerStatuses[0].State; pod.Status.Phase != want || state.Waiting == nil || state.Waiting.Reason != "CrashLoopBackOff" {
			t.Errorf("policy %q: phase %s, state %+v", policy, pod.Status.Phase, state)
		}
	}
}

// A pod can be deleted in the very round that gives a4s its goal. It is there until that is undone.
func TestADeletionDuringTheFirstRoundWaits(t *testing.T) {
	s := newStepped(t, onNode("shop", "db", "1", corev1.RestartPolicyAlways))
	s.look()
	plane := s.Server
	s.Server = idle{submitting{ControlPlane: plane, then: func(control.Goal) { s.mark("shop", "db") }}, s.plane}
	s.step()
	if len(s.plane.Server.Goals()) != 1 || len(s.plane.Server.World().Allocations) != 0 {
		t.Fatal("this is not the moment that was meant")
	}
	if s.pod("shop", "db") == nil {
		t.Fatal("the pod is said to be gone, and its goal is there")
	}
	s.Server = plane
	s.until("it is gone", func() bool { return s.pod("shop", "db") == nil })
	if world := s.plane.Server.World(); world.Allocations["shop-db-0"] != nil {
		t.Error("its copy still runs")
	}
	// What was known before the deletion starts nothing any more.
	s2 := newStepped(t, onNode("shop", "db", "1", corev1.RestartPolicyAlways))
	s2.look()
	s2.mark("shop", "db")
	s2.step()
	if len(s2.plane.Server.Goals()) != 0 {
		t.Error("a pod that is being deleted was started")
	}
}

// idle has taken a goal and not begun with it yet.
type idle struct {
	submitting
	plane *inMemory
}

func (i idle) World() (control.World, error) { return i.plane.Server.World(), nil }

type submitting struct {
	ControlPlane
	then func(control.Goal)
}

func (s submitting) Submit(goal control.Goal) error {
	err := s.ControlPlane.Submit(goal)
	s.then(goal)
	return err
}

// Two namespaces can come to one name. It stays with whoever has it, and so does the data.
func TestANameStaysWithItsNamespace(t *testing.T) {
	data := func(pod *corev1.Pod, claim string) *corev1.Pod {
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
		pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}
		return pod
	}
	claim := func(namespace, name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}
	// "shop-x/db" sorts before "shop/x-db", and is second here.
	s := newStepped(t, data(onNode("shop", "x-db", "1", corev1.RestartPolicyAlways), "x-db"), claim("shop", "x-db"), claim("shop-x", "db"),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-x"}})
	s.until("it runs", func() bool { return s.pod("shop", "x-db").Status.Phase == corev1.PodRunning })
	first := s.plane.Server.World().Allocations["shop-x-db-0"].UID
	add := func(pod *corev1.Pod) {
		t.Helper()
		if err := s.client.Tracker().Add(pod); err != nil {
			t.Fatal(err)
		}
		s.seen("the pod", func() bool { return s.watcher.Pod(pod.Namespace, pod.Name) != nil })
	}
	add(data(onNode("shop-x", "db", "2", corev1.RestartPolicyAlways), "db"))
	for range 5 {
		s.look()
		s.step()
	}
	if now := s.plane.Server.World().Allocations["shop-x-db-0"]; now == nil || now.UID != first {
		t.Fatal("another namespace has taken over the app")
	}
	if status := s.pod("shop-x", "db").Status; status.PodIP != "" || status.Phase == corev1.PodRunning {
		t.Errorf("it is shown as the one of the other namespace: %+v", status)
	}
	if _, known := s.pods.log("shop-x", "db", "a"); known {
		t.Error("the log of the other namespace can be read")
	}
	if goal, _ := s.plane.GoalState("shop-x-db"); goal.Goal.Kubernetes.Object != "Pod/x-db" || goal.Goal.Kubernetes.Namespace != "shop" {
		t.Errorf("the goal says it is from %+v", goal.Goal.Kubernetes)
	}

	// It can still change, too.
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "shop"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "x-db"}, Ports: []corev1.ServicePort{{Port: 80}}}}
	if _, err := s.client.CoreV1().Services("shop").Create(t.Context(), service, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s.until("its goal has the name of the Service", func() bool {
		goal, _ := s.plane.GoalState("shop-x-db")
		return len(goal.Goal.Workload.Names) == 1
	})

	// The app goes, and its data stays. That is not for the other one either.
	s.mark("shop", "x-db")
	s.until("the first one is gone", func() bool { return s.pod("shop", "x-db") == nil })
	for range 5 {
		s.look()
		s.step()
	}
	if goals := s.plane.Server.Goals(); len(goals) != 0 {
		t.Errorf("the data of another namespace went to %s", goals[0].Kubernetes.Object)
	}
	add(data(onNode("shop-x", "other", "3", corev1.RestartPolicyAlways), "db"))
	for range 5 {
		s.look()
		s.step()
	}
	if goals := s.plane.Server.Goals(); len(goals) != 0 {
		t.Errorf("the data of another namespace went to %s, which has another name", goals[0].Kubernetes.Object)
	}
	// Deleting the one that never ran is confirmed.
	s.mark("shop-x", "db")
	s.until("the second one is gone too", func() bool { return s.pod("shop-x", "db") == nil })
}

// What a goal of a namespace is, for Names.
func goalOfNamespace(namespace, object string, volumes ...control.VolumeRef) control.Goal {
	id := namespace + "-" + strings.ToLower(object[strings.IndexByte(object, '/')+1:])
	return control.Goal{ID: id, Kubernetes: &control.KubernetesForm{Namespace: namespace, Object: object, Live: true}, Workload: control.WorkloadSpec{Name: id, Volumes: volumes}}
}

func TestVolumesOfNamespaces(t *testing.T) {
	path := t.TempDir() + "/names.json"
	if err := (&Names{Path: path}).Took(goalOfNamespace("shop", "StatefulSet/a", control.VolumeRef{Name: "shop-db", Each: true}), nil); err != nil {
		t.Fatal(err)
	}
	check := func(namespace string, volume control.VolumeRef) error {
		return (&Names{Path: path}).Check(goalOfNamespace(namespace, "Pod/b", volume))
	}
	for name, refused := range map[string]bool{"shop-db": true, "shop-db-1": true, "shop-db-x": false, "shop-d": false} {
		if err := check("other", control.VolumeRef{Name: name}); (err != nil) != refused {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := check("shop", control.VolumeRef{Name: "shop-db"}); err != nil {
		t.Errorf("its own: %v", err)
	}
	if err := check("other", control.VolumeRef{Name: "shop", Each: true}); err != nil {
		t.Errorf("a name in front of others: %v", err)
	}
}

// Names are given back when nobody needs them any more, and data that is older than this memory goes to the
// oldest claim for it.
func TestNamesAreReviewed(t *testing.T) {
	path := t.TempDir() + "/names.json"
	n := &Names{Path: path}
	space := func(name string) metav1.Object { return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}} }
	claim := func(namespace, name string, made int64) metav1.Object {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: metav1.Unix(made, 0)}}
	}
	world := control.World{Volumes: map[string]*control.Volume{"shop-x-db": {}, "shop-data-set-0-1": {}, "made": {}}}
	if err := n.Took(goalOfNamespace("shop", "Pod/never", control.VolumeRef{Name: "shop-never"}), nil); err != nil {
		t.Fatal(err)
	}
	if err := n.Took(goalOfNamespace("gone", "Pod/a", control.VolumeRef{Name: "made"}), nil); err != nil {
		t.Fatal(err)
	}
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "shop"}, Spec: appsv1.StatefulSetSpec{
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}}}
	objects := []metav1.Object{space("shop"), space("shop-x"), claim("shop-x", "db", 200), claim("shop", "x-db", 100), set}
	if err := n.Review(nil, world, objects); err != nil {
		t.Fatal(err)
	}
	want := names{Goals: map[string]goalOwner{"shop-never": {Namespace: "shop", Object: "Pod/never"}},
		Volumes: map[string]volumeOwner{"made": {Namespace: "gone"}, "shop-x-db": {Namespace: "shop"}, "shop-data-set-0": {Namespace: "shop", Each: true}}}
	again := &Names{Path: path}
	if _, _ = again.Goal(""); !reflect.DeepEqual(*again.held, want) {
		t.Errorf("it remembers %+v", *again.held)
	}
	// A goal that is there says itself whose it is.
	moved := goalOfNamespace("shop-x", "Pod/db", control.VolumeRef{Name: "shop-x-new"})
	if err := again.Review(map[string]control.Goal{moved.ID: moved}, world, objects); err != nil {
		t.Fatal(err)
	}
	if space, object := again.Goal("shop-x-db"); space != "shop-x" || object != "Pod/db" || again.held.Volumes["shop-x-new"].Namespace != "shop-x" {
		t.Errorf("it is from %s in %s", object, space)
	}
}

// An operator deletes a pod and creates it again. In between nobody else gets its name, its data or its log.
func TestANameIsKeptBetweenTwoPods(t *testing.T) {
	first, thief := onNode("shop", "x-db", "1", corev1.RestartPolicyAlways), onNode("shop-x", "db", "2", corev1.RestartPolicyAlways)
	s := newStepped(t, first, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-x"}})
	s.until("it runs", func() bool { return s.pod("shop", "x-db").Status.Phase == corev1.PodRunning })
	if err := s.client.Tracker().Add(thief); err != nil {
		t.Fatal(err)
	}
	s.seen("the other one", func() bool { return s.watcher.Pod("shop-x", "db") != nil })
	s.mark("shop", "x-db")
	s.until("it is gone", func() bool { return s.pod("shop", "x-db") == nil })
	for range 4 {
		s.look()
		s.step()
	}
	if goals := s.plane.Server.Goals(); len(goals) != 0 {
		t.Fatalf("the name went to %s in %s", goals[0].Kubernetes.Object, goals[0].Kubernetes.Namespace)
	}
	if _, known := s.pods.log("shop-x", "db", "a"); known {
		t.Error("the log of the one before can be read")
	}
	next := first.DeepCopy()
	next.UID = "3"
	if err := s.client.Tracker().Add(next); err != nil {
		t.Fatal(err)
	}
	s.seen("the next one", func() bool { return s.watcher.Pod("shop", "x-db") != nil })
	s.until("the next one runs", func() bool { return s.pod("shop", "x-db").Status.Phase == corev1.PodRunning })

	// With its namespace, the name is free, and what the log holds is still not for others.
	if err := os.WriteFile(filepath.Join(s.Names.Logs, "shop-x-db-0.a.log"), []byte("secret of shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.mark("shop", "x-db")
	s.until("it is gone too", func() bool { return s.pod("shop", "x-db") == nil })
	if err := s.client.CoreV1().Namespaces().Delete(t.Context(), "shop", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	s.until("the other one runs", func() bool { return s.pod("shop-x", "db").Status.Phase == corev1.PodRunning })
	place := httptest.NewServer((&Logs{Dir: s.Names.Logs, Controller: s.Controller, Log: slog.New(slog.DiscardHandler)}).handler())
	defer place.Close()
	log := func(query string) string {
		t.Helper()
		answer, err := http.Get(place.URL + "/containerLogs/shop-x/db/a" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer answer.Body.Close()
		text, err := io.ReadAll(answer.Body)
		if err != nil || answer.StatusCode != http.StatusOK {
			t.Fatalf("%s, %v", answer.Status, err)
		}
		return string(text)
	}
	if text := log(""); text != "" {
		t.Errorf("it reads %q", text)
	}
	file, err := os.OpenFile(filepath.Join(s.Names.Logs, "shop-x-db-0.a.log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("its own\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if all, tail := log(""), log("?tailLines=5"); all != "its own\n" || tail != "its own\n" {
		t.Errorf("it reads %q and %q", all, tail)
	}
}

// What a4s refuses reserves nothing.
func TestARefusedAppReservesNoName(t *testing.T) {
	refused := onNode("shop-x", "db", "1", corev1.RestartPolicyAlways)
	refused.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
	refused.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "db"}}}}
	s := newStepped(t, refused, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-x"}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop-x"}})
	s.Server = refusing{s.Server}
	for range 3 {
		s.look()
		s.step()
	}
	if s.apps[0].problem == "" {
		t.Fatal("this is not the state that was meant")
	}
	if space, _ := s.Names.Goal("shop-x-db"); space != "" || len(s.Names.held.Volumes) != 0 {
		t.Errorf("it has the name for %q, and the volumes %v", space, s.Names.held.Volumes)
	}
}

type refusing struct{ ControlPlane }

func (refusing) Submit(control.Goal) error { return errors.New("refused") }

// The annotation of a pod that shows a copy, on a pod of somebody else, changes nothing.
func TestAnAnnotationDeletesNoPod(t *testing.T) {
	s := newStepped(t, onNode("shop", "db", "1", corev1.RestartPolicyAlways))
	s.until("it runs", func() bool { return s.pod("shop", "db").Status.Phase == corev1.PodRunning })
	marked := s.pod("shop", "db").DeepCopy()
	marked.Annotations = map[string]string{copyAnnotation: "x"}
	s.put(marked)
	s.seen("the annotation", func() bool { return s.watcher.Pod("shop", "db").Annotations[copyAnnotation] != "" })
	for range 4 {
		s.look()
		s.step()
	}
	if s.pod("shop", "db") == nil || len(s.plane.Server.Goals()) != 1 {
		t.Error("the pod is gone")
	}
}

// Somebody named a pod like a goal from Git. It shows nothing of that, and can be deleted.
func TestAPodShowsNothingOfAGoalFromGit(t *testing.T) {
	s := newStepped(t, onNode("shop", "web", "1", corev1.RestartPolicyAlways))
	user := 1000
	goal := control.Goal{APIVersion: control.APIVersion, ID: "shop-web", Objective: "from Git", Constraints: control.Constraints{AllowedNodes: []string{"one"}},
		Workload: control.WorkloadSpec{Name: "shop-web", Replicas: 1, Policy: &control.NetworkPolicy{},
			Containers: []control.WorkloadContainer{{Name: "a", Image: "example.com/web@sha256:" + zeros, User: &control.ContainerUser{UID: &user, GID: &user}, Requests: control.Resources{CPUMillis: 10, MemoryMB: 16}}}}}
	if err := s.plane.Submit(goal); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		s.look()
		s.step()
	}
	if s.plane.Server.World().Allocations["shop-web-0"] == nil {
		t.Fatal("the goal from Git does not run")
	}
	if status := s.pod("shop", "web").Status; status.PodIP != "" || status.Phase == corev1.PodRunning {
		t.Errorf("status %+v", status)
	}
	if _, known := s.pods.log("shop", "web", "a"); known {
		t.Error("its log can be read")
	}
	s.mark("shop", "web")
	s.until("it is gone", func() bool { return s.pod("shop", "web") == nil })
	if len(s.plane.Server.Goals()) != 1 {
		t.Error("the goal from Git went with it")
	}

	// Nor does a Deployment of that name.
	one, labels := int32(1), map[string]string{"app": "web"}
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "2", Generation: 1}, Spec: appsv1.DeploymentSpec{
		Replicas: &one, Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "a", Image: "example.com/web:1"}}}}}}
	if _, err := s.client.AppsV1().Deployments("shop").Create(t.Context(), web, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	shown := func() appsv1.DeploymentStatus {
		held, err := s.client.AppsV1().Deployments("shop").Get(t.Context(), "web", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return held.Status
	}
	s.until("it says why not", func() bool {
		return slices.ContainsFunc(shown().Conditions, func(c appsv1.DeploymentCondition) bool { return strings.Contains(c.Message, "does not come from here") })
	})
	if status := shown(); status.Replicas != 0 || status.ReadyReplicas != 0 {
		t.Errorf("status %+v", status)
	}
	if _, known := s.pods.log("shop", "shop-web-0", "a"); known || s.pod("shop", "shop-web-0") != nil {
		t.Error("it shows the copy of the goal from Git")
	}
}

// Somebody else changes a pod in a way that is no news. Its status is written all the same.
func TestAPodThatSomebodyChangedKeepsItsStatus(t *testing.T) {
	s := newStepped(t, onNode("shop", "db", "1", corev1.RestartPolicyAlways))
	s.look()
	version := "1"
	s.client.PrependReactor("update", "pods", func(action clienttest.Action) (bool, runtime.Object, error) {
		if given := action.(clienttest.UpdateAction).GetObject().(*corev1.Pod); action.GetSubresource() == "status" && given.ResourceVersion != version {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, given.Name, fmt.Errorf("it is at %s", version))
		}
		return false, nil, nil
	})
	changed := s.pod("shop", "db").DeepCopy()
	changed.ResourceVersion, changed.OwnerReferences = version, []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Cluster", Name: "c", UID: "c"}}
	s.put(changed)
	s.seen("the owner", func() bool { return len(s.watcher.Pod("shop", "db").OwnerReferences) == 1 })
	for range 5 {
		s.step() // nobody looks at all objects again
	}
	if phase := s.pod("shop", "db").Status.Phase; phase != corev1.PodRunning {
		t.Errorf("it is %q", phase)
	}
}

// The API keeps whole seconds. What it gives back must not look different from what is written.
func TestAStatusIsWrittenOnce(t *testing.T) {
	s := newStepped(t, onNode("shop", "db", "1", corev1.RestartPolicyAlways))
	writes := 0
	s.client.PrependReactor("update", "pods", func(action clienttest.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		writes++
		raw, err := json.Marshal(action.(clienttest.UpdateAction).GetObject())
		if err != nil {
			return true, nil, err
		}
		stored := &corev1.Pod{}
		if err := json.Unmarshal(raw, stored); err != nil {
			return true, nil, err
		}
		return true, stored, s.client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), stored, "shop")
	})
	s.until("it runs", func() bool {
		pod := s.watcher.Pod("shop", "db")
		return pod != nil && pod.Status.Phase == corev1.PodRunning && len(pod.Status.ContainerStatuses) == 1 && pod.Status.ContainerStatuses[0].Ready
	})
	before := writes
	for range 5 {
		s.step()
	}
	if writes != before {
		t.Errorf("%d more writes of the same", writes-before)
	}
}

// One container holds on to connections that the API has closed, and to as many as it can get. Others still
// reach the API.
func TestNobodyIsShutOut(t *testing.T) {
	api, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	go func() {
		for {
			conn, err := api.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("hello"))
			_ = conn.Close()
		}
	}()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := free.Addr().String()
	free.Close()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Forward(ctx, at, api.Addr().String(), slog.New(slog.DiscardHandler)) }()
	defer func() { stop(); <-done }()
	hello := func(from string) string {
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}, Timeout: 2 * time.Second}
		conn, err := dialer.Dial("tcp", at)
		if err != nil {
			return err.Error()
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		answer := make([]byte, 5)
		if _, err := io.ReadFull(conn, answer); err != nil {
			return err.Error()
		}
		return string(answer)
	}
	eventually(t, "it listens", func() bool { return hello("127.0.0.9") == "hello" })
	held := 0
	for range forwardEach + 20 {
		if hello("127.0.0.2") == "hello" {
			held++
		}
	}
	if held != forwardEach {
		t.Errorf("one address has %d connections", held)
	}
	if got := hello("127.0.0.3"); got != "hello" {
		t.Errorf("another one is told %q", strings.TrimSpace(got))
	}
}
