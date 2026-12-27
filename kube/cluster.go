package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
)

// Cluster is for objects that go on living in a Kubernetes API, with a4s behind it.
//
// Somebody who moves an app over reads what comes out and answers what was left open. Here
// nobody does: manifests are taken as they are, from charts that were never written for a4s.
// So names stay the ones of Kubernetes, and what a goal has to say and a manifest leaves
// out is filled in with what Kubernetes would do, as far as a4s can do the same. Each of
// these is a warning. What cannot be done is still refused, and never left out in silence.
type Cluster struct {
	// Network is the range that the addresses of all copies are from. An app without a
	// NetworkPolicy is open in Kubernetes: every pod may connect to it, and it may connect to
	// every pod and to the internet. In production a goal has to say so.
	Network string
	// Nodes are where a goal may run that does not say.
	Nodes []string
	// Image finds out what a tag stands for now, and who an image runs as.
	Image func(image string) (ImageFacts, error)
	// Requests and Limits are for containers that name none.
	Requests, Limits control.Resources
	// API is where containers reach the Kubernetes API, as an IPv4 address of the node with a port.
	// Without it no app is given a token.
	API string
	// Holder says which object a goal follows already, and of which namespace. Two objects can
	// come to one name, and then it stays with the one that has it.
	Holder func(goal string) (namespace, object string)
	// Accounts says whether there is a service account, and whether its pods want a token.
	Accounts func(namespace, name string) (mount, known bool)
}

// ImageFacts are what a registry says about an image.
type ImageFacts struct {
	Digest string
	// UID and GID are who it starts as if nobody says otherwise.
	UID, GID int64
}

// ErrWaiting is for what is not known yet and will be, without anybody doing something.
var ErrWaiting = errors.New("it is not known yet")

// AppGoal is what became of one workload.
type AppGoal struct {
	Object *Object
	Goal   control.Goal
	// Stopped says that it is scaled to nothing, so there is nothing to drive.
	Stopped bool
	// Inline are the values that were written into the manifest in plain text and look like a
	// password. History keeps goals for good, so they belong into a secret: InlineSecret,
	// which the goal names already and whose version is still to be filled in.
	Inline map[string]string
	// Account is the service account whose token the goal needs in AccountSecret, if it does.
	Account string
	// Waiting says that what is missing may come by itself: an answer of a registry, or a
	// ConfigMap that was applied after the workload.
	Waiting bool
	// Findings are about the workload and everything it is made from.
	Findings []Finding
}

// InlineSecret is the name of the secret for values that were found in the manifest itself.
const InlineSecret = "a4s-inline"

// PendingVersion stands for the version of a secret that has none yet.
const PendingVersion = "pending"

// FromAPI takes an object as a client of a Kubernetes API has it. Its kind has to be filled in,
// which such a client leaves out. The values of a Secret are not kept.
func FromAPI(typed metav1.Object) (*Object, error) { return fromTyped(typed) }

// ClusterGoals converts everything a cluster has at once, and says for each workload by
// itself whether that worked: a mistake in one of them must not stop the others.
func ClusterGoals(objects []*Object, options Options) []AppGoal {
	options.Plain = true
	report := newReport()
	made := convert(objects, options, known{}, report)
	apps := make([]AppGoal, 0, len(made.apps))
	for _, a := range made.apps {
		app := AppGoal{Object: a.object, Goal: a.goal, Stopped: a.stopped, Waiting: a.waiting, Inline: a.inline}
		if a.usesToken {
			app.Account = a.account
		}
		app.Goal.Kubernetes = &control.KubernetesForm{Namespace: a.namespace(), Object: a.follows(), Live: true}
		if policy := app.Goal.Workload.Policy; policy != nil {
			// As the server writes it, so that a goal can be compared with the one it has.
			policy.Workload = app.Goal.Workload.Name
		}
		if len(app.Goal.Constraints.AllowedNodes) == 0 {
			app.Goal.Constraints.AllowedNodes = slices.Clone(options.Cluster.Nodes)
		}
		about := map[string]bool{a.object.String(): true}
		for _, source := range a.sources {
			about[source.String()] = true
		}
		for _, finding := range report.sorted() {
			if about[finding.Subject] {
				app.Findings = append(app.Findings, finding)
			}
		}
		if !Failed(app.Findings) {
			own := newReport()
			validate([]control.Goal{app.Goal}, own)
			app.Findings = append(app.Findings, own.findings...)
		}
		apps = append(apps, app)
	}
	return apps
}

// Secrets lists the Secrets that a workload of a cluster is given, without its inline one.
func (a AppGoal) Secrets() []string {
	var names []string
	for _, ref := range a.Goal.Workload.Secrets {
		if ref.Name != InlineSecret && ref.Name != AccountSecret {
			names = append(names, ref.Name)
		}
	}
	return names
}

// clusterName is what a Service is called by the pods of all namespaces.
func clusterName(service, namespace string) string {
	return service + "." + namespace + ".svc." + control.ClusterDomain
}

// searches are the domains that a pod tries behind a short name.
func searches(namespace string) *control.DNSConfig {
	return &control.DNSConfig{Search: []string{namespace + ".svc." + control.ClusterDomain, "svc." + control.ClusterDomain, control.ClusterDomain}}
}

// alias gives an app the name of a Service that leads to it.
func (a *app) alias(on subject, object *Object, ports []corev1.ServicePort) {
	service := control.ServiceAlias{Name: clusterName(object.Name, object.Namespace)}
	for index, port := range ports {
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			on.change(fmt.Sprintf("spec.ports[%d]", index), "a4s leads TCP to an app, and not %s, so this port is left out", port.Protocol)
			continue
		}
		if target, known := a.targetPort(port); known && target != port.Port {
			service.Ports = append(service.Ports, control.ServicePort{Port: int(port.Port), To: int(target)})
		}
	}
	if a.each {
		// As in Kubernetes, where a StatefulSet and its Service make the names of the pods.
		service.Replicas = a.object.Name
	}
	a.workload().Services = append(a.workload().Services, service)
}

// restarted turns the annotations of a pod template into a revision. In Kubernetes every
// change of a template makes new pods, and tools count on it: kubectl rollout restart
// writes a time there, and charts a checksum of what the pod does not notice by itself.
func restarted(annotations map[string]string) string {
	kept := make(map[string]string)
	for name, value := range annotations {
		if !strings.HasPrefix(name, "a4s.io/") {
			kept[name] = value
		}
	}
	if len(kept) == 0 {
		return ""
	}
	raw, _ := json.Marshal(kept)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// facts asks the registry about an image, once for each.
func (i *importer) facts(image string) (ImageFacts, error) {
	if known, there := i.images[image]; there {
		return known.facts, known.err
	}
	facts, err := i.options.Cluster.Image(image)
	i.images[image] = answer{facts, err}
	return facts, err
}

type answer struct {
	facts ImageFacts
	err   error
}

// filled completes what a container asks for. Kubernetes starts one that says nothing
// and lets it take what is there; a4s starts what fits, and holds it to that.
func (i *importer) filled(a *app, path string, r *corev1.ResourceRequirements) {
	defaults := i.options.Cluster
	if r.Requests == nil {
		r.Requests = corev1.ResourceList{}
	}
	if r.Limits == nil {
		r.Limits = corev1.ResourceList{}
	}
	_, requests := r.Requests[corev1.ResourceMemory]
	_, limits := r.Limits[corev1.ResourceMemory]
	if !requests && !limits {
		r.Requests[corev1.ResourceMemory] = mebibytes(defaults.Requests.MemoryMB)
	}
	if !limits {
		// Twice what it asks for is more often enough than what it asks for.
		asked := r.Requests[corev1.ResourceMemory]
		limit := mebibytes(max(defaults.Limits.MemoryMB, 2*megabytes(asked)))
		r.Limits[corev1.ResourceMemory] = limit
		a.on.change(path+".limits.memory", "it names none, and every container of a4s has a limit, so it is %d MiB", megabytes(limit))
	}
	_, requests = r.Requests[corev1.ResourceCPU]
	_, limits = r.Limits[corev1.ResourceCPU]
	if !requests && !limits {
		r.Requests[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(defaults.Requests.CPUMillis), resource.DecimalSI)
	}
}

// usualCapabilities are what root has in a container of Kubernetes, as far as a4s can grant
// them. Images whose entrypoint gives files to a user and then becomes it need them.
var usualCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"}

// hideInline takes values out of the environment that a goal must not have in plain text.
func (i *importer) hideInline(a *app, container string, env []control.ContainerEnv) {
	for index, variable := range env {
		name := variable.Name
		if variable.Live {
			// It is from a label or an annotation, which everybody can read who sees the pod. In a
			// secret it could not change while a copy runs. Only what is a key for certain goes there.
			name = ""
		}
		if variable.Secret != nil || variable.From != "" || !control.LooksSecret(name, variable.Value) {
			continue
		}
		key := container + "." + variable.Name
		if a.inline == nil {
			a.inline = make(map[string]string)
			w := a.workload()
			w.Secrets = append(w.Secrets, control.SecretRef{Name: InlineSecret, Version: PendingVersion, Format: control.SecretMap})
		}
		a.inline[key] = variable.Value
		env[index] = control.ContainerEnv{Name: variable.Name, Secret: &control.SecretKey{Name: InlineSecret, Key: key}}
	}
}

// softened turns a probe that a4s cannot make into the closest one that it can.
func softened(on subject, path string, probe *corev1.Probe) *corev1.Probe {
	if probe == nil {
		return nil
	}
	switch {
	case probe.GRPC != nil:
		probe = probe.DeepCopy()
		probe.TCPSocket = &corev1.TCPSocketAction{Port: *portValue(probe.GRPC.Port)}
		probe.GRPC = nil
		on.change(path, "a4s does not ask by grpc, so it only looks whether the port answers")
	case probe.HTTPGet != nil && probe.HTTPGet.Protocol != nil && *probe.HTTPGet.Protocol == corev1.HTTPProtocolHTTP2:
		probe = probe.DeepCopy()
		probe.TCPSocket = &corev1.TCPSocketAction{Port: probe.HTTPGet.Port}
		probe.HTTPGet = nil
		on.change(path, "a4s does not ask by HTTP/2, so it only looks whether the port answers")
	}
	return probe
}

// openPolicy completes a policy the way Kubernetes means it: a direction that nobody says
// anything about is open.
func (i *importer) openPolicy(a *app, policy *control.NetworkPolicy, in, out bool) {
	if !in && a.hasPort() {
		var ports []int
		for _, port := range a.ports {
			if port.Protocol == "" || port.Protocol == corev1.ProtocolTCP {
				ports = append(ports, int(port.ContainerPort))
			}
		}
		if first, _ := firstPort(*a.workload()); !slices.Contains(ports, first) {
			ports = append(ports, first)
		}
		for _, port := range ports {
			policy.Ingress = append(policy.Ingress, control.IngressRule{FromCIDR: i.options.Cluster.Network, Port: port})
		}
	}
	if !out {
		policy.Egress = append(policy.Egress, control.EgressRule{ToCIDR: i.options.Cluster.Network}, control.EgressRule{ToCIDR: anywhere, AnyPort: true})
	}
	i.reachAPI(a, policy, out)
}

// outside returns the ports of its Services that lead to a port of an app. Whoever connects
// uses those, and is judged by them on the way out.
func (a *app) outside(port int) []int {
	var ports []int
	for _, service := range a.workload().Services {
		for _, each := range service.Ports {
			if each.To == port && !slices.Contains(ports, each.Port) {
				ports = append(ports, each.Port)
			}
		}
	}
	return ports
}
