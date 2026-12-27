// Package cluster puts a4s behind a Kubernetes API.
//
// The API is the original one, unmodified: kube-apiserver keeps the objects and answers
// kubectl, Helm and everything else that talks to Kubernetes. Behind it there is no
// scheduler, no kubelet, and no controller for workloads. This package takes their place. It
// makes a goal from every workload, submits it to the control plane of a4s like any other
// operator, and writes back what became of it: status, pods, events and logs.
//
// It decides nothing. What it submits is judged by the kernel, with the same policy,
// grants and approvals as a goal from anywhere else, and what the kernel refuses is
// written to the object with the reason. Whoever controls this API controls the goals that it
// made, and no others.
package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/server"
)

// ControlPlane is what is asked of a4s.
type ControlPlane interface {
	Goals() ([]control.Goal, error)
	World() (control.World, error)
	State(goal string) (server.GoalState, error)
	Submit(goal control.Goal) error
	Remove(goal, reason string) error
	AddSecret(file []byte) (version string, err error)
}

// Controller keeps the goals of a4s and the objects of a Kubernetes API together.
type Controller struct {
	Kube    kubernetes.Interface
	Server  ControlPlane
	Options kube.Cluster
	Seal    *Sealer
	// Names remembers which namespace a goal and a volume belong to.
	Names *Names
	// Authority is the certificate that the API is recognized by, in PEM.
	Authority string
	// Node is the machine that the pods are shown on, and KubeletPort where their logs are.
	Node        string
	NodeAddress string
	KubeletPort int32
	Log         *slog.Logger
	Now         func() time.Time
	// Every is how often a4s is asked how its goals are, and Settle how long to wait for more
	// changes after one. Somebody who applies a chart changes many objects within a moment.
	Every, Settle time.Duration

	// Keep takes no goal away, because the API may have lost its objects, see SameStore.
	Keep bool

	// apps is what the objects came to the last time that one of them had changed.
	apps []*app
	// missing is since when an app has been waiting for something that is not there.
	missing map[string]time.Time
	// told is what was last said about each object, so that it is said once.
	told map[string]string
	pods podIndex
}

// app is one workload with everything that is known about it.
type app struct {
	kube.AppGoal
	typed metav1.Object
	// problem is why there is no goal for this version of the object. The one before goes on.
	problem string
	// waits says that the problem may go away by itself.
	waits bool
	// state is how its goal is.
	state server.GoalState
	// hidden says that a copy has no pod yet, because the one before is on its way out.
	hidden bool
	// held says that a4s has its goal, and foreign that the name is the one of somebody else. Nothing
	// about that one may be shown here.
	held, foreign bool
}

func (a *app) key() string { return a.Object.Kind + " " + a.Object.Namespace + "/" + a.Object.Name }

// retry is how often something is tried again that went wrong before.
const retry = 30 * time.Second

// Run keeps going until the context ends. Changes are told by the watcher.
func (c *Controller) Run(ctx context.Context, watcher *Watcher) error {
	if c.Now == nil {
		c.Now = time.Now
	}
	c.told, c.missing = make(map[string]string), make(map[string]time.Time)
	if c.Keep {
		c.Log.Error("this Kubernetes API is not the one that the goals came from, or it has lost its objects. " +
			"No goal is taken away; if that is meant, start once with --new-store")
	}
	ticker := time.NewTicker(cmp.Or(c.Every, 3*time.Second))
	defer ticker.Stop()
	convert, tried := true, c.Now()
	for {
		if convert {
			c.convert(watcher.Snapshot())
			convert, tried = false, c.Now()
		}
		if err := c.round(ctx, watcher); err != nil && ctx.Err() == nil {
			c.Log.Warn("cannot bring goals and objects together, and tries again", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-watcher.Changed:
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(cmp.Or(c.Settle, 400*time.Millisecond)):
			}
			watcher.drain()
			convert = true
		case <-ticker.C:
			// An image or a secret that could not be had may be there by now.
			again := c.Now().Sub(tried) >= retry
			// So may a token that is about to end be a new one, hours before anybody needs it.
			convert = c.Now().Sub(tried) >= renewEvery ||
				slices.ContainsFunc(c.apps, func(a *app) bool { return a.waits || a.problem != "" && again })
		}
	}
}

// convert makes goals from everything there is.
func (c *Controller) convert(objects []metav1.Object) {
	var given []*kube.Object
	typed := make(map[string]metav1.Object)
	secrets := make(map[string]*corev1.Secret)
	for _, object := range objects {
		if object.GetDeletionTimestamp() != nil {
			continue
		}
		read, err := kube.FromAPI(object)
		if err != nil {
			c.Log.Warn("cannot read an object", slog.String("name", object.GetNamespace()+"/"+object.GetName()), slog.Any("error", err))
			continue
		}
		given = append(given, read)
		typed[read.Kind+" "+read.Namespace+"/"+read.Name] = object
		if secret, is := object.(*corev1.Secret); is {
			secrets[secret.Namespace+"/"+secret.Name] = secret
		}
	}
	options := c.Options
	if err := c.review(objects); err != nil {
		// round does not submit anything without this memory either, and says so.
		c.Log.Warn("cannot find out whose names they are", slog.Any("error", err))
	}
	options.Holder = c.Names.Goal
	c.apps = nil
	for _, made := range kube.ClusterGoals(given, kube.Options{Cluster: &options, RouteNode: c.Node}) {
		a := &app{AppGoal: made}
		a.typed = typed[a.key()]
		if a.problem, a.waits = refusals(made.Findings), made.Waiting; a.problem == "" && !a.Stopped {
			if err := c.sealed(a, secrets); err != nil {
				a.problem, a.waits = err.Error(), errors.Is(err, kube.ErrWaiting)
			}
		}
		// What is missing is waited for, and not for ever: whoever waits for the app should
		// hear of it.
		if !a.waits {
			delete(c.missing, a.key())
		} else if since, known := c.missing[a.key()]; !known {
			c.missing[a.key()] = c.Now()
		} else if c.Now().Sub(since) > patience {
			a.waits = false
		}
		c.apps = append(c.apps, a)
	}
}

// review looks through the memory of names. Objects that the API may have lost say nothing about that.
func (c *Controller) review(objects []metav1.Object) error {
	if c.Keep {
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
	return c.Names.Review(goals, world, objects)
}

// refusals puts into words why an object is no goal.
func refusals(findings []kube.Finding) string {
	var reasons []string
	for _, finding := range findings {
		if finding.Level == kube.Refused {
			where := finding.Path
			if where != "" {
				where += ": "
			}
			reasons = append(reasons, where+finding.Message)
		}
	}
	if more := len(reasons) - 4; more > 0 {
		reasons = append(reasons[:4], fmt.Sprintf("and %d more", more))
	}
	return strings.Join(reasons, "; ")
}

// sealed gives every secret of a goal its version. The values go to the nodes of a4s
// encrypted for them, and are nowhere else in between.
func (c *Controller) sealed(a *app, secrets map[string]*corev1.Secret) error {
	refs := a.Goal.Workload.Secrets
	for index := range refs {
		if refs[index].Name == kube.AccountSecret {
			version, err := c.token(a)
			if err != nil {
				return err
			}
			refs[index].Version = version
			continue
		}
		values := a.Inline
		name := a.Object.Namespace + "/" + refs[index].Name
		if refs[index].Name != kube.InlineSecret {
			secret := secrets[name]
			if secret == nil {
				return fmt.Errorf("%w: the Secret %s is not there yet", kube.ErrWaiting, refs[index].Name)
			}
			values = make(map[string]string, len(secret.Data))
			for key, value := range secret.Data {
				values[key] = string(value)
			}
		} else {
			name += "/" + a.Object.Kind + "/" + a.Object.Name
		}
		version, err := c.Seal.Version(name, values, c.Server.AddSecret)
		if err != nil {
			return fmt.Errorf("the Secret %s: %w", refs[index].Name, err)
		}
		refs[index].Version = version
	}
	return nil
}

// round brings the goals in line with the objects, and the objects with what became of them.
func (c *Controller) round(ctx context.Context, watcher *Watcher) error {
	goals, err := c.goals()
	if err != nil {
		return err
	}
	var failures []error
	wanted := make(map[string]bool)
	for _, a := range c.apps {
		a.held, a.foreign = false, false
		if !a.current(watcher) {
			continue
		}
		id := a.Goal.ID
		held, there := goals[id]
		if there && !a.follows(held) {
			a.foreign, a.waits = true, false
			a.problem = fmt.Sprintf("a4s has a goal %q already that %s", id, origin(held))
			continue
		}
		// Without a goal, the name can still be the one of somebody else.
		if namespace, object := c.Names.Goal(id); !there && namespace != "" && namespace != a.Object.Namespace {
			a.foreign, a.waits = true, false
			a.problem = fmt.Sprintf("the name %q belongs to %s in namespace %s", id, cmp.Or(object, "an object"), namespace)
			continue
		}
		a.held = there
		if a.Stopped {
			continue
		}
		// One that cannot be converted any more keeps the goal that it had.
		wanted[id] = true
		if a.problem != "" || a.over() {
			continue
		}
		if pod := a.pod(); pod != nil && pod.Spec.NodeName == "" {
			// Only one that is on a node is deleted in two steps. Any other is gone at once, and
			// whoever creates the next one in its place must not find that this one still runs.
			if err := c.bind(ctx, pod); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		wish := a.Goal.Clone()
		if there && !held.Equal(wish) {
			if wish, err = c.begun(wish, held); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if there && held.Equal(wish) {
			continue
		}
		if err := c.Names.Check(wish); err != nil {
			a.problem = err.Error()
			continue
		}
		before := c.Names.Before(id)
		if err := c.Server.Submit(wish); err != nil {
			a.problem = err.Error()
			continue
		}
		a.held = true
		if err := c.Names.Took(wish, before); err != nil {
			failures = append(failures, err) // the next look at the objects finds the goal, and tries again
		}
		c.Log.Info("submitted a goal", slog.String("goal", id), slog.String("object", a.key()))
	}
	for _, id := range slices.Sorted(maps.Keys(goals)) {
		if goal := goals[id]; !c.Keep && !wanted[id] && goal.Kubernetes != nil && goal.Kubernetes.Live {
			if state, err := c.Server.State(id); err != nil || state.Leaving {
				continue // it has ended in the meantime, or is about to
			}
			if err := c.Server.Remove(id, "its object in Kubernetes is gone, or scaled to nothing"); err != nil {
				failures = append(failures, fmt.Errorf("remove goal %q: %w", id, err))
				continue
			}
			c.Log.Info("took a goal away", slog.String("goal", id))
		}
	}
	// The order counts for whoever waits: kubectl rollout status returns with the status of an
	// object, and what is asked next has to be there. So how goals are is older than the copies,
	// and the copies are shown before it is said that all is well.
	unknown := make(map[*app]bool)
	for _, a := range c.apps {
		switch {
		case a.held && !a.Stopped:
			if a.state, err = c.Server.State(a.Goal.ID); err != nil {
				failures, unknown[a], a.held = append(failures, err), true, false
			}
		case !a.Stopped && a.problem == "":
			unknown[a] = true // it is not submitted yet, or is not there any more
		}
	}
	world, err := c.world()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	failures = append(failures, c.showNode(ctx, world), c.showPods(ctx, world, watcher), c.showClaims(ctx, watcher), c.finishPods(ctx, watcher))
	for _, a := range c.apps {
		if unknown[a] || a.over() {
			continue
		}
		if err := c.report(ctx, a, world); err != nil {
			failures = append(failures, fmt.Errorf("status of %s: %w", a.key(), err))
		}
	}
	return errors.Join(failures...)
}

func (c *Controller) goals() (map[string]control.Goal, error) {
	present, err := c.Server.Goals()
	goals := make(map[string]control.Goal, len(present))
	for _, goal := range present {
		goals[goal.ID] = goal
	}
	return goals, err
}

func (c *Controller) world() (control.World, error) {
	world, err := c.Server.World()
	if world.ObservedAt.IsZero() {
		world.ObservedAt = c.Now()
	}
	return world, err
}

// follows reports whether a goal is from this app, and not from Git or from another object that comes
// to the same name.
func (a *app) follows(goal control.Goal) bool {
	made, own := goal.Kubernetes, a.Goal.Kubernetes
	return made != nil && made.Live && kube.Follows(made.Namespace, made.Object, own.Namespace, own.Object)
}

func origin(goal control.Goal) string {
	if made := goal.Kubernetes; made != nil && made.Live {
		return fmt.Sprintf("follows %s in namespace %s", cmp.Or(made.Object, "an object"), made.Namespace)
	}
	return "does not come from here"
}

// over reports whether something that runs once has ended. It never runs again then, whatever else has
// changed since: a token, a Service that selects it, or this program.
func (a *app) over() bool {
	switch object := a.typed.(type) {
	case *batchv1.Job:
		return finished(object)
	case *corev1.Pod:
		return ended(object.Status.Phase)
	}
	return false
}

// begun leaves something that runs once as it was when it began. In Kubernetes too, a pod is made of what
// there was at that moment. A new token, for example, would otherwise make it run again.
func (c *Controller) begun(wish, held control.Goal) (control.Goal, error) {
	now, before := &wish.Workload, held.Workload
	if now.Schedule == nil || !now.Schedule.Once || before.Schedule == nil || !before.Schedule.Once || now.Revision == "" || now.Revision != before.Revision {
		return wish, nil
	}
	state, err := c.Server.State(held.ID)
	if err != nil {
		return wish, err
	}
	world, err := c.world()
	if err != nil {
		return wish, err
	}
	if run := world.Jobs[before.Name]; run == nil || run.StartedAt.Before(state.AcceptedAt) {
		return wish, nil
	}
	kept := held.Clone().Workload
	kept.Schedule, kept.Policy, kept.Names = now.Schedule, now.Policy, now.Names
	wish.Workload = kept
	return wish, nil
}

// run is how the one run of an app stands. a4s remembers runs for longer than goals, so there can be one of
// an app that had the same name before.
func (a *app) run(world control.World) *control.JobRun {
	run := world.Jobs[a.Goal.Workload.Name]
	if run == nil || !a.held || a.state.Goal.Workload.Revision != a.Goal.Workload.Revision || run.StartedAt.Before(a.state.AcceptedAt) {
		return nil
	}
	return run
}
