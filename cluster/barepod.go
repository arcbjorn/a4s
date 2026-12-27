package cluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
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

// barePod writes to a pod how its copy is.
func (c *Controller) barePod(ctx context.Context, a *app, pod *corev1.Pod, world control.World, logs map[string]string) error {
	id := control.AllocationID(a.Goal.Workload.Name, 0)
	for _, container := range append(steps(a.Goal.Workload), a.Goal.Workload.Containers...) {
		logs[pod.Namespace+"/"+pod.Name+"/"+container.Name] = control.ContainerID(id, container.Name) + ".log"
	}
	fresh := pod.DeepCopy()
	allocation, run := world.Allocations[id], world.Jobs[a.Goal.Workload.Name]
	switch {
	case allocation != nil:
		c.podStatus(fresh, a, allocation, world)
	case run.Done():
		fresh.Status.Phase = corev1.PodSucceeded
	case run != nil && run.Failure(world.ObservedAt) != "":
		fresh.Status.Phase, fresh.Status.Reason, fresh.Status.Message = corev1.PodFailed, "Failed", run.Failure(world.ObservedAt)
	case fresh.Status.Phase == "":
		fresh.Status.Phase = corev1.PodPending
	}
	if allocation != nil {
		initStatus(fresh, allocation)
	}
	if reflect.DeepEqual(fresh.Status, pod.Status) {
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

// initStatus says how far the steps before the start are. Operators read what became of theirs.
func initStatus(pod *corev1.Pod, allocation *control.Allocation) {
	pod.Status.InitContainerStatuses = nil
	yes, no := true, false
	begin := metav1.Time{Time: allocation.CreatedAt}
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
// them any more.
func (c *Controller) finishPods(ctx context.Context, goals map[string]control.Goal, world control.World, watcher *Watcher) error {
	var failures []error
	for _, pod := range watcher.Pods() {
		if pod.DeletionTimestamp == nil {
			continue
		}
		id := kube.GoalID(pod.Namespace, pod.Name)
		if goal, there := goals[id]; there && goal.Kubernetes != nil && goal.Kubernetes.Live || len(sortedCopies(world, id)) > 0 {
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
