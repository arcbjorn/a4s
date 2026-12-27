package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/arcbjorn/a4s/control"
)

// exporter makes objects from goals.
type exporter struct {
	options Options
	report  *report
	// byWorkload finds the goal that another one names in its network policy.
	byWorkload map[string]control.Goal
	// called says how apps are called whose Services are there already.
	called map[string]calledAs
}

func newExporter(goals []control.Goal, options Options, report *report) *exporter {
	e := &exporter{options: options, report: report, byWorkload: make(map[string]control.Goal)}
	for _, goal := range goals {
		e.byWorkload[goal.Workload.Name] = goal
	}
	return e
}

func (e *exporter) namespace(goal control.Goal) string {
	if goal.Kubernetes != nil && goal.Kubernetes.Namespace != "" {
		return goal.Kubernetes.Namespace
	}
	return e.options.Namespace
}

// made is what one goal becomes. Each kind is there once at most, except for claims.
type made struct {
	goal     control.Goal
	config   *corev1.ConfigMap
	claims   []*corev1.PersistentVolumeClaim
	service  *corev1.Service
	workload metav1.Object
	policy   *networkingv1.NetworkPolicy
	ingress  *networkingv1.Ingress
}

// list returns the objects in the order in which they can be created.
func (m *made) list() []metav1.Object {
	var objects []metav1.Object
	if m.config != nil {
		objects = append(objects, m.config)
	}
	for _, claim := range m.claims {
		objects = append(objects, claim)
	}
	if m.policy != nil {
		objects = append(objects, m.policy)
	}
	if m.service != nil {
		objects = append(objects, m.service)
	}
	objects = append(objects, m.workload)
	if m.ingress != nil {
		objects = append(objects, m.ingress)
	}
	return objects
}

func labelsOf(goal control.Goal) map[string]string {
	return map[string]string{nameLabel: goal.Workload.Name, instanceLabel: goal.ID, managedByLabel: managedBy}
}

// chosenBy are the labels that select the pods of a goal. They cannot be changed later, so
// they are the ones that stay.
func chosenBy(goal control.Goal) map[string]string {
	return map[string]string{nameLabel: goal.Workload.Name, instanceLabel: goal.ID}
}

func (e *exporter) meta(goal control.Goal, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: e.namespace(goal), Labels: labelsOf(goal)}
}

// objects makes the objects of a goal. The kind is the one that its pods are to be made by, or
// empty for the one that fits.
func (e *exporter) objects(document control.Goal, kind string) *made {
	document = document.Document()
	goal := long(document)
	on := e.report.on("goal " + goal.ID)
	e.unsaid(on, goal)
	e.translateNames(on, &goal)
	w := goal.Workload
	result := &made{goal: goal}

	if w.Models != nil {
		on.change("workload.models", "Kubernetes has no model gateway, so the containers need the API keys themselves, and no budget ends their use")
	}

	pod := &podMaker{exporter: e, on: on, goal: goal, names: make(map[string]bool), volumes: make(map[string]string)}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labelsOf(goal)}, Spec: pod.spec()}
	result.config, result.claims = pod.config, pod.claims
	every := w.Placement != nil && w.Placement.EveryNode
	if !e.options.Plain {
		template.Annotations = pod.annotations()
	}
	if w.Revision != "" {
		if template.Annotations == nil {
			template.Annotations = make(map[string]string)
		}
		template.Annotations[revisionAnnotation] = w.Revision
	}
	meta := e.meta(goal, w.Name)
	meta.Annotations = map[string]string{descriptionAnnotation: goal.Objective}
	if !e.options.Plain {
		raw, err := json.Marshal(document)
		if err != nil {
			on.refuse("", "%v", err)
		}
		meta.Annotations[GoalAnnotation] = string(raw)
		if err := apivalidation.ValidateAnnotationsSize(meta.Annotations); err != nil {
			on.refuse("", "the goal is kept in an annotation, and Kubernetes takes no more than 256 KiB of them; put large configs into the image, or use --plain")
		}
	}

	if kind == "" {
		switch {
		case w.Schedule != nil && w.Schedule.Once:
			kind = "Job"
		case w.Schedule != nil:
			kind = "CronJob"
		case every:
			kind = "DaemonSet"
		case ownsData(w):
			// It is the kind that never has two of the same pod, and that waits for a node
			// that is gone, as a4s does with data.
			kind = "StatefulSet"
		default:
			kind = "Deployment"
		}
	}
	selector := &metav1.LabelSelector{MatchLabels: chosenBy(goal)}
	replicas := int32(max(w.Replicas, 1))
	switch kind {
	case "Job":
		job := e.cronJob(on, goal, meta, template).Spec.JobTemplate.Spec
		result.workload = &batchv1.Job{TypeMeta: typeMeta("batch/v1", kind), ObjectMeta: meta, Spec: job}
	case "CronJob":
		result.workload = e.cronJob(on, goal, meta, template)
		if len(meta.Name) > 52 {
			on.refuse("workload.name", "the name of a CronJob has 52 characters at most, because those of its jobs begin with it")
		}
	case "StatefulSet":
		set := &appsv1.StatefulSet{TypeMeta: typeMeta("apps/v1", kind), ObjectMeta: meta}
		set.Spec = appsv1.StatefulSetSpec{Replicas: &replicas, Selector: selector, Template: template, VolumeClaimTemplates: pod.templates}
		if len(pod.templates) > 0 && w.StartOrder == "" {
			set.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
		}
		if _, serves := firstPort(w); serves {
			set.Spec.ServiceName = w.Name
		}
		result.workload = set
	case "DaemonSet":
		if len(pod.templates) > 0 {
			on.refuse("workload.volumes", "a DaemonSet has no volumes that are made for each of its pods; use a host path")
		}
		result.workload = &appsv1.DaemonSet{TypeMeta: typeMeta("apps/v1", kind), ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: selector, Template: template}}
	default:
		deployment := &appsv1.Deployment{TypeMeta: typeMeta("apps/v1", "Deployment"), ObjectMeta: meta}
		deployment.Spec = appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector, Template: template, Strategy: strategyOf(w)}
		if start := template.Spec.Containers[0].StartupProbe; start != nil {
			// Otherwise the rollout counts as failed while the container may still start.
			if limit := start.PeriodSeconds*start.FailureThreshold + 60; limit > 600 {
				deployment.Spec.ProgressDeadlineSeconds = &limit
			}
		}
		result.workload = deployment
	}
	if w.Schedule == nil {
		result.service = e.service(on, goal, template.Spec.Containers)
	}
	result.policy = e.policy(on, goal)
	if goal.Route != nil && !e.options.WithoutRoute {
		result.ingress = e.ingress(on, goal, result.service)
	}
	return result
}

func typeMeta(version, kind string) metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: version, Kind: kind}
}

func ownsData(w control.WorkloadSpec) bool {
	return w.Engine != "" || slices.ContainsFunc(w.Volumes, func(ref control.VolumeRef) bool { return !ref.Shared })
}

// unsaid reports what a goal says that no object can. The goal is still there in full, in the
// annotation, but nobody in Kubernetes acts on it.
func (e *exporter) unsaid(on subject, goal control.Goal) {
	w := goal.Workload
	if w.Runtime != nil {
		on.refuse("workload.runtime", "nobody in Kubernetes counts what an agent spends or keeps it to its tools")
	}
	if len(w.Services) > 0 {
		on.change("workload.services", "its further names belong to Services, which are not made from them")
	}
	if goal.Update != nil {
		on.change("update", "nobody follows the registry there; the image stays the one that is named")
	}
	if goal.Canary != nil {
		on.change("canary", "a Deployment shares requests out equally and holds no update back")
	}
	if w.NodeLoss != "" {
		on.change("workload.node_loss", "whether pods of a lost node are replaced depends on the kind: those of a Deployment are, that of a StatefulSet is not")
	}
	if w.Placement != nil && w.Placement.MaxPerDomain > 1 {
		on.change("workload.placement", "only one copy on each node can be asked for in this way, so %d in one place are not", w.Placement.MaxPerDomain)
	}
	for _, container := range append(steps(w), w.Containers...) {
		if container.Attestation != nil {
			on.change("workload.attestation", "nobody checks there who has built the image")
		}
		if container.StopSignal != "" {
			on.change("workload.containers.stop_signal", "the signal is the one of the image, or TERM; Kubernetes can be told another one only with the feature ContainerStopSignals")
		}
	}
	for _, step := range w.Init {
		if step.Run == control.RunPerChange {
			on.change("workload.init", "step %q runs before every start of a pod and not once for each change", step.Name)
		}
		if step.Rerun != control.RerunAllowed {
			on.change("workload.init", "step %q is run again after it has failed, and nobody is asked first", step.Name)
		}
	}
	if route := goal.Route; route != nil {
		if e.options.WithoutRoute {
			on.change("route", "it is left out, so somebody else has to lead visitors there, and to keep out whom the route keeps out")
			return
		}
		if route.Login != nil {
			on.refuse("route.login", "an Ingress asks nobody for a password, so the app would be open; --without-route leaves out how it is reached")
		}
		if len(route.Block) > 0 {
			on.refuse("route.block", "an Ingress blocks nothing, so what is closed would be open; --without-route leaves out how it is reached")
		}
		if route.HSTS != nil || route.MaxBodyKB != 0 || len(route.Expect) > 0 {
			on.change("route", "hsts, max_body_kb and expect are up to the ingress controller there")
		}
		if route.Node != "" {
			on.change("route.node", "the ingress controller decides where visitors arrive")
		}
	}
}

func steps(w control.WorkloadSpec) []control.WorkloadContainer {
	var containers []control.WorkloadContainer
	for _, step := range w.Init {
		containers = append(containers, step.WorkloadContainer)
	}
	return containers
}

func strategyOf(w control.WorkloadSpec) appsv1.DeploymentStrategy {
	rolling := func(surge, unavailable int32) appsv1.DeploymentStrategy {
		more, fewer := intstr.FromInt32(surge), intstr.FromInt32(unavailable)
		return appsv1.DeploymentStrategy{
			Type:          appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &more, MaxUnavailable: &fewer},
		}
	}
	switch {
	case w.Replicas <= 1 && (w.Replace == control.ReplaceStopFirst || len(w.Volumes) > 0):
		return appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	case w.Replicas <= 1:
		return rolling(1, 0)
	default:
		// a4s takes one copy out of the traffic, replaces it, and goes on with the next.
		return rolling(0, 1)
	}
}

func (e *exporter) cronJob(on subject, goal control.Goal, meta metav1.ObjectMeta, template corev1.PodTemplateSpec) *batchv1.CronJob {
	schedule := goal.Workload.Schedule
	job := &batchv1.CronJob{TypeMeta: typeMeta("batch/v1", "CronJob"), ObjectMeta: meta}
	if schedule.After != "" {
		on.refuse("workload.schedule.after", "Kubernetes has no job that follows another one; a CronJob can do both in turn, with the first one as an init container")
	}
	if len(schedule.Protects) > 0 {
		on.change("workload.schedule.protects", "nobody watches there how old the last proven backup is")
	}
	if schedule.RequiredCompletions() != 1 || goal.Workload.Replicas > 1 {
		on.refuse("workload.schedule.completions", "only jobs of one container can be converted")
	}
	template.Spec.RestartPolicy = corev1.RestartPolicyNever
	zone, retries := "Etc/UTC", int32(schedule.Retries)
	deadline := int64((schedule.RunDeadline() + time.Second - 1) / time.Second)
	job.Spec = batchv1.CronJobSpec{
		Schedule: schedule.Cron, TimeZone: &zone, ConcurrencyPolicy: batchv1.ForbidConcurrent,
		JobTemplate: batchv1.JobTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labelsOf(goal)},
			Spec:       batchv1.JobSpec{BackoffLimit: &retries, ActiveDeadlineSeconds: &deadline, Template: template},
		},
	}
	if schedule.ConcurrencyPolicyOrDefault() == control.ConcurrencyReplace {
		job.Spec.ConcurrencyPolicy = batchv1.ReplaceConcurrent
	}
	return job
}

func (e *exporter) service(on subject, goal control.Goal, containers []corev1.Container) *corev1.Service {
	if len(containers) == 0 || len(containers[0].Ports) == 0 {
		return nil
	}
	service := &corev1.Service{TypeMeta: typeMeta("v1", "Service"), ObjectMeta: e.meta(goal, goal.Workload.Name)}
	if wrong := validation.IsDNS1035Label(goal.Workload.Name); len(wrong) > 0 {
		on.refuse("workload.name", "%q cannot be the name of a Service: %s", goal.Workload.Name, wrong[0])
	}
	service.Spec.Type = corev1.ServiceTypeClusterIP
	service.Spec.Selector = chosenBy(goal)
	for _, port := range containers[0].Ports {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{
			Name: port.Name, Port: port.ContainerPort, TargetPort: intstr.FromString(port.Name), Protocol: corev1.ProtocolTCP,
		})
	}
	return service
}

// policy says the same as the policy of a goal, and what a4s always lets through besides.
func (e *exporter) policy(on subject, goal control.Goal) *networkingv1.NetworkPolicy {
	policy := goal.Workload.Policy
	if policy == nil {
		return nil
	}
	made := &networkingv1.NetworkPolicy{TypeMeta: typeMeta("networking.k8s.io/v1", "NetworkPolicy"), ObjectMeta: e.meta(goal, goal.Workload.Name)}
	made.Spec.PodSelector = metav1.LabelSelector{MatchLabels: chosenBy(goal)}
	made.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := func(number int) []networkingv1.NetworkPolicyPort {
		if number == 0 {
			return nil
		}
		value := intstr.FromInt32(int32(number))
		return []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &value}}
	}
	first, serves := firstPort(goal.Workload)
	for _, rule := range policy.Ingress {
		number := rule.Port
		if number == 0 && serves {
			number = first
		}
		peer := e.block(rule.FromCIDR, nil)
		if rule.FromWorkload != "" {
			peer = e.peer(on, goal, rule.FromWorkload)
		}
		made.Spec.Ingress = append(made.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{Ports: port(number), From: []networkingv1.NetworkPolicyPeer{peer}})
	}
	if goal.Route != nil && !e.options.WithoutRoute {
		if e.options.IngressNamespace == "" {
			on.change("workload.policy", "the gateway of a4s always gets through, and here nobody lets the ingress controller in (--ingress-namespace NAME)")
		} else {
			made.Spec.Ingress = append(made.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{Ports: port(first), From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: e.options.IngressNamespace}},
			}}})
		}
	}
	dns := intstr.FromInt32(53)
	made.Spec.Egress = append(made.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: "kube-system"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
		}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
	})
	for _, rule := range policy.Egress {
		if rule.ToHost != "" {
			on.change("workload.policy", "Kubernetes knows no rules for host names, so connections to %s are not allowed there; add a rule of your network plugin", rule.ToHost)
			continue
		}
		var except []string
		if prefix, err := netip.ParsePrefix(rule.ToCIDR); err == nil {
			except = control.InnerWithin(prefix.Masked())
		}
		peer := e.block(rule.ToCIDR, except)
		if rule.ToWorkload != "" {
			peer = e.peer(on, goal, rule.ToWorkload)
		}
		made.Spec.Egress = append(made.Spec.Egress, networkingv1.NetworkPolicyEgressRule{Ports: port(rule.Port), To: []networkingv1.NetworkPolicyPeer{peer}})
	}
	return made
}

func (e *exporter) block(cidr string, except []string) networkingv1.NetworkPolicyPeer {
	if prefix, err := netip.ParsePrefix(cidr); err == nil {
		// Kubernetes warns about an address with bits beyond the prefix, and will refuse it.
		cidr = prefix.Masked().String()
	}
	return networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}
}

func (e *exporter) peer(on subject, goal control.Goal, workload string) networkingv1.NetworkPolicyPeer {
	other, known := e.byWorkload[workload]
	if !known {
		on.change("workload.policy", "workload %q is not converted here; it is taken to be in the same namespace, with the labels that a4s gives", workload)
		return networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{nameLabel: workload}}}
	}
	peer := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: chosenBy(other)}}
	if theirs := e.namespace(other); theirs != e.namespace(goal) {
		if theirs == "" {
			theirs = DefaultNamespace
		}
		peer.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: theirs}}
	}
	return peer
}

func (e *exporter) ingress(on subject, goal control.Goal, service *corev1.Service) *networkingv1.Ingress {
	route := goal.Route
	if route.Exposure != "public" {
		// Whatever serves an Ingress usually serves it to everybody.
		on.change("route.exposure", "it is only for the tailnet, so it is left out: an Ingress could make it public")
		return nil
	}
	if route.Port != 80 && route.Port != 443 {
		on.refuse("route.port", "an Ingress is served on 80 and 443")
	}
	if service == nil {
		on.refuse("route", "the app has no port that it could lead to")
		return nil
	}
	made := &networkingv1.Ingress{TypeMeta: typeMeta("networking.k8s.io/v1", "Ingress"), ObjectMeta: e.meta(goal, goal.Workload.Name)}
	if e.options.IngressClass != "" {
		made.Spec.IngressClassName = &e.options.IngressClass
	}
	hosts := append([]string{route.Host}, route.Aliases...)
	for _, host := range hosts {
		if len(validation.IsDNS1123Subdomain(host)) > 0 && len(validation.IsWildcardDNS1123Subdomain(host)) > 0 {
			on.refuse("route.host", "%q cannot be the host of an Ingress", host)
		}
	}
	if route.Port == 443 {
		made.Spec.TLS = []networkingv1.IngressTLS{{Hosts: hosts, SecretName: goal.Workload.Name + "-tls"}}
		on.change("route.port", "somebody has to put a certificate into Secret %s-tls, for example cert-manager; the gateway of a4s gets its own", goal.Workload.Name)
	}
	kind, begins := networkingv1.PathTypePrefix, route.Path
	if begins == "" {
		begins = "/"
	}
	for _, host := range hosts {
		made.Spec.Rules = append(made.Spec.Rules, networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{
			HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path: begins, PathType: &kind, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: service.Name, Port: networkingv1.ServiceBackendPort{Name: service.Spec.Ports[0].Name},
				}},
			}}},
		}})
	}
	return made
}

// podMaker makes the pod of one goal, and what has to be there before it.
type podMaker struct {
	exporter *exporter
	on       subject
	goal     control.Goal
	config   *corev1.ConfigMap
	claims   []*corev1.PersistentVolumeClaim
	// templates are the claims that Kubernetes makes for each pod.
	templates []corev1.PersistentVolumeClaim
	// names are the names of volumes that are taken, and volumes finds the one for a source.
	names   map[string]bool
	volumes map[string]string
	list    []corev1.Volume
}

// annotations change with what a pod does not notice by itself.
func (p *podMaker) annotations() map[string]string {
	annotations := make(map[string]string)
	if p.config != nil {
		raw, _ := json.Marshal(p.config.Data)
		digest := sha256.Sum256(raw)
		annotations[configAnnotation] = hex.EncodeToString(digest[:])
	}
	if secrets := p.goal.Workload.Secrets; len(secrets) > 0 {
		versions := make(map[string]string, len(secrets))
		for _, ref := range secrets {
			versions[ref.Name] = ref.Version
		}
		raw, _ := json.Marshal(versions)
		annotations[versionsAnnotation] = string(raw)
	}
	if len(annotations) == 0 {
		return nil
	}
	return annotations
}

func (p *podMaker) spec() corev1.PodSpec {
	w := p.goal.Workload
	no := false
	spec := corev1.PodSpec{
		AutomountServiceAccountToken: &no, EnableServiceLinks: &no,
		SecurityContext: &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
	}
	if w.DNS != nil && len(w.DNS.Search) > 0 {
		spec.DNSConfig = &corev1.PodDNSConfig{Searches: slices.Clone(w.DNS.Search)}
	}
	if w.TerminationSeconds > 0 {
		grace := int64(w.TerminationSeconds)
		spec.TerminationGracePeriodSeconds = &grace
	}
	p.prepare(w)
	for _, step := range w.Init {
		spec.InitContainers = append(spec.InitContainers, p.container(step.WorkloadContainer))
	}
	for _, container := range w.Containers {
		spec.Containers = append(spec.Containers, p.container(container))
	}
	if w.Schedule == nil {
		p.probe(&spec.Containers[0], w)
	}
	spec.Volumes = p.list
	p.security(&spec, w)
	p.placement(&spec)
	return spec
}

// volume makes room for one volume under a name that is free.
func (p *podMaker) volume(kind, name string, source corev1.VolumeSource) string {
	free, taken := p.called(kind, name)
	if !taken {
		p.list = append(p.list, corev1.Volume{Name: free, VolumeSource: source})
	}
	return free
}

// called finds the name of a volume in the pod, and says whether it was given before.
func (p *podMaker) called(kind, name string) (string, bool) {
	key := kind + " " + name
	if used, there := p.volumes[key]; there {
		return used, true
	}
	free := name
	if p.names[free] || len(validation.IsDNS1123Label(free)) > 0 {
		digest := sha256.Sum256([]byte(key))
		free = kind + "-" + hex.EncodeToString(digest[:4])
	}
	p.names[free], p.volumes[key] = true, free
	return free, false
}

// prepare makes the volumes in the order in which the goal names them.
func (p *podMaker) prepare(w control.WorkloadSpec) {
	size := p.exporter.options.StorageMB
	if size == 0 {
		size = defaultStorageMB
	}
	for _, ref := range w.Volumes {
		if ref.Each {
			// The pod does not list it: a container that mounts this name gets the claim that is
			// made for the pod.
			name, _ := p.called("volume", ref.Name)
			template := corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name}}
			template.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			template.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: mebibytes(size)}
			p.templates = append(p.templates, template)
			if p.exporter.options.StorageMB == 0 {
				p.on.change("workload.volumes", "a goal does not say how large a volume gets, so claim template %q asks for %d MiB (--storage 10Gi)", ref.Name, size)
			}
			continue
		}
		p.volume("volume", ref.Name, corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: ref.Name, ReadOnly: ref.Shared || ref.ReadOnly,
		}})
		if ref.Shared {
			p.on.change("workload.volumes", "claim %q belongs to another app, so both have to run on the node that has its data", ref.Name)
			continue
		}
		claim := &corev1.PersistentVolumeClaim{TypeMeta: typeMeta("v1", "PersistentVolumeClaim"), ObjectMeta: p.exporter.meta(p.goal, ref.Name)}
		claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		claim.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: mebibytes(size)}
		p.claims = append(p.claims, claim)
		if p.exporter.options.StorageMB == 0 {
			p.on.change("workload.volumes", "a goal does not say how large a volume gets, so claim %q asks for %d MiB (--storage 10Gi)", ref.Name, size)
		}
	}
	if len(w.Configs) > 0 {
		p.config = &corev1.ConfigMap{TypeMeta: typeMeta("v1", "ConfigMap"), ObjectMeta: p.exporter.meta(p.goal, w.Name+"-config"), Data: make(map[string]string)}
		source := &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: p.config.Name}}
		for _, config := range w.Configs {
			p.config.Data[config.Name] = config.Content
		}
		if slices.ContainsFunc(w.Configs, func(config control.Config) bool { return config.Executable }) {
			// Naming one of them leaves out the others, so all are named.
			for _, config := range w.Configs {
				item := corev1.KeyToPath{Key: config.Name, Path: config.Name}
				if config.Executable {
					mode := int32(0o555)
					item.Mode = &mode
				}
				source.Items = append(source.Items, item)
			}
		}
		p.volume("config", "config", corev1.VolumeSource{ConfigMap: source})
	}
	for _, scratch := range w.Scratch {
		if scratch.OnDisk {
			p.volume("scratch", scratch.Name, corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}})
			continue
		}
		size := mebibytes(scratch.SizeMB)
		p.volume("scratch", scratch.Name, corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &size}})
	}
	for _, host := range w.HostPaths {
		p.volume("host", host.Name, corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: host.Path}})
		p.on.change("workload.host_paths", "a directory of the node is refused in namespaces with the pod security level baseline or restricted")
	}
	needed := make(map[string][]string)
	need := func(name, key string) {
		if key == "" {
			key = rawKey
		}
		if !slices.Contains(needed[name], key) {
			needed[name] = append(needed[name], key)
		}
	}
	for _, container := range append(steps(w), w.Containers...) {
		for _, variable := range container.Env {
			if variable.Secret != nil {
				need(variable.Secret.Name, variable.Secret.Key)
			}
		}
		for _, mount := range container.Mounts {
			if mount.Secret != "" {
				need(mount.Secret, mount.Key)
			}
			for _, file := range mount.Files {
				if file.Secret != "" {
					need(file.Secret, file.Key)
				}
			}
		}
	}
	for _, name := range sortedKeys(needed) {
		slices.Sort(needed[name])
		p.on.change("workload.secrets", "a goal has no values, so Secret %s has to be made there, with %s", name, strings.Join(needed[name], ", "))
		if wrong := validation.IsDNS1123Subdomain(name); len(wrong) > 0 {
			p.on.refuse("workload.secrets", "%q cannot be the name of a Secret: %s", name, wrong[0])
		}
	}
}

// rawKey is the entry for a secret that is one value and has no entries in a4s.
const rawKey = "value"

func mebibytes(size int) resource.Quantity {
	return *resource.NewQuantity(int64(size)*mebibyte, resource.BinarySI)
}

func (p *podMaker) container(c control.WorkloadContainer) corev1.Container {
	no, readOnly := false, !c.WritableRoot
	made := corev1.Container{
		Name: c.Name, Image: c.Image, WorkingDir: c.WorkDir, Command: escapeAll(c.Command), Args: escapeAll(c.Args),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &readOnly,
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
	for _, name := range c.AddCapabilities {
		made.SecurityContext.Capabilities.Add = append(made.SecurityContext.Capabilities.Add, corev1.Capability(name))
		if name != "NET_BIND_SERVICE" {
			p.on.change("workload.containers.add_capabilities", "%s is refused in namespaces with the pod security level restricted", name)
		}
	}
	if c.User != nil && c.User.UID != nil {
		user := int64(*c.User.UID)
		made.SecurityContext.RunAsUser = &user
		yes := user != 0
		made.SecurityContext.RunAsNonRoot = &yes
		if !yes {
			p.on.change("workload.containers.user", "root is refused in namespaces with the pod security level restricted")
		}
		if c.User.GID != nil {
			group := int64(*c.User.GID)
			made.SecurityContext.RunAsGroup = &group
		}
	} else {
		p.on.change("workload.user", "the goal names no user, so it is the one of the image; if that is root, the pod security level restricted refuses it")
	}
	usable := c.UsableResources()
	list := func(r control.Resources) corev1.ResourceList {
		return corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewMilliQuantity(int64(r.CPUMillis), resource.DecimalSI), corev1.ResourceMemory: mebibytes(r.MemoryMB),
		}
	}
	made.Resources = corev1.ResourceRequirements{Requests: list(c.Requests), Limits: list(usable)}
	if gpu := c.GPU; gpu != nil {
		if gpu.Kind == "" {
			p.on.refuse("workload.containers.gpu", "Kubernetes wants to know whose it is: say so in kind, such as nvidia.com/gpu")
		} else {
			made.Resources.Limits[corev1.ResourceName(gpu.Kind)] = *resource.NewQuantity(int64(gpu.Count), resource.DecimalSI)
		}
		if gpu.MemoryMB > 0 {
			p.on.change("workload.containers.gpu.memory_mb", "Kubernetes knows nothing about the memory of a GPU, and gives it to one container alone")
		}
	}
	for _, port := range c.Ports {
		name := port.Name
		if name == "" || len(validation.IsValidPortName(name)) > 0 {
			name = portName(port.Port)
		}
		made.Ports = append(made.Ports, corev1.ContainerPort{Name: name, ContainerPort: int32(port.Port), Protocol: corev1.ProtocolTCP})
	}
	for _, variable := range c.Env {
		entry := corev1.EnvVar{Name: variable.Name, Value: escape(variable.Value)}
		if ref := variable.Secret; ref != nil {
			key := ref.Key
			if key == "" {
				key = rawKey
			}
			entry.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name}, Key: key}}
		}
		if field := fieldOf[variable.From]; field != "" {
			entry.ValueFrom = &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: field}}
		}
		made.Env = append(made.Env, entry)
	}
	for _, mount := range c.Mounts {
		made.VolumeMounts = append(made.VolumeMounts, p.mount(mount))
	}
	if c.ShmMB > 0 {
		size := mebibytes(c.ShmMB)
		name := p.volume("shm", "shm-"+c.Name, corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &size}})
		made.VolumeMounts = append(made.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: shmPath})
	}
	return made
}

// fieldOf is where a pod says what a container can be told about its copy.
var fieldOf = map[string]string{
	control.EnvFromCopy: "metadata.name", control.EnvFromAddress: "status.podIP", control.EnvFromNode: "spec.nodeName",
}

// directory makes the volume for a directory of configs and secrets.
func (p *podMaker) directory(mount control.ContainerMount) string {
	source := &corev1.ProjectedVolumeSource{}
	executable := int32(0o555)
	for _, file := range mount.Files {
		item := corev1.KeyToPath{Key: file.Key, Path: file.Name}
		if file.Config != "" {
			item.Key = file.Config
			for _, config := range p.goal.Workload.Configs {
				if config.Name == file.Config && config.Executable {
					item.Mode = &executable
				}
			}
			source.Sources = append(source.Sources, corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: p.config.Name}, Items: []corev1.KeyToPath{item},
			}})
			continue
		}
		if item.Key == "" {
			item.Key = rawKey
		}
		if file.Executable {
			item.Mode = &executable
		}
		source.Sources = append(source.Sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: file.Secret}, Items: []corev1.KeyToPath{item},
		}})
	}
	// Two mounts with the same files are one volume.
	raw, _ := json.Marshal(mount.Files)
	digest := sha256.Sum256(raw)
	return p.volume("files", "files-"+hex.EncodeToString(digest[:4]), corev1.VolumeSource{Projected: source})
}

func (p *podMaker) mount(mount control.ContainerMount) corev1.VolumeMount {
	made := corev1.VolumeMount{MountPath: mount.Path, ReadOnly: mount.ReadOnly}
	switch {
	case len(mount.Files) > 0:
		made.Name, made.ReadOnly = p.directory(mount), true
	case mount.Volume != "":
		made.Name, made.SubPath = p.volumes["volume "+mount.Volume], mount.SubPath
	case mount.Config != "":
		// One file and not a directory, which would hide what the image has there.
		made.Name, made.SubPath, made.ReadOnly = p.volumes["config config"], mount.Config, true
	case mount.Scratch != "":
		made.Name, made.SubPath = p.volumes["scratch "+mount.Scratch], mount.SubPath
	case mount.HostPath != "":
		made.Name = p.volumes["host "+mount.HostPath]
	case mount.Secret != "":
		key := mount.Key
		if key == "" {
			key = rawKey
		}
		made.Name = p.volume("secret", "secret-"+strings.ReplaceAll(mount.Secret, ".", "-"), corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: mount.Secret}})
		made.SubPath, made.ReadOnly = key, true
		for index := range p.list {
			if source := p.list[index].Secret; source != nil && p.list[index].Name == made.Name &&
				!slices.ContainsFunc(source.Items, func(item corev1.KeyToPath) bool { return item.Key == key }) {
				item := corev1.KeyToPath{Key: key, Path: key}
				if mount.Executable {
					mode := int32(0o555)
					item.Mode = &mode
				}
				source.Items = append(source.Items, item)
			}
		}
	}
	return made
}

// probe asks the question of a4s in the three ways that Kubernetes has.
func (p *podMaker) probe(container *corev1.Container, w control.WorkloadSpec) {
	c := w.Containers[0]
	ready := c.Ready
	if ready == nil {
		if len(c.Ports) == 0 {
			return
		}
		ready = &control.ProbeSpec{Kind: control.ProbeTCP}
	}
	var handler corev1.ProbeHandler
	port, _ := c.PortOf(ready.Port)
	name := intstr.FromInt32(int32(port))
	for _, each := range container.Ports {
		if each.ContainerPort == int32(port) {
			name = intstr.FromString(each.Name)
		}
	}
	switch {
	case w.Engine == "postgres":
		handler.Exec = &corev1.ExecAction{Command: []string{"pg_isready", "--quiet", "--host=127.0.0.1", fmt.Sprintf("--port=%d", port)}}
	case ready.Kind == control.ProbeHTTP || ready.Kind == control.ProbeHTTPS:
		path := ready.Path
		if path == "" {
			path = "/"
		}
		handler.HTTPGet = &corev1.HTTPGetAction{Path: path, Port: name}
		if ready.Kind == control.ProbeHTTPS {
			handler.HTTPGet.Scheme = corev1.URISchemeHTTPS
		}
		for _, header := range ready.Headers {
			handler.HTTPGet.HTTPHeaders = append(handler.HTTPGet.HTTPHeaders, corev1.HTTPHeader{Name: header.Name, Value: header.Value})
		}
	case ready.Kind == control.ProbeExec:
		handler.Exec = &corev1.ExecAction{Command: slices.Clone(ready.Command)}
	case ready.Kind == control.ProbeTCP:
		handler.TCPSocket = &corev1.TCPSocketAction{Port: name}
	default:
		return
	}
	ask := func(every, failures, successes int) *corev1.Probe {
		timeout := ready.TimeoutSeconds
		if timeout == 0 {
			timeout = 3
		}
		return &corev1.Probe{
			ProbeHandler: handler, PeriodSeconds: int32(every), TimeoutSeconds: int32(timeout),
			FailureThreshold: int32(failures), SuccessThreshold: int32(max(1, successes)),
		}
	}
	failures := ready.Failures
	if failures == 0 {
		failures = control.DefaultProbeFailures
	}
	container.ReadinessProbe = ask(10, failures, ready.Successes)
	start, unhealthy, restart := control.DefaultStartup, control.DefaultUnhealthy, true
	if w.Stateful || len(w.Volumes) > 0 || w.Engine != "" {
		start, unhealthy = control.StatefulPatience, control.StatefulPatience
	}
	if health := w.Health; health != nil {
		if health.Startup > 0 {
			start = health.Startup.Duration()
		}
		if health.Unhealthy > 0 {
			unhealthy = health.Unhealthy.Duration()
		}
		restart = health.Restart != control.RestartNever
	}
	if restart {
		container.StartupProbe = ask(5, times(start, 5*time.Second), 1)
		container.LivenessProbe = ask(10, times(unhealthy, 10*time.Second), 1)
	}
}

// times is how often something fits into a while, rounded up.
func times(while, every time.Duration) int { return max(1, int((while+every-1)/every)) }

func (p *podMaker) security(spec *corev1.PodSpec, w control.WorkloadSpec) {
	var groups []int64
	for _, container := range append(steps(w), w.Containers...) {
		if container.User == nil {
			continue
		}
		for _, id := range container.User.Groups {
			if !slices.Contains(groups, int64(id)) {
				groups = append(groups, int64(id))
			}
		}
	}
	for _, ref := range w.Volumes {
		if ref.Owner == nil {
			continue
		}
		group := int64(ref.Owner.GID)
		if has := spec.SecurityContext.FSGroup; has != nil && *has != group {
			p.on.change("workload.volumes.owner", "all volumes of a pod belong to one group, which is %d", *has)
			continue
		}
		spec.SecurityContext.FSGroup = &group
		change := corev1.FSGroupChangeOnRootMismatch
		spec.SecurityContext.FSGroupChangePolicy = &change
	}
	if fs := spec.SecurityContext.FSGroup; fs != nil {
		groups = slices.DeleteFunc(groups, func(id int64) bool { return id == *fs })
	}
	spec.SecurityContext.SupplementalGroups = groups
}

func (p *podMaker) placement(spec *corev1.PodSpec) {
	limits, w := p.goal.Constraints, p.goal.Workload
	for _, name := range sortedKeys(limits.RequiredLabels) {
		value := limits.RequiredLabels[name]
		if len(content.IsLabelKey(name)) > 0 || len(content.IsLabelValue(value)) > 0 {
			p.on.refuse("constraints.required_labels", "%s=%s cannot be a label in Kubernetes", name, value)
			continue
		}
		if spec.NodeSelector == nil {
			spec.NodeSelector = make(map[string]string)
		}
		spec.NodeSelector[name] = value
		p.on.change("constraints.required_labels", "a node there has to have the label %s=%s", name, value)
	}
	affinity := &corev1.Affinity{}
	if len(limits.AllowedNodes) > 0 {
		affinity.NodeAffinity = &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: hostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(limits.AllowedNodes),
			}}}},
		}}
		p.on.change("constraints.allowed_nodes", "it runs on %s and nowhere else, so nodes of that name have to be there", strings.Join(limits.AllowedNodes, ", "))
	}
	if w.Placement != nil && w.Placement.MaxPerDomain == 1 {
		affinity.PodAntiAffinity = &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: chosenBy(p.goal)}, TopologyKey: hostnameLabel,
		}}}
	}
	if affinity.NodeAffinity != nil || affinity.PodAntiAffinity != nil {
		spec.Affinity = affinity
	}
}
