package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttest "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/server"
)

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"

// inMemory is a real control plane whose node only pretends.
type inMemory struct {
	*server.Server
	t        testing.TB
	executor *control.MemoryExecutor
	secrets  int
}

type pretended struct{ inner *control.MemoryExecutor }

func (n pretended) Execute(action control.Action) (control.Evidence, error) {
	evidence, err := n.inner.Execute(action)
	if err == nil {
		err = n.inner.Project(evidence)
	}
	return evidence, err
}

func newControlPlane(t testing.TB, change ...func(*server.Config)) *inMemory {
	t.Helper()
	world := control.World{Nodes: map[string]*control.Node{"one": {ID: "one", Healthy: true, Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}}}}
	config := server.Config{
		EventLog: filepath.Join(t.TempDir(), "events.log"), SecretFiles: filepath.Join(t.TempDir(), "secret-files"), Base: world, Environment: control.Production,
		Workloads: &control.WorkloadPolicy{Grants: []control.WorkloadGrant{{Goal: "shop-*", Workload: "shop-*", Root: true,
			Capabilities: []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"}}}},
	}
	for _, each := range change {
		each(&config)
	}
	made, err := server.Open(config, control.RolloutAgent{}, control.PlacementAgent{}, control.NetworkAgent{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { made.Close() })
	return &inMemory{Server: made, t: t, executor: control.NewMemoryExecutor(world)}
}

// drive does what the daemon does all the time.
func (m *inMemory) drive() {
	for _, goal := range m.Server.Goals() {
		if err := m.Reconcile(goal.ID, pretended{m.executor}, control.NewMeasuredProber(m.executor, nil)); err != nil {
			m.t.Logf("goal %s: %v", goal.ID, err)
		}
	}
}

func (m *inMemory) Goals() ([]control.Goal, error) { return m.Server.Goals(), nil }
func (m *inMemory) World() (control.World, error) {
	m.drive()
	world := m.Server.World()
	world.ObservedAt = time.Now()
	return world, nil
}
func (m *inMemory) State(goal string) (server.GoalState, error) {
	state, known := m.GoalState(goal)
	if !known {
		return state, errors.New("no such goal")
	}
	return state, nil
}
func (m *inMemory) Submit(goal control.Goal) error { return m.SubmitAs("operator:kube", goal) }
func (m *inMemory) Remove(goal, reason string) error {
	_, err := m.Server.Remove(goal, reason, "kube")
	return err
}
func (m *inMemory) AddSecret(file []byte) (string, error) {
	m.secrets++
	return m.AddSecretFile(file)
}

func facts(image string) (kube.ImageFacts, error) {
	// A registry only knows whole names.
	if registry, _, _ := strings.Cut(image, "/"); !strings.Contains(registry, ".") {
		return kube.ImageFacts{}, errors.New("no registry is asked for " + image)
	}
	if strings.Contains(image, "gone") {
		return kube.ImageFacts{}, errors.New("the registry does not have " + image)
	}
	return kube.ImageFacts{Digest: "sha256:" + zeros}, nil
}

func newController(t testing.TB, client kubernetes.Interface, plane ControlPlane) *Controller {
	// It has to look like a file of sops, and nobody opens it here.
	sops := filepath.Join(t.TempDir(), "sops")
	if err := os.WriteFile(sops, []byte("#!/bin/sh\ncat >/dev/null\necho '{\"sops\": {\"mac\": \"ENC[AES256_GCM,x]\"}}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Controller{
		Kube: client, Server: plane, Node: "one", NodeAddress: "127.0.0.1", KubeletPort: 10250,
		Every: 50 * time.Millisecond, Settle: 10 * time.Millisecond,
		Options: kube.Cluster{Network: "172.30.42.0/24", Nodes: []string{"one"}, Image: facts,
			Requests: control.Resources{CPUMillis: 50, MemoryMB: 128}, Limits: control.Resources{MemoryMB: 512}},
		Seal:  &Sealer{Command: sops, Recipients: []string{"age1test"}, Path: filepath.Join(t.TempDir(), "sealed.json")},
		Names: &Names{Path: filepath.Join(t.TempDir(), "names.json"), Logs: t.TempDir()},
		Log:   slog.New(slog.NewTextHandler(testLog{t}, nil)),
	}
}

type testLog struct{ t testing.TB }

func (l testLog) Write(line []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(line)))
	return len(line), nil
}

func shop() []metav1.Object {
	two := int32(2)
	labels := map[string]string{"app": "web"}
	name := metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "1", Generation: 1}
	return []metav1.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "login", Namespace: "shop"}, Data: map[string][]byte{"phrase": []byte("hunter2")}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "shop"}, Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		}},
		&corev1.Service{ObjectMeta: name, Spec: corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(3000)}}}},
		&appsv1.Deployment{ObjectMeta: name, Spec: appsv1.DeploymentSpec{
			Replicas: &two, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "web", Image: "example.com/web:1",
				Env: []corev1.EnvVar{{Name: "PHRASE", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "login"}, Key: "phrase"}}}},
			}}}},
		}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "migrate", Namespace: "shop", UID: "2", Generation: 1}, Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"job": "migrate"}}, Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "a", Image: "example.com/web:1"}}}},
		}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "lost", Namespace: "shop", UID: "3", Generation: 1}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "lost"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "lost"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "a", Image: "example.com/gone:1"}}}},
		}},
	}
}

// eventually waits for something that a controller does by itself.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func TestObjectsBecomeGoalsAndComeBackAsStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := fake.NewClientset()
	apps, core, batch := client.AppsV1(), client.CoreV1(), client.BatchV1()
	for _, object := range shop() {
		var err error
		options := metav1.CreateOptions{}
		switch typed := object.(type) {
		case *corev1.Namespace:
			_, err = core.Namespaces().Create(ctx, typed, options)
		case *corev1.Secret:
			_, err = core.Secrets("shop").Create(ctx, typed, options)
		case *corev1.PersistentVolumeClaim:
			_, err = core.PersistentVolumeClaims("shop").Create(ctx, typed, options)
		case *corev1.Service:
			_, err = core.Services("shop").Create(ctx, typed, options)
		case *appsv1.Deployment:
			_, err = apps.Deployments("shop").Create(ctx, typed, options)
		case *batchv1.Job:
			_, err = batch.Jobs("shop").Create(ctx, typed, options)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	plane := newControlPlane(t)
	other := control.Goal{APIVersion: control.APIVersion, ID: "from-git", Objective: "Stay.", Constraints: control.Constraints{AllowedNodes: []string{"one"}},
		Workload: control.WorkloadSpec{Name: "from-git", Image: "example.com/a@sha256:" + zeros, Replicas: 1, Port: 8080, Resources: control.Resources{CPUMillis: 1, MemoryMB: 1},
			Policy: &control.NetworkPolicy{}, LaunchSpec: control.LaunchSpec{User: "1000"}}}
	if err := plane.SubmitAs(server.SourceGit, other); err != nil {
		t.Fatal(err)
	}
	controller := newController(t, client, plane)
	watcher, err := NewWatcher(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- controller.Run(ctx, watcher) }()
	defer func() {
		cancel()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	deployment := func(name string) *appsv1.Deployment {
		held, err := apps.Deployments("shop").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	progressing := func(name string) appsv1.DeploymentCondition {
		for _, condition := range deployment(name).Status.Conditions {
			if condition.Type == appsv1.DeploymentProgressing {
				return condition
			}
		}
		return appsv1.DeploymentCondition{}
	}

	eventually(t, "the web serves", func() bool {
		return deployment("web").Status.ReadyReplicas == 2 && progressing("web").Reason == "NewReplicaSetAvailable"
	})
	eventually(t, "its copies are shown as pods", func() bool {
		pods, err := core.Pods("shop").List(ctx, metav1.ListOptions{LabelSelector: "app=web"})
		return err == nil && len(pods.Items) == 2 && !slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool {
			return pod.Status.Phase != corev1.PodRunning || !strings.HasPrefix(pod.Name, "shop-web-") || pod.Spec.NodeName != "one"
		})
	})
	eventually(t, "its log is found", func() bool {
		name, known := controller.pods.log("shop", "shop-web-0", "web")
		return known && name == "shop-web-0.web.log"
	})
	eventually(t, "one without an image says so", func() bool {
		condition := progressing("lost")
		return condition.Reason == "ProgressDeadlineExceeded" && strings.Contains(condition.Message, "the registry does not have")
	})
	eventually(t, "the job has ended", func() bool {
		job, err := batch.Jobs("shop").Get(ctx, "migrate", metav1.GetOptions{})
		return err == nil && finished(job) && job.Status.Succeeded == 1 && job.Status.CompletionTime != nil
	})
	eventually(t, "the node is shown", func() bool {
		node, err := core.Nodes().Get(ctx, "one", metav1.GetOptions{})
		return err == nil && len(node.Status.Conditions) == 1 && node.Status.Conditions[0].Status == corev1.ConditionTrue
	})
	eventually(t, "somebody is told about the image", func() bool {
		events, err := core.Events("shop").List(ctx, metav1.ListOptions{})
		return err == nil && slices.ContainsFunc(events.Items, func(event corev1.Event) bool {
			return event.InvolvedObject.Name == "lost" && event.Type == corev1.EventTypeWarning
		})
	})
	if plane.secrets != 1 {
		t.Errorf("%d secrets were sealed", plane.secrets)
	}

	// Nothing new is nothing to do, also with the same Secret written again.
	before := plane.Server.Goals()
	secret, _ := core.Secrets("shop").Get(ctx, "login", metav1.GetOptions{})
	secret.ResourceVersion = "9"
	if _, err := core.Secrets("shop").Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if state, _ := plane.State("shop-web"); state.Generation != 1 {
		t.Errorf("the same goal was submitted %d times", state.Generation)
	}
	if after := plane.Server.Goals(); len(after) != len(before) || !after[1].Equal(before[1]) || plane.secrets != 1 {
		t.Errorf("goals changed by themselves, %d secrets", plane.secrets)
	}

	gone := func(id string) func() bool {
		return func() bool {
			return !slices.ContainsFunc(plane.Server.Goals(), func(goal control.Goal) bool { return goal.ID == id })
		}
	}
	eventually(t, "scaled to nothing", func() bool {
		// The pretended API takes the whole object with a status, and with it an old wish.
		if web := deployment("web"); *web.Spec.Replicas != 0 {
			none := int32(0)
			web.Spec.Replicas, web.Generation = &none, web.Generation+1
			if _, err := apps.Deployments("shop").Update(ctx, web, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		return gone("shop-web")()
	})
	if err := batch.Jobs("shop").Delete(ctx, "migrate", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job is gone", gone("shop-migrate"))
	if gone("from-git")() {
		t.Error("a goal of somebody else was taken away")
	}
}

// Whoever waits for a restart asks for the pods next. At the moment in which the status says that
// it is done, the new one has to be there, and not a moment later.
func TestPodsAreThereBeforeItIsSaidThatAllIsWell(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "1", Generation: 1, ResourceVersion: "1"}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "example.com/web:1", Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}}}},
	}}
	client := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}, web)
	pods := corev1.SchemeGroupVersion.WithResource("pods")
	copyShown := func() string {
		held, err := client.Tracker().Get(pods, "shop", "shop-web-0")
		if err != nil {
			return ""
		}
		return held.(*corev1.Pod).Annotations[copyAnnotation]
	}
	var mu sync.Mutex
	atTheEnd := map[int64]string{} // the pod in the moment in which each generation is done
	client.PrependReactor("update", "deployments", func(action clienttest.Action) (bool, runtime.Object, error) {
		sent := action.(clienttest.UpdateAction).GetObject().(*appsv1.Deployment)
		if action.GetSubresource() == "status" && sent.Status.UpdatedReplicas == 1 {
			mu.Lock()
			defer mu.Unlock()
			if _, known := atTheEnd[sent.Status.ObservedGeneration]; !known {
				atTheEnd[sent.Status.ObservedGeneration] = copyShown()
			}
		}
		return false, nil, nil
	})
	done := func(generation int64) string {
		mu.Lock()
		defer mu.Unlock()
		return atTheEnd[generation]
	}
	controller := newController(t, client, newControlPlane(t))
	watcher, err := NewWatcher(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- controller.Run(ctx, watcher) }()
	defer func() { cancel(); <-ended }()

	seen := map[string]bool{}
	for generation := int64(1); generation <= 6; generation++ {
		if generation > 1 {
			held, err := client.AppsV1().Deployments("shop").Get(ctx, "web", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			held.Generation, held.ResourceVersion = generation, strconv.FormatInt(generation, 10)
			held.Spec.Template.Annotations = map[string]string{"kubectl.kubernetes.io/restartedAt": strconv.FormatInt(generation, 10)}
			if _, err := client.AppsV1().Deployments("shop").Update(ctx, held, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		eventually(t, "generation "+strconv.FormatInt(generation, 10)+" is done", func() bool { return done(generation) != "" })
		shown := done(generation)
		if seen[shown] {
			t.Fatalf("generation %d is done, and the pod is still that of %s", generation, shown)
		}
		seen[shown] = true
	}
}

func TestALostStoreEndsNothing(t *testing.T) {
	ctx := context.Background()
	system := func(uid string) kubernetes.Interface {
		return fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)}})
	}
	plane, path := newControlPlane(t), filepath.Join(t.TempDir(), "store")
	is := func(uid string, accept, want bool) {
		t.Helper()
		if same, err := SameStore(ctx, system(uid), plane, path, accept); err != nil || same != want {
			t.Errorf("store %s: same %v, %v", uid, same, err)
		}
	}
	is("a", false, true)
	is("b", false, true) // nothing has come from the one before
	objects := kube.ClusterGoals(read(t, shop()), kube.Options{Cluster: &kube.Cluster{Network: "172.30.42.0/24", Nodes: []string{"one"}, Image: facts,
		Requests: control.Resources{CPUMillis: 50, MemoryMB: 128}, Limits: control.Resources{MemoryMB: 512}}})
	for _, app := range objects {
		if app.Object.Name == "migrate" {
			if err := plane.Submit(app.Goal); err != nil {
				t.Fatal(err)
			}
		}
	}
	is("b", false, true)
	is("c", false, false)
	controller := newController(t, system("c"), plane)
	controller.Keep, controller.Now, controller.told = true, time.Now, map[string]string{}
	watcher, err := NewWatcher(t.Context(), controller.Kube)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.round(ctx, watcher); err != nil {
		t.Fatal(err)
	}
	if len(plane.Server.Goals()) != 1 {
		t.Error("the goals of the lost store were taken away")
	}
	is("c", true, true)
	is("c", false, true)
}

// The object that a round begins with can be older than what this program wrote itself a moment
// ago: the watcher had not seen that yet. The API refuses it then as often as it is sent, and
// nobody tells of a change, because a status is none. kubectl waited for ever.
func TestAStatusIsWrittenToTheObjectAsItIsNow(t *testing.T) {
	old := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "shop", UID: "one", Generation: 2, ResourceVersion: "5"}}
	now := old.DeepCopy()
	now.ResourceVersion, now.Status.UpdatedReplicas = "6", 0
	client := fake.NewClientset(now)
	refused := 0
	client.PrependReactor("update", "deployments", func(action clienttest.Action) (bool, runtime.Object, error) {
		sent := action.(clienttest.UpdateAction).GetObject().(*appsv1.Deployment)
		if sent.ResourceVersion == "6" {
			return false, nil, nil
		}
		refused++
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "demo", errors.New("changed"))
	})
	c := newController(t, client, newControlPlane(t))
	c.Now, c.told = time.Now, map[string]string{}
	shown := &app{typed: old, problem: "not like this", AppGoal: kube.AppGoal{Object: &kube.Object{APIVersion: "apps/v1", Kind: "Deployment", Name: "demo", Namespace: "shop"}}}
	if err := c.report(t.Context(), shown, control.World{}); err != nil {
		t.Fatal(err)
	}
	stored, err := client.AppsV1().Deployments("shop").Get(t.Context(), "demo", metav1.GetOptions{})
	if err != nil || stored.Status.ObservedGeneration != 2 || refused != 1 {
		t.Errorf("err %v, refused %d times, status %+v", err, refused, stored.Status)
	}

	// Somebody wants something else of it by now. What is known is not about that.
	now.Generation, now.ResourceVersion, now.Status = 3, "7", appsv1.DeploymentStatus{}
	if err := client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), now, "shop"); err != nil {
		t.Fatal(err)
	}
	shown.typed = old
	if err := c.report(t.Context(), shown, control.World{}); err != nil {
		t.Fatal(err)
	}
	if stored, _ = client.AppsV1().Deployments("shop").Get(t.Context(), "demo", metav1.GetOptions{}); stored.Status.ObservedGeneration != 0 {
		t.Errorf("it says that generation 3 is known: %+v", stored.Status)
	}
}

func read(t *testing.T, objects []metav1.Object) []*kube.Object {
	t.Helper()
	var given []*kube.Object
	for _, object := range objects {
		object.(runtime.Object).GetObjectKind().SetGroupVersionKind(kindOf(object.(runtime.Object)))
		made, err := kube.FromAPI(object)
		if err != nil {
			t.Fatal(err)
		}
		given = append(given, made)
	}
	return given
}

func TestARegistryIsAskedInTheBackground(t *testing.T) {
	answer, told := make(chan error), make(chan struct{}, 8)
	asked := 0
	images := &Images{Path: filepath.Join(t.TempDir(), "images.json"), Log: slog.New(slog.NewTextHandler(testLog{t}, nil)),
		Told: func() { told <- struct{}{} },
		Lookup: func(context.Context, string) (node.ImageFacts, error) {
			asked++
			return node.ImageFacts{Digest: "sha256:" + zeros, UID: 5}, <-answer
		}}
	for range 2 {
		if _, err := images.Facts("a:1"); !errors.Is(err, kube.ErrWaiting) {
			t.Fatalf("err %v", err)
		}
	}
	answer <- nil
	<-told
	if facts, err := images.Facts("a:1"); err != nil || facts.UID != 5 || asked != 1 {
		t.Errorf("%+v, %v, asked %d times", facts, err, asked)
	}
	_, _ = images.Facts("b:1")
	answer <- errors.New("no such image")
	<-told
	if _, err := images.Facts("b:1"); err == nil || errors.Is(err, kube.ErrWaiting) {
		t.Errorf("err %v", err)
	}
	// What was said once counts after a restart as well.
	again := &Images{Path: images.Path, Log: images.Log}
	if facts, err := again.Facts("a:1"); err != nil || facts.UID != 5 {
		t.Errorf("%+v, %v", facts, err)
	}
}

func TestLogsAreOnlyOfWhatIsShown(t *testing.T) {
	directory := t.TempDir()
	for name, content := range map[string]string{"web-0.web.log": "one\ntwo\nthree\n", "other.log": "secret\n"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	controller := &Controller{Names: &Names{Path: filepath.Join(t.TempDir(), "names.json")}}
	controller.pods.replace(map[string]string{"shop/web-0/web": "web-0.web.log", "shop/web-0/new": "web-0.new.log"})
	place := httptest.NewServer((&Logs{Dir: directory, Controller: controller, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).handler())
	defer place.Close()
	for path, want := range map[string]struct {
		code int
		body string
	}{
		"/containerLogs/shop/web-0/web":               {200, "one\ntwo\nthree\n"},
		"/containerLogs/shop/web-0/web?tailLines=2":   {200, "two\nthree\n"},
		"/containerLogs/shop/web-0/web?tailLines=9":   {200, "one\ntwo\nthree\n"},
		"/containerLogs/shop/web-0/web?tailLines=0":   {200, ""},
		"/containerLogs/shop/web-0/web?limitBytes=4":  {200, "one\n"},
		"/containerLogs/shop/web-0/new":               {200, ""},
		"/containerLogs/shop/web-0/web?previous=true": {400, "a4s has one log for each container, with what it wrote before it was started again\n"},
		"/containerLogs/shop/web-0/..%2Fother":        {404, "a4s has no such container\n"},
		"/containerLogs/default/web-0/web":            {404, "a4s has no such container\n"},
		"/exec/shop/web-0/web?command=sh":             {403, "a4s lets nobody run commands in a running container\n"},
	} {
		answer, err := http.Get(place.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(answer.Body)
		answer.Body.Close()
		if answer.StatusCode != want.code || string(body) != want.body {
			t.Errorf("%s: %d %q", path, answer.StatusCode, body)
		}
	}
}

func TestTheSameSecretHasOneVersion(t *testing.T) {
	controller := newController(t, nil, nil)
	stored := 0
	store := func([]byte) (string, error) { stored++; return "sha256:" + strings.Repeat("a", 64), nil }
	seal := func(sealer *Sealer, values map[string]string) {
		t.Helper()
		if _, err := sealer.Version("shop/login", values, store); err != nil {
			t.Fatal(err)
		}
	}
	seal(controller.Seal, map[string]string{"a": "1", "b": "2"})
	seal(controller.Seal, map[string]string{"b": "2", "a": "1"})
	// Another start of the program is no reason to replace every copy.
	seal(&Sealer{Command: controller.Seal.Command, Recipients: controller.Seal.Recipients, Path: controller.Seal.Path}, map[string]string{"a": "1", "b": "2"})
	if stored != 1 {
		t.Errorf("stored %d times", stored)
	}
	seal(controller.Seal, map[string]string{"a": "1"})
	if stored != 2 {
		t.Errorf("a change was stored %d times", stored-1)
	}
	if raw, err := os.ReadFile(controller.Seal.Path); err != nil || strings.Contains(string(raw), "\"1\"") {
		t.Errorf("%s, %v", raw, err)
	}
	if _, err := controller.Seal.Version("x", map[string]string{"key": "\xff"}, store); err == nil {
		t.Error("bytes were taken for text")
	}
}

// With A4S_LAB set to a kubeconfig, the original Kubernetes API has a simulated a4s behind it
// for as long as the command in A4S_LAB_RUN takes.
func TestLab(t *testing.T) {
	path, command := os.Getenv("A4S_LAB"), os.Getenv("A4S_LAB_RUN")
	if path == "" || command == "" {
		t.Skip("A4S_LAB and A4S_LAB_RUN are not set")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	config.QPS, config.Burst = 50, 100
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	watcher, err := NewWatcher(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	controller := newController(t, client, newControlPlane(t))
	controller.Options.API, controller.Options.Accounts = "172.30.42.1:6443", watcher.Accounts
	controller.Server = submitting{ControlPlane: controller.Server, then: func(goal control.Goal) {
		raw, _ := json.Marshal(goal)
		t.Logf("goal %s, digest %s: %s", goal.ID, goal.Workload.Digest(), raw)
	}}
	ended := make(chan error, 1)
	go func() { ended <- controller.Run(ctx, watcher) }()
	run := exec.CommandContext(ctx, "bash", "-c", command)
	run.Stdout, run.Stderr = os.Stdout, os.Stdout
	if err := run.Run(); err != nil {
		t.Error(err)
	}
	cancel()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// Deleted and made again at once, an object arrives as a change of the one before.
func TestAnObjectThatWasMadeAgainIsNews(t *testing.T) {
	before := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "demo", UID: "one", Generation: 1, ResourceVersion: "1"}}
	after := before.DeepCopy()
	after.ResourceVersion = "2"
	if !sameWish(before, after) {
		t.Error("a change of the status is taken for one of the object")
	}
	after.UID = "two"
	if sameWish(before, after) {
		t.Error("another object is taken for the same one")
	}
}

// The API refuses a status when the object has changed since it was read. It is written the
// next time.
func TestAStatusThatWasRefusedIsWrittenAgain(t *testing.T) {
	object := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "shop", Generation: 1, ResourceVersion: "1"}}
	client := fake.NewClientset(object.DeepCopy())
	writes := 0
	client.PrependReactor("update", "deployments", func(action clienttest.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		if writes++; writes > 1 {
			return false, nil, nil
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "demo", errors.New("changed"))
	})
	c := newController(t, client, newControlPlane(t))
	c.Now, c.told = time.Now, map[string]string{}
	shown := &app{typed: object, problem: "not like this", AppGoal: kube.AppGoal{Object: &kube.Object{APIVersion: "apps/v1", Kind: "Deployment", Name: "demo", Namespace: "shop"}}}
	for range 3 {
		if err := c.report(t.Context(), shown, control.World{}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := client.AppsV1().Deployments("shop").Get(t.Context(), "demo", metav1.GetOptions{})
	if err != nil || stored.Status.ObservedGeneration != 1 || writes != 2 {
		t.Errorf("err %v, %d writes, status %+v", err, writes, stored.Status)
	}
}

// What charts bring for databases and for what runs on every machine.
func TestASetWithClaimsAndADaemonSet(t *testing.T) {
	three := int32(3)
	labels, agent := map[string]string{"app": "db"}, map[string]string{"app": "agent"}
	storage := corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}
	client := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "db-headless", Namespace: "shop"}, Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone, Selector: labels, Ports: []corev1.ServicePort{{Port: 5432}}}},
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop", UID: "1", Generation: 1}, Spec: appsv1.StatefulSetSpec{
			Replicas: &three, ServiceName: "db-headless", Selector: &metav1.LabelSelector{MatchLabels: labels},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{Resources: storage}}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "db", Image: "example.com/db:1", Ports: []corev1.ContainerPort{{ContainerPort: 5432}},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}}}},
		}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "shop", UID: "2", Generation: 1}, Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: agent},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: agent}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "example.com/agent:1"}}}},
		}},
	)
	plane := newControlPlane(t)
	controller := newController(t, client, plane)
	ctx, stop := context.WithCancel(t.Context())
	watcher, err := NewWatcher(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- controller.Run(ctx, watcher) }()

	apps := client.AppsV1()
	eventually(t, "both run", func() bool {
		set, err := apps.StatefulSets("shop").Get(ctx, "db", metav1.GetOptions{})
		every, wrong := apps.DaemonSets("shop").Get(ctx, "agent", metav1.GetOptions{})
		return err == nil && wrong == nil && set.Status.ReadyReplicas == 3 && every.Status.NumberReady == 1 && every.Status.DesiredNumberScheduled == 1
	})
	claims := map[string]string{}
	pods, err := client.CoreV1().Pods("shop").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods.Items {
		for _, volume := range pod.Spec.Volumes {
			claims[pod.Name] = volume.PersistentVolumeClaim.ClaimName
		}
	}
	if want := map[string]string{"shop-db-0": "data-db-0", "shop-db-1": "data-db-1", "shop-db-2": "data-db-2"}; !maps.Equal(claims, want) {
		t.Errorf("claims %v", claims)
	}
	stop()
	<-done
	world := plane.View()
	if got := slices.Sorted(maps.Keys(world.Volumes)); !slices.Equal(got, []string{"shop-data-db-0", "shop-data-db-0-1", "shop-data-db-0-2"}) {
		t.Errorf("volumes %v", got)
	}
	// Under the names that the charts use, each copy is found.
	zone := world.ServiceZone("one")
	for name, copy := range map[string]string{"db-0.db-headless.shop.svc.cluster.local": "shop-db-0", "db-2.db-headless.shop.svc.cluster.local": "shop-db-2",
		"shop-db-1.db-headless.shop.svc.cluster.local": "shop-db-1"} {
		records := zone.Records[control.ServiceName(zone.Aliases[name])]
		if len(records) != 1 || records[0].Allocation != copy {
			t.Errorf("%s leads to %q, %+v", name, zone.Aliases[name], records)
		}
	}
}
