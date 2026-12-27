package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/kube"
)

// Pods that somebody created, such as an operator. Here a4s-kube is what the scheduler and the kubelet
// are in Kubernetes: it says on which node a pod is, writes how it is, and confirms its end.
//
// That end counts most. An operator deletes a pod and creates another one with the same name and the
// same volume, and it takes the first one's word for it that nothing writes there any more. So the
// pod is there until its copy is gone.

// pod returns the pod that an app is, or nil if it is something else.
func (a *app) pod() *corev1.Pod {
	pod, _ := a.typed.(*corev1.Pod)
	return pod
}

func (c *Controller) bind(ctx context.Context, pod *corev1.Pod) error {
	err := c.Kube.CoreV1().Pods(pod.Namespace).Bind(ctx, &corev1.Binding{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace, UID: pod.UID},
		Target:     corev1.ObjectReference{Kind: "Node", Name: c.Node},
	}, metav1.CreateOptions{FieldManager: "a4s"})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("put pod %s on the node: %w", pod.Name, err)
	}
	return nil
}

// current reports whether the object of an app is still there to be followed, and takes in what somebody else
// has changed about a pod. That is no news to anybody, so without this the API would refuse its status
// from then on.
func (a *app) current(watcher *Watcher) bool {
	pod := a.pod()
	if pod == nil {
		return true
	}
	held := watcher.Pod(pod.Namespace, pod.Name)
	if held == nil || held.UID != pod.UID || held.DeletionTimestamp != nil {
		// The next look at all objects is about to say so. Until then nothing may start for it.
		return false
	}
	a.typed = withKind(held.DeepCopy(), pod)
	return true
}

// barePod writes to a pod how its copy is.
func (c *Controller) barePod(ctx context.Context, a *app, pod *corev1.Pod, world control.World, logs map[string]string) error {
	id := control.AllocationID(a.Goal.Workload.Name, 0)
	if a.held && a.state.Goal.Workload.Revision == a.Goal.Workload.Revision {
		for _, container := range append(steps(a.Goal.Workload), a.Goal.Workload.Containers...) {
			logs[pod.Namespace+"/"+pod.Name+"/"+container.Name] = control.ContainerID(id, container.Name) + ".log"
		}
	}
	if a.over() {
		return nil
	}
	fresh := pod.DeepCopy()
	allocation, run := world.Allocations[id], a.run(world)
	if allocation != nil && (!a.held || allocation.CreatedAt.Before(pod.CreationTimestamp.Time)) {
		allocation = nil // the one of the pod before, which had the same name
	}
	switch {
	case run.Done():
		fresh.Status.Phase = corev1.PodSucceeded
	case run != nil && run.Failure(world.ObservedAt) != "":
		fresh.Status.Phase, fresh.Status.Reason, fresh.Status.Message = corev1.PodFailed, "Failed", run.Failure(world.ObservedAt)
	case fresh.Status.Phase == "":
		fresh.Status.Phase = corev1.PodPending
	}
	if allocation != nil {
		c.podStatus(fresh, a, allocation, world)
		initStatus(fresh, allocation)
	} else {
		notReady(fresh, c.Now())
	}
	if equality.Semantic.DeepEqual(fresh.Status, pod.Status) {
		return nil
	}
	written, err := c.Kube.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, fresh, metav1.UpdateOptions{FieldManager: "a4s"})
	if err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil // somebody changed it in the meantime, and the next round sees that
		}
		return fmt.Errorf("status of pod %s: %w", pod.Name, err)
	}
	a.typed = withKind(written, pod)
	return nil
}

// notReady is for a pod without a copy: nobody may be led to it.
func notReady(pod *corev1.Pod, now time.Time) {
	for index := range pod.Status.Conditions {
		one := &pod.Status.Conditions[index]
		if (one.Type == corev1.PodReady || one.Type == corev1.ContainersReady) && one.Status != corev1.ConditionFalse {
			one.Status, one.LastTransitionTime = corev1.ConditionFalse, metav1.Time{Time: now}.Rfc3339Copy()
		}
	}
	for index := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[index].Ready = false
	}
}

// initStatus says how far the steps before the start are. Operators read what became of theirs.
func initStatus(pod *corev1.Pod, allocation *control.Allocation) {
	pod.Status.InitContainerStatuses = nil
	yes, no := true, false
	begin := metav1.Time{Time: allocation.CreatedAt}.Rfc3339Copy()
	for _, container := range pod.Spec.InitContainers {
		one := corev1.ContainerStatus{Name: container.Name, Image: container.Image, Started: &no}
		run := allocation.Init[container.Name]
		switch {
		case run != nil && run.Phase == control.InitSucceeded, run == nil && allocation.Phase != control.AllocationCreated:
			one.Ready = true
			one.State.Terminated = &corev1.ContainerStateTerminated{Reason: "Completed", StartedAt: begin, FinishedAt: begin}
		case run != nil && run.Phase == control.InitFailed:
			one.RestartCount = int32(run.Attempt)
			one.State.Terminated = &corev1.ContainerStateTerminated{ExitCode: int32(max(1, run.ExitCode)), Reason: "Error", Message: run.Reason, StartedAt: begin}
		case run != nil:
			one.Started = &yes
			one.RestartCount = int32(max(0, run.Attempt-1))
			one.State.Running = &corev1.ContainerStateRunning{StartedAt: begin}
		default:
			one.State.Waiting = &corev1.ContainerStateWaiting{Reason: "PodInitializing"}
		}
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, one)
	}
}

// finishPods confirms the end of pods that somebody deleted, once a4s has neither a goal nor a copy of
// them any more. It asks for both only after it knows which pods those are: what was read before could
// be older than a goal that was submitted since.
func (c *Controller) finishPods(ctx context.Context, watcher *Watcher) error {
	deleted := slices.DeleteFunc(watcher.Pods(), func(pod *corev1.Pod) bool { return pod.DeletionTimestamp == nil })
	if len(deleted) == 0 {
		return nil
	}
	goals, err := c.goals()
	if err != nil {
		return err
	}
	world, err := c.world()
	if err != nil {
		return err
	}
	var failures []error
	for _, pod := range deleted {
		id := kube.GoalID(pod.Namespace, pod.Name)
		goal, there := goals[id]
		own := &app{AppGoal: kube.AppGoal{Goal: control.Goal{Kubernetes: &control.KubernetesForm{Namespace: pod.Namespace, Object: "Pod/" + pod.Name}}}}
		// A goal of this name that is not its own says that it never had one.
		if there && own.follows(goal) || !there && len(sortedCopies(world, id)) > 0 {
			continue
		}
		none := int64(0)
		err := c.Kube.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &none, Preconditions: &metav1.Preconditions{UID: &pod.UID}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			failures = append(failures, fmt.Errorf("confirm the end of pod %s: %w", pod.Name, err))
		}
	}
	return errors.Join(failures...)
}
