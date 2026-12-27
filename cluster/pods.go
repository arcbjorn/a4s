package cluster

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
)

// Copies of a4s, shown as pods.
//
// They are for whoever looks: kubectl, dashboards, and kubectl logs, which goes by them. A pod
// is not what is run. Changing or deleting one changes nothing about the copy, and it is
// shown again.

// copyAnnotation says which copy a pod shows. The next one in its place has the same name.
const copyAnnotation = "a4s.io/copy"

// podIndex is what the logs are looked up by.
type podIndex struct {
	mu   sync.RWMutex
	logs map[string]string
}

// log returns the name of the log of a container, for one that is shown.
func (p *podIndex) log(namespace, pod, container string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	name, known := p.logs[namespace+"/"+pod+"/"+container]
	return name, known
}

func (p *podIndex) replace(logs map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logs = logs
}

func templateOf(object metav1.Object) *corev1.PodTemplateSpec {
	switch typed := object.(type) {
	case *appsv1.Deployment:
		return &typed.Spec.Template
	case *appsv1.StatefulSet:
		return &typed.Spec.Template
	case *appsv1.DaemonSet:
		return &typed.Spec.Template
	case *batchv1.Job:
		return &typed.Spec.Template
	case *batchv1.CronJob:
		return &typed.Spec.JobTemplate.Spec.Template
	}
	return nil
}

func (c *Controller) showPods(ctx context.Context, world control.World, watcher *Watcher) error {
	shown := make(map[string]*corev1.Pod)
	for _, held := range watcher.pods.GetStore().List() {
		if pod := held.(*corev1.Pod); shows(pod) {
			shown[pod.Namespace+"/"+pod.Name] = pod
		}
	}
	var failures []error
	logs := make(map[string]string)
	pods := c.Kube.CoreV1()
	gone := func(pod *corev1.Pod) {
		// There is no kubelet that would confirm the end of it.
		none := int64(0)
		err := pods.Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: &none, Preconditions: &metav1.Preconditions{UID: &pod.UID},
		})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			failures = append(failures, fmt.Errorf("take pod %s away: %w", pod.Name, err))
		}
	}
	for _, a := range c.apps {
		if a.typed == nil || a.foreign || a.pod() == nil && !a.held {
			continue
		}
		a.hidden = false
		if pod := a.pod(); pod != nil {
			if err := c.barePod(ctx, a, pod, world, logs); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		for _, id := range sortedCopies(world, a.Goal.Workload.Name) {
			allocation := world.Allocations[id]
			for _, container := range append(slices.Clone(a.Goal.Workload.Containers), steps(a.Goal.Workload)...) {
				logs[a.Object.Namespace+"/"+id+"/"+container.Name] = control.ContainerID(id, container.Name) + ".log"
			}
			key := a.Object.Namespace + "/" + id
			pod := shown[key]
			delete(shown, key)
			if pod != nil && (pod.Annotations[copyAnnotation] != nameOf(allocation) || pod.DeletionTimestamp != nil) {
				gone(pod)
				pod = nil
			}
			if pod == nil {
				made, err := pods.Pods(a.Object.Namespace).Create(ctx, c.pod(a, allocation), metav1.CreateOptions{FieldManager: "a4s"})
				if err != nil {
					// The one before may still be on its way out.
					if !apierrors.IsAlreadyExists(err) && !apierrors.IsNotFound(err) && !apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
						failures = append(failures, fmt.Errorf("show pod %s: %w", id, err))
					}
					a.hidden = true
					continue
				}
				pod = made
			}
			fresh := pod.DeepCopy()
			c.podStatus(fresh, a, allocation, world)
			if !equality.Semantic.DeepEqual(fresh.Status, pod.Status) {
				if _, err := pods.Pods(pod.Namespace).UpdateStatus(ctx, fresh, metav1.UpdateOptions{FieldManager: "a4s"}); err != nil &&
					!apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
					failures = append(failures, fmt.Errorf("status of pod %s: %w", id, err))
				}
			}
		}
	}
	c.pods.replace(logs)
	for _, pod := range shown {
		gone(pod)
	}
	return errors.Join(failures...)
}

func steps(w control.WorkloadSpec) []control.WorkloadContainer {
	var containers []control.WorkloadContainer
	for _, step := range w.Init {
		containers = append(containers, step.WorkloadContainer)
	}
	return containers
}

func sortedCopies(world control.World, workload string) []string {
	var ids []string
	for id, allocation := range world.Allocations {
		if allocation.Workload == workload {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// nameOf tells one copy from the next in its place.
func nameOf(allocation *control.Allocation) string {
	if allocation.UID != "" {
		return allocation.UID
	}
	return allocation.ID
}

func (c *Controller) pod(a *app, allocation *control.Allocation) *corev1.Pod {
	template := templateOf(a.typed).DeepCopy()
	yes := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: allocation.ID, Namespace: a.Object.Namespace, Labels: template.Labels, Annotations: map[string]string{copyAnnotation: nameOf(allocation)},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: a.Object.APIVersion, Kind: a.Object.Kind, Name: a.Object.Name, UID: a.typed.GetUID(), Controller: &yes}},
	}, Spec: template.Spec}
	pod.Spec.NodeName = allocation.Node
	// A volume of a claim template is named by its StatefulSet, which a4s has resolved. What
	// a pod says about its volumes is for whoever reads it, and has to be complete.
	known := make(map[string]bool)
	for _, volume := range pod.Spec.Volumes {
		known[volume.Name] = true
	}
	if set, is := a.typed.(*appsv1.StatefulSet); is {
		for _, claim := range set.Spec.VolumeClaimTemplates {
			if !known[claim.Name] {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: fmt.Sprintf("%s-%s-%d", claim.Name, set.Name, allocation.Replica)},
				}})
			}
		}
	}
	return pod
}

func ended(phase corev1.PodPhase) bool {
	return phase == corev1.PodSucceeded || phase == corev1.PodFailed
}

func (c *Controller) podStatus(pod *corev1.Pod, a *app, allocation *control.Allocation, world control.World) {
	status := &pod.Status
	ready := allocation.ReadyAt(world.ObservedAt)
	begin := metav1.Time{Time: allocation.CreatedAt}
	if allocation.CreatedAt.IsZero() {
		begin = pod.CreationTimestamp
	}
	begin = begin.Rfc3339Copy() // the API keeps whole seconds, and this must not look new every time
	status.StartTime, status.HostIP = &begin, c.NodeAddress
	if allocation.Address != "" {
		status.PodIP, status.PodIPs = allocation.Address, []corev1.PodIP{{IP: allocation.Address}}
	}
	switch allocation.Phase {
	case control.AllocationRunning:
		status.Phase = corev1.PodRunning
	case control.AllocationStopped:
		switch policy := pod.Spec.RestartPolicy; {
		case a.pod() != nil && ended(status.Phase):
			// Its run is over, and says so.
		case a.pod() != nil, policy == "", policy == corev1.RestartPolicyAlways:
			// One that is to run always, or is tried again, has not ended with its container. The API lets a
			// pod that has ended go at once, and then the next one would come before this one is gone.
			status.Phase = corev1.PodRunning
		case allocation.ExitCode != 0:
			status.Phase = corev1.PodFailed
		default:
			status.Phase = corev1.PodSucceeded
		}
	default:
		status.Phase = corev1.PodPending
	}
	stopped := allocation.Phase == control.AllocationStopped
	running := status.Phase == corev1.PodRunning && !stopped
	exit := &corev1.ContainerStateTerminated{ExitCode: int32(allocation.ExitCode), Reason: "Completed", StartedAt: begin}
	if allocation.ExitCode != 0 {
		exit.Reason = "Error"
	}
	for _, condition := range []struct {
		kind  corev1.PodConditionType
		holds bool
	}{{corev1.PodScheduled, true}, {corev1.PodInitialized, running}, {corev1.ContainersReady, ready}, {corev1.PodReady, ready}} {
		at := slices.IndexFunc(status.Conditions, func(each corev1.PodCondition) bool { return each.Type == condition.kind })
		if at < 0 {
			status.Conditions = append(status.Conditions, corev1.PodCondition{Type: condition.kind, Status: truth(condition.holds), LastTransitionTime: metav1.Time{Time: c.Now()}})
		} else if status.Conditions[at].Status != truth(condition.holds) {
			status.Conditions[at].Status, status.Conditions[at].LastTransitionTime = truth(condition.holds), metav1.Time{Time: c.Now()}
		}
	}
	status.ContainerStatuses = nil
	for _, container := range pod.Spec.Containers {
		one := corev1.ContainerStatus{Name: container.Name, Image: container.Image, Ready: ready, Started: &running, RestartCount: int32(allocation.Restarts)}
		for _, made := range a.Goal.Workload.Containers {
			if made.Name == container.Name {
				one.ImageID = made.Image
			}
		}
		switch {
		case running:
			one.State.Running = &corev1.ContainerStateRunning{StartedAt: begin}
		case ended(status.Phase):
			one.State.Terminated = exit
		case stopped && allocation.ExitCode != 0 && allocation.Restarts > 0:
			one.State.Waiting, one.LastTerminationState.Terminated = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}, exit
		default:
			one.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		}
		status.ContainerStatuses = append(status.ContainerStatuses, one)
	}
}

// showNode shows the machine that everything runs on, and tells the API where logs are.
func (c *Controller) showNode(ctx context.Context, world control.World) error {
	known := world.Nodes[c.Node]
	if known == nil {
		return fmt.Errorf("a4s has no node %q", c.Node)
	}
	nodes := c.Kube.CoreV1().Nodes()
	node, err := nodes.Get(ctx, c.Node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		node, err = nodes.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: c.Node, Labels: map[string]string{
			corev1.LabelHostname: c.Node, corev1.LabelOSStable: runtime.GOOS, corev1.LabelArchStable: runtime.GOARCH,
		}}}, metav1.CreateOptions{FieldManager: "a4s"})
	}
	if err != nil {
		return fmt.Errorf("show the node: %w", err)
	}
	fresh := node.DeepCopy()
	room := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(int64(known.Capacity.CPUMillis), resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(int64(known.Capacity.MemoryMB)<<20, resource.BinarySI),
		corev1.ResourcePods:   resource.MustParse("250"),
	}
	for _, gpu := range known.GPUs {
		count := room[corev1.ResourceName(gpu.Kind())]
		count.Add(*resource.NewQuantity(1, resource.DecimalSI))
		room[corev1.ResourceName(gpu.Kind())] = count
	}
	if !sameRoom(fresh.Status.Capacity, room) {
		fresh.Status.Capacity, fresh.Status.Allocatable = room, room
	}
	fresh.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: c.NodeAddress}, {Type: corev1.NodeHostName, Address: c.Node}}
	fresh.Status.DaemonEndpoints.KubeletEndpoint.Port = c.KubeletPort
	fresh.Status.NodeInfo.OperatingSystem, fresh.Status.NodeInfo.Architecture = runtime.GOOS, runtime.GOARCH
	fresh.Status.NodeInfo.ContainerRuntimeVersion, fresh.Status.NodeInfo.KubeletVersion = "a4s", "a4s"
	condition := corev1.NodeCondition{Type: corev1.NodeReady, Status: truth(known.Healthy), Reason: "Connected", Message: "the node is connected to a4s"}
	if !known.Healthy {
		condition.Reason, condition.Message = "NotConnected", "a4s does not hear from the node"
	}
	at := slices.IndexFunc(fresh.Status.Conditions, func(each corev1.NodeCondition) bool { return each.Type == corev1.NodeReady })
	switch {
	case at < 0:
		condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		fresh.Status.Conditions = append(fresh.Status.Conditions, condition)
	case fresh.Status.Conditions[at].Status != condition.Status:
		condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		fresh.Status.Conditions[at] = condition
	}
	if equality.Semantic.DeepEqual(fresh.Status, node.Status) {
		return nil
	}
	if _, err := nodes.UpdateStatus(ctx, fresh, metav1.UpdateOptions{FieldManager: "a4s"}); err != nil && !apierrors.IsConflict(err) {
		return fmt.Errorf("status of the node: %w", err)
	}
	return nil
}

func sameRoom(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for name, quantity := range b {
		if held, there := a[name]; !there || held.Cmp(quantity) != 0 {
			return false
		}
	}
	return true
}

// showClaims says of every claim that an app uses that it has its volume. a4s makes that with
// the first copy, on the node, however large it is asked to be.
func (c *Controller) showClaims(ctx context.Context, watcher *Watcher) error {
	used := make(map[string]bool)
	for _, a := range c.apps {
		var volumes []corev1.Volume
		if template := templateOf(a.typed); template != nil {
			volumes = template.Spec.Volumes
		} else if pod := a.pod(); pod != nil {
			volumes = pod.Spec.Volumes
		}
		if a.problem != "" {
			continue
		}
		for _, volume := range volumes {
			if volume.PersistentVolumeClaim != nil {
				used[a.Object.Namespace+"/"+volume.PersistentVolumeClaim.ClaimName] = true
			}
		}
	}
	var failures []error
	for _, held := range watcher.claims.GetStore().List() {
		claim := held.(*corev1.PersistentVolumeClaim)
		if claim.Status.Phase == corev1.ClaimBound || !used[claim.Namespace+"/"+claim.Name] {
			continue
		}
		bound := claim.DeepCopy()
		bound.Status.Phase, bound.Status.AccessModes, bound.Status.Capacity = corev1.ClaimBound, claim.Spec.AccessModes, claim.Spec.Resources.Requests
		if _, err := c.Kube.CoreV1().PersistentVolumeClaims(claim.Namespace).UpdateStatus(ctx, bound, metav1.UpdateOptions{FieldManager: "a4s"}); err != nil &&
			!apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			failures = append(failures, fmt.Errorf("status of claim %s: %w", claim.Name, err))
		}
	}
	return errors.Join(failures...)
}
