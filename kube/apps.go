package kube

import (
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/arcbjorn/a4s/control"
)

// Options are the decisions that neither a goal nor an object can make.
type Options struct {
	// Namespace is where objects go that are made from a goal without one.
	Namespace string
	// Secrets gives the version of each secret, by its name or by namespace/name.
	// Kubernetes has none, and the value of a Secret is never read here.
	Secrets map[string]string
	// IDs names the goal of an object, by namespace/name, where the usual one does not do.
	IDs map[string]string
	// ScratchMB is the size of an emptyDir that names none.
	ScratchMB int
	// RouteNode is the node whose gateway serves the routes.
	RouteNode string
	// IngressNamespace is where the ingress controller runs, for the network policies.
	IngressNamespace string
	// IngressClass is the ingressClassName of an Ingress.
	IngressClass string
	// WithoutRoute leaves out how an app is reached from outside.
	WithoutRoute bool
	// StorageMB is what a claim asks for. A goal does not say how large a volume gets.
	StorageMB int
	// Plain converts what is there and neither keeps the original nor looks for one.
	Plain bool
	// Cluster is set for objects that stay in Kubernetes, see Cluster.
	Cluster *Cluster

	// known are the goals that some of the objects have already, by namespace/name.
	known known
}

const (
	defaultStorageMB = 1024
	// defaultCPULimit is for a container that names none, which is common advice in
	// Kubernetes. A container of a4s always has one, and the request would be a bad one:
	// a process that may use no more than it needs at rest does not get through its start.
	defaultCPULimit = 1000
	// defaultJobDeadline is for a job that names none. a4s would stop it after an hour.
	defaultJobDeadline = 24 * time.Hour
)

// importer makes goals from objects.
type importer struct {
	options Options
	report  *report
	objects []*Object
	apps    []*app
	used    map[*Object]bool
	// byName finds objects by kind, namespace and name.
	byName map[string]*Object
	// namespaces holds the labels of each namespace that is mentioned.
	namespaces map[string]labels.Set
	claims     map[string]*claim
	// volumes holds which claim has a name of a4s.
	volumes map[string]string
	// images is what the registry said about each image.
	images map[string]answer
}

// app is a workload on its way to a goal.
type app struct {
	object *Object
	on     subject
	// pod is a copy that is emptied field by field.
	pod    *corev1.PodSpec
	path   string
	labels labels.Set
	job    bool
	goal   control.Goal
	// ports are those of all containers, by the name they have in Kubernetes.
	ports []corev1.ContainerPort
	// primary is the port that a Service leads to, and so the port of the workload.
	primary int32
	// templates are the volumes that a StatefulSet makes claims for, by the name of the first
	// one. With several copies, each has a volume of its own.
	templates map[string]string
	each      bool
	// account is the service account that the pod runs as, if it has one of its own.
	account                string
	mountsToken, usesToken bool
	// apiOpen says that a policy lets it go to the API.
	apiOpen bool
	// bare is a pod that was created directly, and annotations are what it says about itself.
	bare        bool
	annotations map[string]string
	// sources are the objects that the goal is made from.
	sources []*Object
	// configs says which entry of which ConfigMap a config is from.
	configs map[string]configKey
	// believed is what is only known from a running pod.
	believed []*seen
	// cluster and stopped are for an app that stays in Kubernetes: scaled to nothing, it has
	// no goal until somebody scales it up again.
	cluster, stopped bool
	// waiting says that something it needs is not there yet.
	waiting bool
	// inline are values that must not be in a goal, see AppGoal.
	inline map[string]string
	// leftovers refuses what nobody has read, once everybody has.
	leftovers func()
}

type configKey struct {
	object *Object
	key    string
}

func (a *app) namespace() string { return a.object.Namespace }

func (a *app) workload() *control.WorkloadSpec { return &a.goal.Workload }

func (i *importer) uses(a *app, object *Object) {
	i.used[object] = true
	if !slices.Contains(a.sources, object) {
		a.sources = append(a.sources, object)
	}
}

func (i *importer) find(kind, namespace, name string) *Object {
	return i.byName[kind+" "+namespace+"/"+name]
}

func (i *importer) all(kind string) []*Object {
	var found []*Object
	for _, object := range i.objects {
		if object.Kind == kind {
			found = append(found, object)
		}
	}
	return found
}

// importObjects converts what it can and reports the rest. The goals are there even if
// something was refused, so that two of them can be compared.
func importObjects(objects []*Object, options Options, report *report) *importer {
	i := &importer{
		options: options, report: report, objects: objects,
		used: make(map[*Object]bool), byName: make(map[string]*Object),
		namespaces: make(map[string]labels.Set), claims: make(map[string]*claim), volumes: make(map[string]string),
		images: make(map[string]answer),
	}
	for _, object := range objects {
		i.byName[object.key()] = object
		if object.Kind != "Namespace" && i.namespaces[object.Namespace] == nil {
			i.namespaces[object.Namespace] = labels.Set{namespaceNameLabel: object.Namespace}
		}
	}
	for _, object := range i.all("Namespace") {
		i.namespace(object)
	}
	for _, object := range objects {
		switch typed := object.typed.(type) {
		case *appsv1.Deployment:
			i.deployment(object, typed.DeepCopy())
		case *appsv1.StatefulSet:
			i.statefulSet(object, typed.DeepCopy())
		case *appsv1.DaemonSet:
			i.daemonSet(object, typed.DeepCopy())
		case *corev1.Pod:
			// Without a cluster behind it, a pod is only read for what is known about it.
			if options.Cluster != nil {
				i.barePod(object, typed.DeepCopy())
			}
		case *batchv1.CronJob:
			i.cronJob(object, typed.DeepCopy())
		case *batchv1.Job:
			i.job(object, typed.DeepCopy())
		}
	}
	i.checkNames()
	i.findClaims()
	for _, object := range i.all("Service") {
		i.service(object, object.typed.(*corev1.Service).DeepCopy())
	}
	for _, a := range i.apps {
		i.podSpec(a)
	}
	for _, a := range i.apps {
		i.policy(a)
	}
	i.routes()
	for _, a := range i.apps {
		a.leftovers()
		if options.Cluster == nil {
			i.translateNames(a)
		}
	}
	i.unused()
	return i
}

func (i *importer) namespace(object *Object) {
	namespace := object.typed.(*corev1.Namespace).DeepCopy()
	on := i.report.on(object.String())
	set := labels.Set{namespaceNameLabel: object.Name}
	for name, value := range namespace.Labels {
		set[name] = value
	}
	i.namespaces[object.Name] = set
	i.metadata(&namespace.ObjectMeta)
	namespace.Spec.Finalizers = slices.DeleteFunc(namespace.Spec.Finalizers,
		func(name corev1.FinalizerName) bool { return name == corev1.FinalizerKubernetes })
	take(&namespace.Status)
	take(&namespace.TypeMeta)
	leftovers(namespace, "", on)
}

// metadata reads what every object has. Labels and annotations are kept with the goal and
// mean nothing to a4s.
func (i *importer) metadata(meta *metav1.ObjectMeta) (annotations map[string]string) {
	take(&meta.Name)
	take(&meta.Namespace)
	take(&meta.Labels)
	take(&meta.UID)
	take(&meta.ResourceVersion)
	take(&meta.Generation)
	take(&meta.CreationTimestamp)
	take(&meta.ManagedFields)
	//lint:ignore SA1019 old objects still have it
	take(&meta.SelfLink)
	// Those of Kubernetes itself are there on many objects of a running cluster. One of
	// somebody else means that deleting the object has consequences.
	if i.options.Cluster != nil {
		// What an operator makes belongs to an object of its own. Kubernetes cleans up behind that
		// by itself, and what holds an object back when it is deleted is for the API to know.
		take(&meta.OwnerReferences)
		take(&meta.Finalizers)
		take(&meta.GenerateName)
	}
	meta.Finalizers = slices.DeleteFunc(meta.Finalizers, func(name string) bool { return strings.HasPrefix(name, "kubernetes.io/") })
	return take(&meta.Annotations)
}

// scoped is the name that something of a namespace has in a4s, where all names are one
// list. It leaves out what would only repeat it.
func scoped(namespace, name string) string {
	if namespace == DefaultNamespace || name == namespace || strings.HasPrefix(name, namespace+"-") {
		return name
	}
	return namespace + "-" + name
}

func (i *importer) newApp(object *Object, meta *metav1.ObjectMeta, template *corev1.PodTemplateSpec, path string) *app {
	a := &app{
		object: object, on: i.report.on(object.String()), pod: &template.Spec, path: path + ".spec",
		labels: labels.Set(template.Labels), cluster: i.options.Cluster != nil, configs: make(map[string]configKey), templates: make(map[string]string),
	}
	id := i.options.IDs[object.scope()]
	name := id
	if goal, there := i.options.known[object.scope()]; there && id == "" {
		id, name = goal.ID, goal.Workload.Name
	}
	if id == "" {
		id = scoped(object.Namespace, object.Name)
		name = id
	}
	annotations := i.metadata(meta)
	marks := i.metadata(&template.ObjectMeta)
	a.goal = control.Goal{APIVersion: control.APIVersion, ID: id, Objective: annotations[descriptionAnnotation]}
	a.goal.Workload.Name = name
	a.goal.Workload.Replicas = 1
	a.goal.Workload.Revision = marks[revisionAnnotation]
	if i.options.Cluster != nil {
		a.goal.Workload.DNS, a.goal.Workload.Revision = searches(object.Namespace), restarted(marks)
	}
	i.uses(a, object)
	if own := i.byName["Namespace "+object.Namespace]; own != nil {
		i.uses(a, own)
	}
	i.apps = append(i.apps, a)
	return a
}

// follows is what the goal of an app says about where it is from.
func (a *app) follows() string { return a.object.Kind + "/" + a.object.Name }

// checkNames refuses two apps that would have one name. One that has it already keeps it: whoever
// may create objects in one namespace must not take over the app of another one.
func (i *importer) checkNames() {
	owners := make(map[string]*app)
	for _, a := range i.apps {
		if other := owners[a.goal.ID]; other != nil {
			if i.holds(a) && !i.holds(other) {
				a, other = other, a
				owners[a.goal.ID] = other
			}
			a.on.refuse("metadata.name", "%s would be called %q too, and a4s has one list of names (another one: --id %s/%s=NAME)",
				other.object, a.goal.ID, a.object.Namespace, a.object.Name)
			continue
		}
		owners[a.goal.ID] = a
	}
}

func (i *importer) holds(a *app) bool {
	if i.options.Cluster == nil || i.options.Cluster.Holder == nil {
		return false
	}
	namespace, object := i.options.Cluster.Holder(a.goal.ID)
	return Follows(namespace, object, a.namespace(), a.follows())
}

// Follows reports whether a goal that says it is from the first object is from the second one. Goals of
// earlier versions only name the namespace.
func Follows(namespace, object, ofNamespace, ofObject string) bool {
	return namespace != "" && namespace == ofNamespace && (object == "" || object == ofObject)
}

func (a *app) selector(selector *metav1.LabelSelector) {
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		a.on.refuse("spec.selector", "%v", err)
		return
	}
	if selector == nil || parsed.Empty() || !parsed.Matches(a.labels) {
		a.on.refuse("spec.selector", "it does not select the pods of its own template, and Kubernetes refuses that too")
	}
}

func (a *app) replicas(replicas *int32) {
	if replicas == nil {
		return
	}
	if *replicas == 0 && a.cluster {
		a.stopped = true
		return
	}
	if *replicas < 1 {
		a.on.refuse("spec.replicas", "a goal is for something that runs; leave this one out until it does")
		return
	}
	a.workload().Replicas = int(*replicas)
}

func (i *importer) deployment(object *Object, d *appsv1.Deployment) {
	a := i.newApp(object, &d.ObjectMeta, &d.Spec.Template, "spec.template")
	a.replicas(take(&d.Spec.Replicas))
	a.selector(take(&d.Spec.Selector))
	strategy := take(&d.Spec.Strategy)
	switch strategy.Type {
	case appsv1.RecreateDeploymentStrategyType:
		a.workload().Replace = control.ReplaceStopFirst
		if a.workload().Replicas > 1 {
			a.on.change("spec.strategy", "a4s replaces one copy after the other, so both versions run for a while")
		}
	case appsv1.RollingUpdateDeploymentStrategyType, "":
		// With one copy it decides whether there are two for a moment. With several, one
		// is always replaced at a time.
		if rolling := strategy.RollingUpdate; rolling != nil && isNone(rolling.MaxSurge) && a.workload().Replicas == 1 {
			a.workload().Replace = control.ReplaceStopFirst
		}
	default:
		a.on.refuse("spec.strategy.type", "%q is not known", strategy.Type)
	}
	a.minReady(take(&d.Spec.MinReadySeconds))
	take(&d.Spec.RevisionHistoryLimit)
	take(&d.Spec.ProgressDeadlineSeconds)
	if take(&d.Spec.Paused) {
		a.on.refuse("spec.paused", "a goal is carried out as soon as it is there; convert it once the update may go on")
	}
	take(&d.Status)
	take(&d.TypeMeta)
	a.leftovers = func() { leftovers(d, "", a.on) }
}

func isNone(value *intstr.IntOrString) bool {
	return value != nil && (value.Type == intstr.Int && value.IntVal == 0 || value.Type == intstr.String && value.StrVal == "0%")
}

func (a *app) minReady(seconds int32) {
	if seconds > 0 {
		a.on.change("spec.minReadySeconds", "a copy gets requests as soon as it is ready; a canary has hold_for")
	}
}

func (i *importer) statefulSet(object *Object, s *appsv1.StatefulSet) {
	a := i.newApp(object, &s.ObjectMeta, &s.Spec.Template, "spec.template")
	a.replicas(take(&s.Spec.Replicas))
	a.selector(take(&s.Spec.Selector))
	a.minReady(take(&s.Spec.MinReadySeconds))
	take(&s.Spec.ServiceName)
	ordered := take(&s.Spec.PodManagementPolicy) != appsv1.ParallelPodManagement
	take(&s.Spec.RevisionHistoryLimit)
	strategy := take(&s.Spec.UpdateStrategy)
	switch strategy.Type {
	case appsv1.RollingUpdateStatefulSetStrategyType, "":
		if rolling := strategy.RollingUpdate; rolling != nil && rolling.Partition != nil && *rolling.Partition > 0 {
			a.on.refuse("spec.updateStrategy.rollingUpdate.partition", "a4s updates all copies; a canary holds an update back")
		}
	default:
		a.on.refuse("spec.updateStrategy.type", "a4s updates a copy when its goal changes, and not when somebody deletes it")
	}
	if ordinals := take(&s.Spec.Ordinals); ordinals != nil && ordinals.Start != 0 {
		a.on.refuse("spec.ordinals.start", "copies are counted from 0, and the claims are named after them")
	}
	if keep := take(&s.Spec.PersistentVolumeClaimRetentionPolicy); keep != nil {
		stays := func(policy appsv1.PersistentVolumeClaimRetentionPolicyType) bool {
			return policy == "" || policy == appsv1.RetainPersistentVolumeClaimRetentionPolicyType
		}
		if !stays(keep.WhenDeleted) || !stays(keep.WhenScaled) {
			a.on.change("spec.persistentVolumeClaimRetentionPolicy", "a4s never deletes a volume")
		}
	}
	templates := take(&s.Spec.VolumeClaimTemplates)
	switch {
	case a.workload().Replicas > 1 && len(templates) > 0:
		a.each = true
		if ordered {
			a.workload().StartOrder = control.StartOrderByReplica
		}
	case a.workload().Replicas > 1:
		a.on.change("spec.replicas", "only copies with volumeClaimTemplates have names of their own that others could call them by")
	}
	for index := range templates {
		template := templates[index]
		name := template.Name + "-" + object.Name + "-0"
		a.templates[template.Name] = name
		held := i.claim(object.Namespace, name)
		for ordinal := 1; ordinal < a.workload().Replicas; ordinal++ {
			i.ofPod(held, ordinal, object.Namespace, fmt.Sprintf("%s-%s-%d", template.Name, object.Name, ordinal))
		}
		held.spec(a.on, fmt.Sprintf("spec.volumeClaimTemplates[%d]", index), &template, i)
	}
	take(&s.Status)
	take(&s.TypeMeta)
	a.leftovers = func() { leftovers(s, "", a.on) }
}

func (i *importer) daemonSet(object *Object, d *appsv1.DaemonSet) {
	a := i.newApp(object, &d.ObjectMeta, &d.Spec.Template, "spec.template")
	a.workload().Placement = &control.Placement{EveryNode: true}
	a.selector(take(&d.Spec.Selector))
	a.minReady(take(&d.Spec.MinReadySeconds))
	take(&d.Spec.RevisionHistoryLimit)
	strategy := take(&d.Spec.UpdateStrategy)
	switch strategy.Type {
	case appsv1.RollingUpdateDaemonSetStrategyType, "":
		// a4s stops the copy of one node, starts the new one there, and goes on with the next.
	default:
		a.on.refuse("spec.updateStrategy.type", "a4s updates a copy when its goal changes, and not when somebody deletes it")
	}
	take(&d.Status)
	take(&d.TypeMeta)
	a.leftovers = func() { leftovers(d, "", a.on) }
}

func (i *importer) cronJob(object *Object, c *batchv1.CronJob) {
	a := i.newApp(object, &c.ObjectMeta, &c.Spec.JobTemplate.Spec.Template, "spec.jobTemplate.spec.template")
	a.job = true
	schedule := &control.Schedule{}
	a.workload().Schedule = schedule
	var err error
	if schedule.Cron, err = plainCron(take(&c.Spec.Schedule)); err != nil {
		a.on.refuse("spec.schedule", "%v", err)
	}
	if zone := take(&c.Spec.TimeZone); zone != nil && *zone != "UTC" && *zone != "Etc/UTC" {
		a.on.refuse("spec.timeZone", "a4s goes by UTC; write the time in it")
	}
	switch policy := take(&c.Spec.ConcurrencyPolicy); policy {
	case batchv1.ForbidConcurrent:
		schedule.Concurrency = control.ConcurrencyForbid
	case batchv1.ReplaceConcurrent:
		schedule.Concurrency = control.ConcurrencyReplace
	default:
		schedule.Concurrency = control.ConcurrencyForbid
		a.on.change("spec.concurrencyPolicy", "two runs never go side by side; a run that is due while one is going is left out")
	}
	if suspend := take(&c.Spec.Suspend); suspend != nil && *suspend {
		a.on.refuse("spec.suspend", "a goal is carried out as soon as it is there; leave this one out until it may run")
	}
	if take(&c.Spec.StartingDeadlineSeconds) != nil {
		a.on.change("spec.startingDeadlineSeconds", "a run that was missed is made up for, however late")
	}
	take(&c.Spec.SuccessfulJobsHistoryLimit)
	take(&c.Spec.FailedJobsHistoryLimit)
	i.metadata(&c.Spec.JobTemplate.ObjectMeta)
	i.jobSpec(a, "spec.jobTemplate.spec", &c.Spec.JobTemplate.Spec)
	take(&c.Status)
	take(&c.TypeMeta)
	a.leftovers = func() { leftovers(c, "", a.on) }
}

// job is one that runs as soon as it is there, and then never again.
func (i *importer) job(object *Object, j *batchv1.Job) {
	made := string(j.UID)
	a := i.newApp(object, &j.ObjectMeta, &j.Spec.Template, "spec.template")
	a.job = true
	if i.options.Cluster != nil {
		// One that was deleted and made again is another job, and runs as well.
		a.workload().Revision = made
	}
	a.workload().Schedule = &control.Schedule{Once: true}
	// The API server fills these in to find the pods of the job.
	if manual := take(&j.Spec.ManualSelector); manual == nil || !*manual {
		take(&j.Spec.Selector)
	}
	i.jobSpec(a, "spec", &j.Spec)
	take(&j.Status)
	take(&j.TypeMeta)
	a.leftovers = func() { leftovers(j, "", a.on) }
}

// jobSpec converts what a Job and the ones of a CronJob have in common.
func (i *importer) jobSpec(a *app, path string, job *batchv1.JobSpec) {
	schedule := a.workload().Schedule
	schedule.Retries = 6
	if limit := take(&job.BackoffLimit); limit != nil {
		schedule.Retries = int(*limit)
	}
	schedule.Deadline = control.Duration(defaultJobDeadline)
	if limit := take(&job.ActiveDeadlineSeconds); limit != nil {
		schedule.Deadline = control.Duration(time.Duration(*limit) * time.Second)
	} else {
		a.on.change(path+".activeDeadlineSeconds", "every run has a deadline, and without one here it is %s", defaultJobDeadline)
	}
	if side := take(&job.Parallelism); side != nil && *side != 1 {
		a.on.refuse(path+".parallelism", "one container does the work of a run")
	}
	if needed := take(&job.Completions); needed != nil && *needed != 1 {
		a.on.refuse(path+".completions", "one container does the work of a run")
	}
	if mode := take(&job.CompletionMode); mode != nil && *mode != batchv1.NonIndexedCompletion {
		a.on.refuse(path+".completionMode", "one container does the work of a run")
	}
	if suspend := take(&job.Suspend); suspend != nil && *suspend {
		a.on.refuse(path+".suspend", "a goal is carried out as soon as it is there")
	}
	take(&job.TTLSecondsAfterFinished)
	if replace := take(&job.PodReplacementPolicy); replace != nil && *replace != batchv1.TerminatingOrFailed {
		a.on.change(path+".podReplacementPolicy", "another attempt is made once the last one has failed")
	}
}

// unused looks at what is left that no app has taken part of.
func (i *importer) unused() {
	for _, object := range i.objects {
		if i.used[object] {
			continue
		}
		on := i.report.on(object.String())
		switch object.typed.(type) {
		case *corev1.ConfigMap, *corev1.Secret, *corev1.PersistentVolumeClaim:
			on.change("", "no app here uses it, so it is left out")
		case *corev1.Service, *networkingv1.NetworkPolicy, *networkingv1.Ingress:
			if i.options.Cluster != nil {
				// It can come first, and the app after it.
				on.change("", "it leads to no app here")
				break
			}
			on.refuse("", "it leads to no app here; convert it together with the one it is for")
		}
	}
}
