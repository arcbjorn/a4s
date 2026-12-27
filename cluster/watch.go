package cluster

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
)

// Watcher holds a copy of the objects that goals are made from, as the API has them.
type Watcher struct {
	// Changed is told that something is different, without saying what.
	Changed chan struct{}

	sources  []cache.SharedIndexInformer
	pods     cache.SharedIndexInformer
	claims   cache.SharedIndexInformer
	accounts cache.SharedIndexInformer
}

// NewWatcher begins to watch, and returns once everything there is has been read.
func NewWatcher(ctx context.Context, client kubernetes.Interface) (*Watcher, error) {
	w := &Watcher{Changed: make(chan struct{}, 1)}
	factory := informers.NewSharedInformerFactory(client, 10*time.Minute)
	core, apps, batch, network := factory.Core().V1(), factory.Apps().V1(), factory.Batch().V1(), factory.Networking().V1()
	w.pods, w.claims, w.accounts = core.Pods().Informer(), core.PersistentVolumeClaims().Informer(), core.ServiceAccounts().Informer()
	w.sources = []cache.SharedIndexInformer{
		apps.Deployments().Informer(), apps.StatefulSets().Informer(), apps.DaemonSets().Informer(), batch.CronJobs().Informer(), batch.Jobs().Informer(),
		core.ConfigMaps().Informer(), core.Secrets().Informer(), core.Services().Informer(), core.Namespaces().Informer(), w.claims,
		network.NetworkPolicies().Informer(), network.Ingresses().Informer(),
	}
	for _, source := range w.sources {
		if _, err := source.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(object any) { w.notice(object) },
			DeleteFunc: func(object any) { w.notice(object) },
			UpdateFunc: func(before, after any) {
				// What this program writes itself is no news: a status, and nothing else.
				if old, fresh := meta(before), meta(after); old == nil || fresh == nil || !sameWish(old, fresh) {
					w.notice(after)
				}
			},
		}); err != nil {
			return nil, err
		}
	}
	// An app can wait for its account. The account is no part of any goal.
	if _, err := w.accounts.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { w.Notice() }, DeleteFunc: func(any) { w.Notice() },
	}); err != nil {
		return nil, err
	}
	// A pod that shows a copy is only looked at: one that somebody deleted is shown again. One that
	// somebody created is an app.
	if _, err := w.pods.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(object any) { w.noticePod(nil, object) },
		DeleteFunc: func(object any) { w.noticePod(nil, object) },
		UpdateFunc: func(before, after any) { w.noticePod(before, after) },
	}); err != nil {
		return nil, err
	}
	factory.Start(ctx.Done())
	for _, done := range factory.WaitForCacheSync(ctx.Done()) {
		if !done {
			return nil, errors.New("the Kubernetes API did not say what it has")
		}
	}
	return w, nil
}

func meta(object any) metav1.Object {
	if gone, is := object.(cache.DeletedFinalStateUnknown); is {
		object = gone.Obj
	}
	typed, _ := object.(metav1.Object)
	return typed
}

// sameWish compares what somebody wants of an object. The API counts the versions of that for
// the kinds that have a status.
func sameWish(before, after metav1.Object) bool {
	if version := before.GetResourceVersion(); version != "" && version == after.GetResourceVersion() {
		return true // the same thing was only listed again
	}
	// Deleted and made again within a moment, it arrives as a change, and starts to count anew.
	if before.GetUID() != after.GetUID() || after.GetGeneration() == 0 {
		return false
	}
	return before.GetGeneration() == after.GetGeneration() && (before.GetDeletionTimestamp() == nil) == (after.GetDeletionTimestamp() == nil)
}

func (w *Watcher) notice(object any) {
	if typed := meta(object); typed == nil || ignored(typed) {
		return
	}
	w.Notice()
}

// noticePod is notice for pods. Their labels and annotations count, for which the API counts no
// versions, and their status does not.
func (w *Watcher) noticePod(before, after any) {
	pod, is := meta(after).(*corev1.Pod)
	if !is || shows(pod) || ignored(pod) {
		return
	}
	if old, is := before.(*corev1.Pod); is && old.UID == pod.UID && maps.Equal(old.Labels, pod.Labels) && maps.Equal(old.Annotations, pod.Annotations) &&
		(old.DeletionTimestamp == nil) == (pod.DeletionTimestamp == nil) && reflect.DeepEqual(old.Spec, pod.Spec) {
		return
	}
	w.Notice()
}

// shows reports whether a pod is there to show a copy, and was not created by anybody else. The annotation
// alone does not say so: somebody could give it to a pod of their own, which would then be gone at once.
func shows(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	return pod.Annotations[copyAnnotation] != "" && owner != nil && slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob"}, owner.Kind)
}

// Pods returns the pods that somebody created.
func (w *Watcher) Pods() []*corev1.Pod {
	var pods []*corev1.Pod
	for _, held := range w.pods.GetStore().List() {
		if pod := held.(*corev1.Pod); !shows(pod) && !ignored(pod) {
			pods = append(pods, pod)
		}
	}
	slices.SortFunc(pods, func(a, b *corev1.Pod) int { return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name) })
	return pods
}

// Pod returns a pod that somebody created, as it is now, or nil.
func (w *Watcher) Pod(namespace, name string) *corev1.Pod {
	held, there, err := w.pods.GetStore().GetByKey(namespace + "/" + name)
	if err != nil || !there {
		return nil
	}
	return held.(*corev1.Pod)
}

// Notice says that something is different that the API does not know of.
func (w *Watcher) Notice() {
	select {
	case w.Changed <- struct{}{}:
	default:
	}
}

func (w *Watcher) drain() {
	select {
	case <-w.Changed:
	default:
	}
}

// ignored leaves out what no app is given: the notes that Helm keeps about a release, which
// can be large, and what Kubernetes puts into every namespace.
func ignored(object metav1.Object) bool {
	if secret, is := object.(*corev1.Secret); is && strings.HasPrefix(string(secret.Type), "helm.sh/") {
		return true
	}
	_, config := object.(*corev1.ConfigMap)
	return config && object.GetName() == "kube-root-ca.crt" || strings.HasPrefix(object.GetNamespace(), "kube-")
}

// Snapshot returns copies of all objects, with their kind, in a fixed order.
func (w *Watcher) Snapshot() []metav1.Object {
	var objects []metav1.Object
	for _, source := range w.sources {
		for _, held := range source.GetStore().List() {
			typed := meta(held)
			if typed == nil || ignored(typed) {
				continue
			}
			copied := held.(runtime.Object).DeepCopyObject()
			copied.GetObjectKind().SetGroupVersionKind(kindOf(copied))
			objects = append(objects, copied.(metav1.Object))
		}
	}
	for _, pod := range w.Pods() {
		copied := pod.DeepCopy()
		copied.SetGroupVersionKind(kindOf(copied))
		objects = append(objects, copied)
	}
	slices.SortStableFunc(objects, func(a, b metav1.Object) int {
		return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
	})
	return objects
}

func kindOf(object runtime.Object) schema.GroupVersionKind {
	kinds, _, err := scheme.Scheme.ObjectKinds(object)
	if err != nil || len(kinds) == 0 {
		return schema.GroupVersionKind{}
	}
	return kinds[0]
}
