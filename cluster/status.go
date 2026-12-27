package cluster

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/arcbjorn/a4s/control"
)

// Where an app stands, in the words that tools know from Kubernetes.
type standing struct {
	// met says that a measurement has shown what was asked for.
	met bool
	// failed says that nothing goes on without somebody doing something.
	failed          bool
	reason, message string
	copies          []*control.Allocation
	ready           int32
}

// patience is how long something may be missing before that is called a failure.
const patience = time.Minute

// deadline is how long an app may take to serve, as Kubernetes has it for a Deployment. Some
// take minutes to start, and until then a4s says that the goal is not met.
func deadline(object metav1.Object) time.Duration {
	if deployment, is := object.(*appsv1.Deployment); is && deployment.Spec.ProgressDeadlineSeconds != nil {
		return time.Duration(*deployment.Spec.ProgressDeadlineSeconds) * time.Second
	}
	return 10 * time.Minute
}

func (c *Controller) stands(a *app, world control.World) standing {
	var now standing
	for _, allocation := range world.Allocations {
		if !a.foreign && allocation.Workload == a.Goal.Workload.Name && allocation.Phase != control.AllocationStopped {
			now.copies = append(now.copies, allocation)
			if allocation.ReadyAt(world.ObservedAt) {
				now.ready++
			}
		}
	}
	slices.SortFunc(now.copies, func(a, b *control.Allocation) int { return strings.Compare(a.ID, b.ID) })
	state := a.state
	switch {
	case a.Stopped:
		now.met, now.reason = len(now.copies) == 0, "ScaledToNothing"
		return now
	case a.problem != "" && a.waits:
		now.reason, now.message = "Waiting", a.problem
		return now
	case a.problem != "":
		now.failed, now.reason, now.message = true, "NotAccepted", a.problem
		return now
	case state.Suspended != "":
		now.failed, now.reason, now.message = true, "Suspended", state.Suspended
		return now
	case state.Status == nil || state.Status.Generation != state.Generation:
		now.reason, now.message = "Accepted", "a4s has the goal and begins with it"
		return now
	}
	blocked := state.Status.Conditions[control.ConditionBlocked]
	switch {
	case blocked.Status:
		now.reason, now.message = blocked.Reason, blocked.Message
		now.failed = blocked.Reason != "NotMet" || c.Now().Sub(blocked.LastTransition) > deadline(a.typed)
	case blocked.Reason == "Met" && a.hidden:
		now.reason, now.message = "Starting", "it is as asked, and not all of its pods are shown yet"
	case blocked.Reason == "Met":
		now.met, now.reason, now.message = true, "Met", "a4s has measured that it is as asked"
	default:
		now.reason, now.message = blocked.Reason, blocked.Message
	}
	return now
}

// report writes to an object how its app is, if that is something new.
//
// The API refuses it if the object is another one by now. That happens to every round that
// begins before the watcher has seen what the last one wrote. Nobody tells of that either: it is
// no change of what is wanted. So the object is read again here, or it would be refused for ever.
func (c *Controller) report(ctx context.Context, a *app, world control.World) error {
	now := c.stands(a, world)
	c.tell(ctx, a, now)
	for range 3 {
		err := c.writeStatus(ctx, a, now, world)
		if !apierrors.IsConflict(err) {
			if apierrors.IsNotFound(err) {
				return nil // it was deleted in the meantime, and the watcher brings that
			}
			return err
		}
		if same, err := c.readAgain(ctx, a); err != nil || !same {
			return err
		}
	}
	return nil // the next round goes on with it
}

// readAgain gets the object of an app as it is now. It is of no use if somebody wants something
// else of it by now: the watcher brings that, and what is known is not about it.
func (c *Controller) readAgain(ctx context.Context, a *app) (bool, error) {
	var fresh metav1.Object
	var err error
	name, options := a.typed.GetName(), metav1.GetOptions{}
	switch known := a.typed.(type) {
	case *appsv1.Deployment:
		fresh, err = readOne(known, c.Kube.AppsV1().Deployments(known.Namespace).Get, ctx, name, options)
	case *appsv1.StatefulSet:
		fresh, err = readOne(known, c.Kube.AppsV1().StatefulSets(known.Namespace).Get, ctx, name, options)
	case *appsv1.DaemonSet:
		fresh, err = readOne(known, c.Kube.AppsV1().DaemonSets(known.Namespace).Get, ctx, name, options)
	case *batchv1.Job:
		fresh, err = readOne(known, c.Kube.BatchV1().Jobs(known.Namespace).Get, ctx, name, options)
	case *batchv1.CronJob:
		fresh, err = readOne(known, c.Kube.BatchV1().CronJobs(known.Namespace).Get, ctx, name, options)
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fresh == nil || fresh.GetUID() != a.typed.GetUID() || fresh.GetGeneration() != a.typed.GetGeneration() {
		return false, nil
	}
	a.typed = fresh
	return true, nil
}

func readOne[T interface {
	runtime.Object
	metav1.Object
}](known T, get func(context.Context, string, metav1.GetOptions) (T, error), ctx context.Context, name string, options metav1.GetOptions) (metav1.Object, error) {
	fresh, err := get(ctx, name, options)
	if err != nil {
		return nil, err
	}
	return withKind(fresh, known), nil
}

// writeStatus changes a copy: what the API did not take must not look later as if it had.
func (c *Controller) writeStatus(ctx context.Context, a *app, now standing, world control.World) error {
	var err error
	options := metav1.UpdateOptions{FieldManager: "a4s"}
	switch object := a.typed.(type) {
	case *appsv1.Deployment:
		before := object
		object = object.DeepCopy()
		c.deploymentStatus(object, now)
		if !reflect.DeepEqual(before.Status, object.Status) {
			var fresh *appsv1.Deployment
			if fresh, err = c.Kube.AppsV1().Deployments(object.Namespace).UpdateStatus(ctx, object, options); err == nil {
				a.typed = withKind(fresh, object)
			}
		}
	case *appsv1.StatefulSet:
		before := object
		object = object.DeepCopy()
		c.setStatus(object, now)
		if !reflect.DeepEqual(before.Status, object.Status) {
			var fresh *appsv1.StatefulSet
			if fresh, err = c.Kube.AppsV1().StatefulSets(object.Namespace).UpdateStatus(ctx, object, options); err == nil {
				a.typed = withKind(fresh, object)
			}
		}
	case *appsv1.DaemonSet:
		before := object
		object = object.DeepCopy()
		c.daemonStatus(object, a, now, world)
		if !reflect.DeepEqual(before.Status, object.Status) {
			var fresh *appsv1.DaemonSet
			if fresh, err = c.Kube.AppsV1().DaemonSets(object.Namespace).UpdateStatus(ctx, object, options); err == nil {
				a.typed = withKind(fresh, object)
			}
		}
	case *batchv1.Job:
		before := object
		object = object.DeepCopy()
		c.jobStatus(object, a, now, world)
		if !reflect.DeepEqual(before.Status, object.Status) {
			var fresh *batchv1.Job
			if fresh, err = c.Kube.BatchV1().Jobs(object.Namespace).UpdateStatus(ctx, object, options); err == nil {
				a.typed = withKind(fresh, object)
			}
		}
	case *batchv1.CronJob:
		before := object
		object = object.DeepCopy()
		if run := world.Jobs[a.Goal.Workload.Name]; run != nil && !a.foreign {
			object.Status.LastScheduleTime = moment(run.Slot)
			object.Status.LastSuccessfulTime = moment(run.Completed)
		}
		if !reflect.DeepEqual(before.Status, object.Status) {
			var fresh *batchv1.CronJob
			if fresh, err = c.Kube.BatchV1().CronJobs(object.Namespace).UpdateStatus(ctx, object, options); err == nil {
				a.typed = withKind(fresh, object)
			}
		}
	}
	return err
}

func withKind[T runtime.Object](fresh, known T) T {
	fresh.GetObjectKind().SetGroupVersionKind(known.GetObjectKind().GroupVersionKind())
	return fresh
}

func moment(at time.Time) *metav1.Time {
	if at.IsZero() {
		return nil
	}
	return &metav1.Time{Time: at.Truncate(time.Second)}
}

func wished(replicas *int32) int32 {
	if replicas == nil {
		return 1
	}
	return *replicas
}

func (c *Controller) deploymentStatus(d *appsv1.Deployment, now standing) {
	wish, have := wished(d.Spec.Replicas), int32(len(now.copies))
	status := &d.Status
	status.ObservedGeneration = d.Generation
	status.Replicas, status.ReadyReplicas, status.AvailableReplicas = have, now.ready, now.ready
	status.UnavailableReplicas = max(0, wish-now.ready)
	status.UpdatedReplicas = updated(now, have)
	set := func(kind appsv1.DeploymentConditionType, holds bool, reason, message string) {
		condition := appsv1.DeploymentCondition{Type: kind, Status: truth(holds), Reason: reason, Message: message}
		at := slices.IndexFunc(status.Conditions, func(each appsv1.DeploymentCondition) bool { return each.Type == kind })
		if at >= 0 {
			held := status.Conditions[at]
			condition.LastTransitionTime, condition.LastUpdateTime = held.LastTransitionTime, held.LastUpdateTime
			if held.Status == condition.Status && held.Reason == reason && held.Message == message {
				return
			}
			condition.LastUpdateTime = metav1.Time{Time: c.Now()}
			if held.Status != condition.Status {
				condition.LastTransitionTime = condition.LastUpdateTime
			}
			status.Conditions[at] = condition
			return
		}
		condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		condition.LastUpdateTime = condition.LastTransitionTime
		status.Conditions = append(status.Conditions, condition)
	}
	if now.ready >= wish {
		set(appsv1.DeploymentAvailable, true, "MinimumReplicasAvailable", "enough copies serve")
	} else {
		set(appsv1.DeploymentAvailable, false, "MinimumReplicasUnavailable", now.message)
	}
	switch {
	case now.met:
		set(appsv1.DeploymentProgressing, true, "NewReplicaSetAvailable", now.message)
	case now.failed:
		// It is by this reason that kubectl and Helm know that waiting makes no sense.
		set(appsv1.DeploymentProgressing, false, "ProgressDeadlineExceeded", now.reason+": "+now.message)
	default:
		set(appsv1.DeploymentProgressing, true, "ReplicaSetUpdated", now.message)
	}
}

// updated is how many copies are of the version that is asked for. While an update goes on, one
// at least is not.
func updated(now standing, have int32) int32 {
	if now.met {
		return have
	}
	return max(0, have-1)
}

func truth(holds bool) corev1.ConditionStatus {
	if holds {
		return corev1.ConditionTrue
	}
	return corev1.ConditionFalse
}

func (c *Controller) setStatus(s *appsv1.StatefulSet, now standing) {
	have := int32(len(now.copies))
	status := &s.Status
	status.ObservedGeneration = s.Generation
	status.Replicas, status.ReadyReplicas, status.AvailableReplicas = have, now.ready, now.ready
	status.UpdatedReplicas = updated(now, have)
	status.UpdateRevision = fmt.Sprintf("%s-%d", s.Name, s.Generation)
	if now.met || status.CurrentRevision == "" {
		status.CurrentRevision, status.CurrentReplicas = status.UpdateRevision, have
	}
	condition := appsv1.StatefulSetCondition{Type: "a4s.io/Met", Status: truth(now.met), Reason: now.reason, Message: now.message}
	at := slices.IndexFunc(status.Conditions, func(each appsv1.StatefulSetCondition) bool { return each.Type == condition.Type })
	switch {
	case at < 0:
		condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		status.Conditions = append(status.Conditions, condition)
	default:
		condition.LastTransitionTime = status.Conditions[at].LastTransitionTime
		if status.Conditions[at].Status != condition.Status {
			condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		}
		status.Conditions[at] = condition
	}
}

func (c *Controller) daemonStatus(d *appsv1.DaemonSet, a *app, now standing, world control.World) {
	have := int32(len(now.copies))
	_, wanted, _ := control.Copies(a.Goal, world)
	wish := int32(wanted)
	status := &d.Status
	status.ObservedGeneration = d.Generation
	status.DesiredNumberScheduled, status.CurrentNumberScheduled = wish, have
	status.NumberReady, status.NumberAvailable = now.ready, now.ready
	status.NumberUnavailable = max(0, wish-now.ready)
	status.UpdatedNumberScheduled = updated(now, have)
	condition := appsv1.DaemonSetCondition{Type: "a4s.io/Met", Status: truth(now.met), Reason: now.reason, Message: now.message}
	at := slices.IndexFunc(status.Conditions, func(each appsv1.DaemonSetCondition) bool { return each.Type == condition.Type })
	switch {
	case at < 0:
		condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		status.Conditions = append(status.Conditions, condition)
	default:
		condition.LastTransitionTime = status.Conditions[at].LastTransitionTime
		if status.Conditions[at].Status != condition.Status {
			condition.LastTransitionTime = metav1.Time{Time: c.Now()}
		}
		status.Conditions[at] = condition
	}
}

func (c *Controller) jobStatus(j *batchv1.Job, a *app, now standing, world control.World) {
	if finished(j) {
		return
	}
	status, run := &j.Status, a.run(world)
	if status.StartTime == nil && a.problem == "" {
		begin := metav1.Time{Time: c.Now().Truncate(time.Second)}
		status.StartTime = &begin
	}
	status.Active = int32(len(now.copies))
	none := int32(0)
	status.Ready, status.Terminating = &none, &none
	status.UncountedTerminatedPods = &batchv1.UncountedTerminatedPods{}
	end := func(why, how batchv1.JobConditionType, reason, message string) {
		at := metav1.Time{Time: c.Now().Truncate(time.Second)}
		if status.StartTime == nil {
			status.StartTime = &at
		}
		status.Active = 0
		for _, kind := range []batchv1.JobConditionType{why, how} {
			status.Conditions = append(status.Conditions, batchv1.JobCondition{
				Type: kind, Status: corev1.ConditionTrue, Reason: reason, Message: message, LastProbeTime: at, LastTransitionTime: at,
			})
		}
	}
	if run == nil {
		// Only what a4s does not take is over before it began.
		return
	}
	status.Failed = int32(run.Failed)
	switch failure := run.Failure(world.ObservedAt); {
	case run.Done():
		status.Succeeded = int32(len(run.Succeeded))
		done := metav1.Time{Time: later(run.LastExit, status.StartTime.Time).Truncate(time.Second)}
		status.CompletionTime = &done
		end(batchv1.JobSuccessCriteriaMet, batchv1.JobComplete, batchv1.JobReasonCompletionsReached, "it ended well")
	case failure != "":
		status.Failed = max(1, status.Failed)
		end(batchv1.JobFailureTarget, batchv1.JobFailed, batchv1.JobReasonBackoffLimitExceeded, failure)
	}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func finished(j *batchv1.Job) bool {
	return slices.ContainsFunc(j.Status.Conditions, func(each batchv1.JobCondition) bool {
		return (each.Type == batchv1.JobComplete || each.Type == batchv1.JobFailed) && each.Status == corev1.ConditionTrue
	})
}

// tell writes an event when there is something new to say about an object. kubectl describe
// shows them, which is where people look first.
func (c *Controller) tell(ctx context.Context, a *app, now standing) {
	said := now.reason + ": " + now.message
	if c.told[a.key()] == said || now.reason == "" {
		return
	}
	first := c.told[a.key()] == ""
	c.told[a.key()] = said
	kind := corev1.EventTypeNormal
	if now.failed {
		kind = corev1.EventTypeWarning
	} else if first && now.met {
		return // nothing has changed since the last time that this program ran
	}
	at := metav1.Time{Time: c.Now()}
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{GenerateName: a.Object.Name + ".", Namespace: a.Object.Namespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: a.Object.APIVersion, Kind: a.Object.Kind, Namespace: a.Object.Namespace, Name: a.Object.Name, UID: a.typed.GetUID(),
		},
		Reason: now.reason, Message: cut(now.message, 1000), Type: kind, Count: 1, FirstTimestamp: at, LastTimestamp: at,
		Source: corev1.EventSource{Component: "a4s", Host: c.Node},
	}
	if _, err := c.Kube.CoreV1().Events(a.Object.Namespace).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		c.Log.Debug("an event was not taken", "error", err)
	}
	level := c.Log.Info
	if now.failed {
		level = c.Log.Warn
	}
	level("an app is in another state", "object", a.key(), "reason", now.reason, "message", now.message)
}

func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit-3], "") + "..."
}
