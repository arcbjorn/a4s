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
	present, err := c.Server.Goals()
	if err != nil {
		return err
	}
	goals := make(map[string]control.Goal, len(present))
	for _, goal := range present {
		goals[goal.ID] = goal
	}
	var failures []error
	wanted := make(map[string]bool)
	for _, a := range c.apps {
		if a.Stopped {
			continue
		}
		id := a.Goal.ID
		held, there := goals[id]
		ours := there && held.Kubernetes != nil && held.Kubernetes.Live
		if there && !ours {
			a.problem = fmt.Sprintf("a4s has a goal %q already that does not come from here", id)
			continue
		}
		// One that cannot be converted any more keeps the goal that it had.
		wanted[id] = true
		if a.problem != "" {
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
		if wish := a.Goal.Clone(); !there || !held.Equal(wish) {
			if err := c.Server.Submit(wish); err != nil {
				a.problem = err.Error()
				continue
			}
			c.Log.Info("submitted a goal", slog.String("goal", id), slog.String("object", a.key()))
		}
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
		if !a.Stopped && a.problem == "" {
			if a.state, err = c.Server.State(a.Goal.ID); err != nil {
				failures, unknown[a] = append(failures, err), true
			}
		}
	}
	world, err := c.Server.World()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	if world.ObservedAt.IsZero() {
		world.ObservedAt = c.Now()
	}
	failures = append(failures, c.showNode(ctx, world), c.showPods(ctx, world, watcher), c.showClaims(ctx, watcher),
		c.finishPods(ctx, goals, world, watcher))
	for _, a := range c.apps {
		if unknown[a] {
			continue
		}
		if err := c.report(ctx, a, world); err != nil {
			failures = append(failures, fmt.Errorf("status of %s: %w", a.key(), err))
		}
	}
	return errors.Join(failures...)
}
