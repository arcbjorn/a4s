package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttest "k8s.io/client-go/testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/server"
)

// An operator creates a pod, gives it another label, deletes it, and creates it again. In between
// nothing restarts, the names follow, and the pod is only gone once its copy is.
func TestAPodOfAnOperator(t *testing.T) {
	labels := map[string]string{"cluster": "pg"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pg-1", Namespace: "shop", UID: "1", Labels: labels, ResourceVersion: "1"}, Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "first", Image: "example.com/db:1"}},
		Containers: []corev1.Container{{Name: "db", Image: "example.com/db:1", Ports: []corev1.ContainerPort{{ContainerPort: 5432}},
			VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}},
		Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pg-1"}}}},
	}}
	service := func(name string, selector map[string]string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"}, Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Port: 5432}}}}
	}
	client := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}, pod,
		service("pg-r", labels), service("pg-rw", map[string]string{"cluster": "pg", "role": "primary"}),
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pg-1", Namespace: "shop"}})
	statusOnly(client)
	pods := client.CoreV1().Pods("shop")
	var mu sync.Mutex
	bound := ""
	client.PrependReactor("create", "pods", func(action clienttest.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "binding" {
			return false, nil, nil
		}
		binding := action.(clienttest.CreateAction).GetObject().(*corev1.Binding)
		held, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), "shop", binding.Name)
		if err != nil {
			return true, nil, err
		}
		put := held.(*corev1.Pod).DeepCopy()
		put.Spec.NodeName = binding.Target.Name
		mu.Lock()
		bound = binding.Target.Name
		mu.Unlock()
		return true, binding, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), put, "shop")
	})
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plane := newControlPlane(t, func(config *server.Config) { config.OperatorKeys = map[string]ed25519.PublicKey{"ops": public} })
	var ended bool
	client.PrependReactor("delete", "pods", func(action clienttest.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if plane.Server.World().Allocations["shop-pg-1-0"] != nil {
			t.Error("the pod is said to be gone, and its copy still runs")
		}
		ended = true
		return false, nil, nil
	})
	controller := newController(t, client, plane)
	ctx, stop := context.WithCancel(t.Context())
	watcher, err := NewWatcher(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- controller.Run(ctx, watcher) }()
	defer func() { stop(); <-done }()
	now := func() *corev1.Pod {
		held, err := pods.Get(ctx, "pg-1", metav1.GetOptions{})
		if err != nil {
			return &corev1.Pod{}
		}
		return held
	}
	ready := func(pod *corev1.Pod) bool {
		return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue })
	}
	eventually(t, "it runs", func() bool { return now().Status.Phase == corev1.PodRunning && ready(now()) })
	mu.Lock()
	if bound != "one" {
		t.Fatalf("it is on node %q", bound)
	}
	mu.Unlock()
	if status := now().Status; len(status.InitContainerStatuses) != 1 || status.InitContainerStatuses[0].State.Terminated == nil ||
		status.InitContainerStatuses[0].State.Terminated.ExitCode != 0 || status.PodIP == "" || len(status.ContainerStatuses) != 1 {
		t.Fatalf("status %+v", status)
	}
	goal := func() (names []string, there bool) {
		state, known := plane.GoalState("shop-pg-1")
		return state.Goal.Workload.Names, known
	}
	if names, _ := goal(); !slices.Equal(names, []string{"pg-r.shop.svc.cluster.local"}) {
		t.Fatalf("names %v", names)
	}
	copyBefore := plane.Server.World().Allocations["shop-pg-1-0"].UID

	labelled := now().DeepCopy()
	labelled.Labels = map[string]string{"cluster": "pg", "role": "primary"}
	if _, err := pods.Update(ctx, labelled, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the name of the primary one leads to it", func() bool { names, _ := goal(); return len(names) == 2 })
	time.Sleep(300 * time.Millisecond)
	if held := plane.Server.World().Allocations["shop-pg-1-0"]; held == nil || held.UID != copyBefore {
		t.Fatal("a label has replaced the copy")
	}

	// As the API does it for a pod on a node: first it is only marked.
	marked := now().DeepCopy()
	marked.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	marked.Finalizers = []string{"kept"}
	if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), marked, "shop"); err != nil {
		t.Fatal(err)
	}
	// Its end needs an approval, because it holds data. Until then the pod stays.
	time.Sleep(700 * time.Millisecond)
	mu.Lock()
	if ended {
		t.Fatal("data was given up without an approval")
	}
	mu.Unlock()
	state, _ := plane.GoalState("shop-pg-1")
	signed, err := control.SignApproval(control.ApprovalGrant{ID: "end", GoalID: "shop-pg-1", Scope: "destroy-stateful", IssuedBy: "ops", KeyID: "ops",
		IssuedAt: time.Now().Add(-time.Second), ExpiresAt: time.Now().Add(time.Hour), Generation: state.Generation}, "ops", private)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plane.Approve(signed); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it is gone", func() bool { _, err := pods.Get(ctx, "pg-1", metav1.GetOptions{}); return apierrors.IsNotFound(err) })

	again := pod.DeepCopy()
	again.UID, again.ResourceVersion = "2", ""
	if _, err := pods.Create(ctx, again, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the next one runs", func() bool { return ready(now()) && now().UID == "2" })
	world := plane.Server.World()
	if volume := world.Volumes["shop-pg-1"]; volume == nil || volume.Owner != "shop-pg-1-0" || volume.Generation < 2 {
		t.Fatalf("it does not have the data of the one before: %+v", volume)
	}
}
