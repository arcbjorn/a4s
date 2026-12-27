package kube

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/arcbjorn/a4s/control"
)

const maxTermination = 110

// podSpec converts what the pods of an app are made of.
func (i *importer) podSpec(a *app) {
	pod, w := a.pod, a.workload()
	at := func(field string) string { return a.path + "." + field }

	switch policy := take(&pod.RestartPolicy); {
	case a.job && (policy == corev1.RestartPolicyNever || policy == corev1.RestartPolicyOnFailure):
	case !a.job && (policy == "" || policy == corev1.RestartPolicyAlways):
	case a.job:
		a.on.refuse(at("restartPolicy"), "a job is over when its container ends, so it is Never or OnFailure")
	default:
		a.on.refuse(at("restartPolicy"), "a service is started again whenever it ends")
	}
	if grace := take(&pod.TerminationGracePeriodSeconds); grace != nil {
		// The usual time is the same on both sides, and the API server writes it out.
		if *grace != control.DefaultTerminationSeconds {
			w.TerminationSeconds = int(*grace)
		}
		switch {
		case *grace > maxTermination:
			w.TerminationSeconds = maxTermination
			a.on.change(at("terminationGracePeriodSeconds"), "a container gets at most %d seconds to end, and not %d", maxTermination, *grace)
		case *grace < 1:
			w.TerminationSeconds = 1
			a.on.change(at("terminationGracePeriodSeconds"), "a container gets at least a second to end")
		}
	}
	i.placement(a)
	if policy := take(&pod.DNSPolicy); policy == corev1.DNSNone {
		a.on.refuse(at("dnsPolicy"), "containers ask the name server of their node")
	}
	if config := take(&pod.DNSConfig); config != nil {
		if len(config.Nameservers) > 0 {
			a.on.refuse(at("dnsConfig.nameservers"), "containers ask the name server of their node")
		}
		if len(config.Searches) > 0 {
			if w.DNS == nil {
				w.DNS = &control.DNSConfig{}
			}
			w.DNS.Search = append(w.DNS.Search, config.Searches...)
		}
		if len(config.Options) > 0 {
			a.on.change(at("dnsConfig.options"), "names are looked up as they are, so the options are not needed")
		}
	}
	account := take(&pod.ServiceAccountName)
	//lint:ignore SA1019 old manifests still have it
	if old := take(&pod.DeprecatedServiceAccount); account == "" {
		account = old
	}
	a.runsAs(i, at("serviceAccountName"), account, take(&pod.AutomountServiceAccountToken))
	if len(take(&pod.ImagePullSecrets)) > 0 {
		a.on.change(at("imagePullSecrets"), "the login for a registry belongs to the node (--registry-logins)")
	}
	if take(&pod.PriorityClassName) != "" || take(&pod.Priority) != nil {
		a.on.change(at("priorityClassName"), "no app has to make room for another")
	}
	take(&pod.PreemptionPolicy)
	take(&pod.EnableServiceLinks)
	take(&pod.SchedulerName)
	take(&pod.Tolerations)
	take(&pod.Hostname)
	take(&pod.Subdomain)
	if shared := take(&pod.ShareProcessNamespace); shared != nil && *shared {
		a.on.refuse(at("shareProcessNamespace"), "%s", why["shareProcessNamespace"])
	}
	if system := take(&pod.OS); system != nil && system.Name != corev1.Linux {
		a.on.refuse(at("os"), "a4s runs Linux containers")
	}
	if own := take(&pod.HostUsers); own != nil && !*own {
		a.on.change(at("hostUsers"), "user namespaces are a setting of the node (--user-namespace)")
	}

	security := take(&pod.SecurityContext)
	if security == nil {
		security = &corev1.PodSecurityContext{}
	}
	defaults := podSecurity{
		user: take(&security.RunAsUser), group: take(&security.RunAsGroup), nonRoot: take(&security.RunAsNonRoot),
		groups: take(&security.SupplementalGroups), volumes: take(&security.FSGroup),
	}
	take(&security.FSGroupChangePolicy)
	if policy := take(&security.SupplementalGroupsPolicy); policy != nil && *policy != corev1.SupplementalGroupsPolicyMerge {
		a.on.change(at("securityContext.supplementalGroupsPolicy"), "a process has the groups that are named, and none from the image; that is what Strict asks for")
	}
	a.profiles(at("securityContext"), take(&security.SeccompProfile), take(&security.AppArmorProfile))
	leftovers(security, at("securityContext"), a.on)

	volumes := i.podVolumes(a, take(&pod.Volumes), defaults)
	convert := func(list string, index int, container corev1.Container) control.WorkloadContainer {
		return i.container(a, fmt.Sprintf("%s[%d]", at(list), index), &container, defaults, volumes, list == "initContainers")
	}
	var sidecars []corev1.Container
	for index, container := range take(&pod.InitContainers) {
		if policy := take(&container.RestartPolicy); policy != nil {
			if i.options.Cluster != nil && *policy == corev1.ContainerRestartPolicyAlways {
				a.on.change(fmt.Sprintf("%s[%d]", at("initContainers"), index), "a sidecar starts together with the others, and not before them")
				sidecars = append(sidecars, container)
				continue
			}
			a.on.refuse(fmt.Sprintf("%s[%d].restartPolicy", at("initContainers"), index),
				"a sidecar is a container like the others in a4s; put it among them")
		}
		w.Init = append(w.Init, control.InitStep{
			WorkloadContainer: convert("initContainers", index, container),
			Run:               control.RunPerAllocation, Rerun: control.RerunAllowed, MaxAttempts: 10,
		})
		a.on.change(at("initContainers"), "a step is tried 10 times and has 10 minutes each time; Kubernetes tries for ever")
	}
	containers := append(take(&pod.Containers), sidecars...)
	for index, container := range containers {
		w.Containers = append(w.Containers, convert("containers", index, container))
	}
	i.lead(a, containers)
	for index := range w.Containers {
		if index > 0 && w.Containers[index].Ready != nil {
			a.on.change(at("containers"), "only %q is asked whether it serves, and nobody asks %q",
				w.Containers[0].Name, w.Containers[index].Name)
			w.Containers[index].Ready = nil
		}
	}
	if !a.job && w.Health == nil && a.hasPort() {
		// Nobody asks this one in Kubernetes. a4s asks whether its port can be reached, and
		// restarts what cannot be. That is left out, because it was not wanted before.
		w.Health = &control.Health{Restart: control.RestartNever}
	}
	i.access(a)
	volumes.declare(w)
	w.Stateful = len(w.Volumes) > 0
	if a.goal.Objective == "" {
		a.goal.Objective = "Keep " + a.object.Name + " running."
		if a.job {
			a.goal.Objective = "Run " + a.object.Name + " on its schedule."
		}
	}
}

// lead puts the container and the port first that a Service leads to. In a4s the first port
// of the first container is the one of the workload.
func (i *importer) lead(a *app, containers []corev1.Container) {
	w := a.workload()
	if a.primary == 0 || len(w.Containers) == 0 {
		return
	}
	for index := range w.Containers {
		at := slices.IndexFunc(w.Containers[index].Ports, func(port control.ContainerPort) bool { return port.Port == int(a.primary) })
		if at < 0 {
			continue
		}
		container := w.Containers[index]
		port := container.Ports[at]
		container.Ports = slices.Insert(slices.Delete(slices.Clone(container.Ports), at, at+1), 0, port)
		w.Containers = slices.Insert(slices.Delete(slices.Clone(w.Containers), index, index+1), 0, container)
		return
	}
	// Ports are a remark in Kubernetes. In a4s the gateway goes by them.
	w.Containers[0].Ports = slices.Insert(w.Containers[0].Ports, 0, control.ContainerPort{Port: int(a.primary)})
}

type podSecurity struct {
	user, group, volumes *int64
	nonRoot              *bool
	groups               []int64
}

// profiles looks at the confinement of a process, which the node decides.
func (a *app) profiles(path string, seccomp *corev1.SeccompProfile, apparmor *corev1.AppArmorProfile) {
	if seccomp != nil {
		switch seccomp.Type {
		case corev1.SeccompProfileTypeRuntimeDefault:
			a.on.change(path+".seccompProfile", "seccomp is a setting of the node (--seccomp); see that it is on")
		case corev1.SeccompProfileTypeUnconfined:
			a.on.change(path+".seccompProfile", "seccomp is a setting of the node (--seccomp), and counts for every container there")
		default:
			a.on.refuse(path+".seccompProfile", "a4s has the default profile and no other")
		}
	}
	if apparmor != nil {
		switch apparmor.Type {
		case corev1.AppArmorProfileTypeRuntimeDefault, corev1.AppArmorProfileTypeUnconfined:
			a.on.change(path+".appArmorProfile", "AppArmor is a setting of the node (--apparmor)")
		default:
			a.on.refuse(path+".appArmorProfile", "AppArmor is a setting of the node (--apparmor)")
		}
	}
}

func (i *importer) container(a *app, path string, c *corev1.Container, defaults podSecurity, volumes *podVolumes, step bool) control.WorkloadContainer {
	at := func(field string) string { return path + "." + field }
	made := control.WorkloadContainer{Name: take(&c.Name)}
	image := take(&c.Image)
	running := i.ask(a, made.Name, image)
	facts := i.asked(a, at("image"), image, running, saysAll(image, c.SecurityContext, defaults))
	made.Image = a.image(at("image"), image, running, facts)
	take(&c.ImagePullPolicy)
	take(&c.TerminationMessagePath)
	take(&c.TerminationMessagePolicy)
	if made.WorkDir = take(&c.WorkingDir); made.WorkDir != "" {
		made.WorkDir = cleanPath(made.WorkDir)
	}
	if i.options.Cluster != nil {
		i.filled(a, at("resources"), &c.Resources)
	}
	env := i.environment(a, path, take(&c.EnvFrom), take(&c.Env), c.Resources)
	made.Env = env.list()
	made.Command = env.expandAll(a, at("command"), take(&c.Command))
	made.Args = env.expandAll(a, at("args"), take(&c.Args))
	if i.options.Cluster != nil {
		i.hideInline(a, made.Name, made.Env)
	}
	made.GPU = a.gpus(at("resources"), c.Resources)
	made.Requests, made.Limits = a.resources(at("resources"), take(&c.Resources))

	for index, port := range take(&c.Ports) {
		where := fmt.Sprintf("%s[%d]", at("ports"), index)
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			// Naming a port opens nothing in Kubernetes either.
			a.on.change(where+".protocol", "a4s leads TCP to an app, and not %s", port.Protocol)
			continue
		}
		if step {
			a.on.refuse(where, "a step is over before anybody could connect")
			continue
		}
		a.ports = append(a.ports, port)
		made.Ports = append(made.Ports, control.ContainerPort{Name: port.Name, Port: int(port.ContainerPort)})
		port.Name, port.ContainerPort, port.Protocol = "", 0, ""
		leftovers(&port, where, a.on)
	}

	i.security(a, at("securityContext"), take(&c.SecurityContext), defaults, running, facts, &made)
	made.Mounts = volumes.mounts(a, path, take(&c.VolumeMounts), &made)
	if take(&c.TTY) || take(&c.Stdin) {
		take(&c.StdinOnce)
		a.on.change(at("tty"), "nobody gets into a running container, so it has no terminal and reads nothing")
	}
	ready, live, start := take(&c.ReadinessProbe), take(&c.LivenessProbe), take(&c.StartupProbe)
	if i.options.Cluster != nil {
		ready, live, start = softened(a.on, at("readinessProbe"), ready), softened(a.on, at("livenessProbe"), live), softened(a.on, at("startupProbe"), start)
	}
	if step && (ready != nil || live != nil || start != nil) {
		a.on.refuse(path, "a step has no probes: it is over before anybody could ask")
	} else {
		a.probes(path, ready, live, start, &made)
	}

	if hooks := take(&c.Lifecycle); hooks != nil {
		if signal := take(&hooks.StopSignal); signal != nil {
			made.StopSignal = strings.TrimPrefix(string(*signal), "SIG")
		}
		if before := take(&hooks.PreStop); before != nil {
			if onlySleeps(before) {
				a.on.change(at("lifecycle.preStop"), "a copy gets no more requests before it is stopped, so there is nothing to wait for")
			} else if i.options.Cluster != nil {
				a.on.change(at("lifecycle.preStop"), "a4s runs nothing before it stops a container; it sends the stop signal and waits")
			} else {
				a.on.refuse(at("lifecycle.preStop"), "a4s runs no commands in a container; it sends the stop signal and waits")
			}
		}
		if take(&hooks.PostStart) != nil {
			a.on.refuse(at("lifecycle.postStart"), "a4s runs no commands in a container; an init step runs before it")
		}
		leftovers(hooks, at("lifecycle"), a.on)
	}
	leftovers(c, path, a.on)
	return made
}

// onlySleeps recognizes the usual way to wait until nobody sends requests any more.
func onlySleeps(hook *corev1.LifecycleHandler) bool {
	if hook.Sleep != nil {
		return true
	}
	if hook.Exec == nil {
		return false
	}
	command := strings.Join(hook.Exec.Command, " ")
	return sleepCommand.MatchString(command)
}

var sleepCommand = regexp.MustCompile(`^((/usr)?/bin/)?((ba|da|a)?sh -c )?((/usr)?/bin/)?sleep [0-9.]+s?;?$`)

// image returns the full name of an image, the way every client of a registry reads a
// short one. A tag next to the digest decides nothing and is kept for whoever reads it.
func (a *app) image(path, image string, running *seen, facts ImageFacts) string {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		a.on.refuse(path, "%q is no image: %v", image, err)
		return image
	}
	if _, pinned := named.(reference.Digested); !pinned {
		if exact, err := reference.ParseNormalizedNamed(named.String() + "@" + running.digest()); err == nil {
			a.believe(running)
			a.on.change(path, "it names no digest, so it is the one that runs now")
			return exact.String()
		}
		if exact, err := reference.ParseNormalizedNamed(reference.TagNameOnly(named).String() + "@" + facts.Digest); err == nil {
			a.on.change(path, "it names no digest, so it is the one that the registry has for it now")
			return exact.String()
		}
		a.on.refuse(path, "it needs the digest of its image, because a tag can be another one tomorrow; give the running pods as well "+
			"(kubectl get pods -o yaml), or: kustomize edit set image %s@sha256:...", reference.FamiliarName(named))
	}
	return named.String()
}

// saysAll reports whether a manifest leaves nothing about its image open: which one it is, and
// who it runs as. A registry is not asked then, which can also be one that needs a login.
func saysAll(image string, own *corev1.SecurityContext, defaults podSecurity) bool {
	user, group := defaults.user, defaults.group
	if own != nil && own.RunAsUser != nil {
		user = own.RunAsUser
	}
	if own != nil && own.RunAsGroup != nil {
		group = own.RunAsGroup
	}
	return strings.Contains(image, "@sha256:") && user != nil && group != nil
}

// asked finds out about an image what the manifest does not say, where somebody can be asked.
func (i *importer) asked(a *app, path, image string, running *seen, complete bool) ImageFacts {
	if i.options.Cluster == nil || i.options.Cluster.Image == nil || running != nil || complete {
		return ImageFacts{}
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ImageFacts{} // refused where the name is read
	}
	// A registry does not know the short names: busybox is docker.io/library/busybox:latest.
	facts, err := i.facts(reference.TagNameOnly(named).String())
	if err != nil {
		a.waiting = a.waiting || errors.Is(err, ErrWaiting)
		a.on.refuse(path, "%v", err)
		return ImageFacts{}
	}
	return facts
}

func portValue(port int32) *intstr.IntOrString {
	value := intstr.FromInt32(port)
	return &value
}

const mebibyte = 1 << 20

func millis(quantity resource.Quantity) int { return int(quantity.MilliValue()) }

// megabytes rounds up, so that nothing gets less than it asked for.
func megabytes(quantity resource.Quantity) int {
	return int((quantity.Value() + mebibyte - 1) / mebibyte)
}

// gpuSuffix is how the plugins of the vendors call what they hand out. a4s calls it the same.
const gpuSuffix = "/gpu"

// gpus takes GPUs out of the resources, such as nvidia.com/gpu: 1. The API server has seen to it
// that a request says the same as the limit.
func (a *app) gpus(path string, r corev1.ResourceRequirements) *control.GPURequest {
	var asked *control.GPURequest
	for _, list := range []corev1.ResourceList{r.Limits, r.Requests} {
		for _, name := range slices.Sorted(maps.Keys(list)) {
			if !strings.HasSuffix(string(name), gpuSuffix) {
				continue
			}
			quantity := list[name]
			delete(list, name)
			switch count := int(quantity.Value()); {
			case count < 1:
			case asked == nil:
				asked = &control.GPURequest{Count: count, Kind: string(name)}
			case asked.Kind != string(name) || asked.Count != count:
				a.on.refuse(path+".limits", "a container gets GPUs of one kind, and as many as it requests")
			}
		}
	}
	return asked
}

func (a *app) resources(path string, r corev1.ResourceRequirements) (requests, limits control.Resources) {
	read := func(list corev1.ResourceList, name corev1.ResourceName) (resource.Quantity, bool) {
		quantity, named := list[name]
		delete(list, name)
		return quantity, named
	}
	requestCPU, hasRequestCPU := read(r.Requests, corev1.ResourceCPU)
	requestMemory, hasRequestMemory := read(r.Requests, corev1.ResourceMemory)
	limitCPU, hasLimitCPU := read(r.Limits, corev1.ResourceCPU)
	limitMemory, hasLimitMemory := read(r.Limits, corev1.ResourceMemory)
	for _, list := range []corev1.ResourceList{r.Requests, r.Limits} {
		if _, disk := list[corev1.ResourceEphemeralStorage]; disk {
			a.on.change(path, "nobody counts what a container writes to the disk")
			delete(list, corev1.ResourceEphemeralStorage)
		}
	}
	leftovers(&r, path, a.on)

	// A limit alone is a request as well. The API server fills that in.
	if !hasRequestCPU && hasLimitCPU {
		requestCPU, hasRequestCPU = limitCPU, true
	}
	if !hasRequestMemory && hasLimitMemory {
		requestMemory, hasRequestMemory = limitMemory, true
	}
	if !hasRequestCPU || !hasRequestMemory {
		a.on.refuse(path+".requests", "cpu and memory are required: a4s only starts what fits on a node")
	}
	requests = control.Resources{CPUMillis: millis(requestCPU), MemoryMB: megabytes(requestMemory)}
	limits = control.Resources{CPUMillis: millis(limitCPU), MemoryMB: megabytes(limitMemory)}
	if !hasLimitMemory {
		a.on.refuse(path+".limits.memory", "it is required: every container has a limit, and a guess that is too low would kill it")
		limits.MemoryMB = requests.MemoryMB
	}
	if !hasLimitCPU {
		limits.CPUMillis = max(defaultCPULimit, requests.CPUMillis)
		a.on.change(path+".limits.cpu", "every container has a limit, and without one here it is %d millicores, or the request if that is more", defaultCPULimit)
	}
	return requests, limits
}

func (i *importer) security(a *app, path string, s *corev1.SecurityContext, defaults podSecurity, running *seen, facts ImageFacts, made *control.WorkloadContainer) {
	if s == nil {
		s = &corev1.SecurityContext{}
	}
	user, group, nonRoot := defaults.user, defaults.group, defaults.nonRoot
	if own := take(&s.RunAsUser); own != nil {
		user = own
	}
	if own := take(&s.RunAsGroup); own != nil {
		group = own
	}
	if own := take(&s.RunAsNonRoot); own != nil {
		nonRoot = own
	}
	var others []int64
	if (user == nil || group == nil) && running != nil && running.user != nil && (user == nil || *user == running.user.UID) {
		user, group, others = &running.user.UID, &running.user.GID, running.user.SupplementalGroups
		a.believe(running)
		a.on.change(path, "it does not say who the process runs as, so it is who it runs as now, %d:%d", *user, *group)
	}
	if facts.Digest != "" && (user == nil || group == nil) {
		// The group is that of the user in the image, or 0 for one that is only a number.
		if user == nil {
			user = &facts.UID
			if group == nil {
				group = &facts.GID
			}
			a.on.change(path, "it does not say who the process runs as, so it is who the image says, %d:%d", *user, *group)
		} else {
			none := int64(0)
			if *user == facts.UID {
				none = facts.GID
			}
			group = &none
		}
	}
	switch {
	case user == nil:
		a.on.refuse(path+".runAsUser", "a user is required, because the image may say root and nobody sees that before it runs; "+
			"name it, or give the running pods as well (kubectl get pods -o yaml)")
	case group == nil:
		a.on.refuse(path+".runAsGroup", "a group is required: without one it is that of the user in /etc/passwd of the image, or 0, and that cannot be seen from here; "+
			"name it, or give the running pods as well (kubectl get pods -o yaml)")
	}
	if user != nil || group != nil {
		made.User = &control.ContainerUser{UID: small(user), GID: small(group)}
		for _, id := range defaults.groups {
			made.User.Groups = appendID(made.User.Groups, id, group)
		}
		if defaults.volumes != nil {
			made.User.Groups = appendID(made.User.Groups, *defaults.volumes, group)
		}
		for _, id := range others {
			made.User.Groups = appendID(made.User.Groups, id, group)
		}
	}
	root := user != nil && *user == 0
	if root && nonRoot != nil && *nonRoot {
		a.on.refuse(path+".runAsNonRoot", "it is to run as user 0 and not as root, and Kubernetes would not start it")
	}
	if root {
		a.on.change(path+".runAsUser", "user 0 needs a grant in the workload policy (root)")
	}
	if writes := take(&s.AllowPrivilegeEscalation); writes != nil && *writes {
		a.on.change(path+".allowPrivilegeEscalation", "no process gets more rights than it began with, so setuid programs do not work")
	}
	readOnly := take(&s.ReadOnlyRootFilesystem)
	made.WritableRoot = readOnly == nil || !*readOnly
	capabilities := take(&s.Capabilities)
	if capabilities == nil {
		capabilities = &corev1.Capabilities{}
	}
	for _, name := range capabilities.Add {
		made.AddCapabilities = append(made.AddCapabilities, strings.TrimPrefix(string(name), "CAP_"))
	}
	if i.options.Cluster != nil && root && !slices.Contains(capabilities.Drop, "ALL") {
		for _, name := range usualCapabilities {
			if !slices.Contains(capabilities.Drop, corev1.Capability(name)) && !slices.Contains(made.AddCapabilities, name) {
				made.AddCapabilities = append(made.AddCapabilities, name)
			}
		}
		slices.Sort(made.AddCapabilities)
		a.on.change(path+".capabilities", "root has %s in Kubernetes, and each needs a grant in the workload policy", strings.Join(usualCapabilities, ", "))
	}
	if len(capabilities.Add) > 0 {
		a.on.change(path+".capabilities.add", "each capability needs a grant in the workload policy")
	}
	if i.options.Cluster == nil && root && !slices.Contains(capabilities.Drop, "ALL") {
		a.on.change(path+".capabilities", "root has no capabilities in a4s but those that are added; Kubernetes gives it a set such as CHOWN and SETUID")
	}
	if mount := take(&s.ProcMount); mount != nil && *mount != corev1.DefaultProcMount {
		a.on.refuse(path+".procMount", "/proc is masked in every container")
	}
	a.profiles(path, take(&s.SeccompProfile), take(&s.AppArmorProfile))
	if privileged := take(&s.Privileged); privileged != nil && *privileged {
		a.on.refuse(path+".privileged", "%s", why["privileged"])
	}
	leftovers(s, path, a.on)
}

func small(id *int64) *int {
	if id == nil {
		return nil
	}
	value := int(*id)
	return &value
}

func appendID(ids []int, id int64, not *int64) []int {
	if not != nil && *not == id || slices.Contains(ids, int(id)) {
		return ids
	}
	return append(ids, int(id))
}

// probes turns the three questions that Kubernetes asks into the one of a4s, whether a copy
// serves, and into what is done about one that does not.
//
// Kubernetes restarts a container only for its liveness probe. Without one it is left alone
// for as long as it runs, so the same is asked for here.
func (a *app) probes(path string, ready, live, start *corev1.Probe, made *control.WorkloadContainer) {
	if ready == nil && live == nil && start == nil {
		return
	}
	for _, each := range []struct {
		field string
		probe *corev1.Probe
	}{{"readinessProbe", ready}, {"livenessProbe", live}, {"startupProbe", start}} {
		if each.probe != nil {
			each.probe = each.probe.DeepCopy()
			if a.job {
				a.on.change(path+"."+each.field, "a job is judged by how it ends")
			}
			a.checkProbe(path+"."+each.field, each.probe)
		}
	}
	if a.job {
		return
	}
	asked := ready
	switch {
	case asked != nil:
		if live != nil && !sameQuestion(ready, live) {
			a.on.change(path+".livenessProbe", "a4s asks one question, the one of the readiness probe, and restarts a copy that does not answer it")
		}
	case live != nil:
		asked = live
	default:
		asked = start
	}
	if live == nil && start != nil {
		a.on.change(path+".startupProbe", "a copy that does not get through its start is not restarted, because nothing asks for that later on (no livenessProbe)")
	}
	made.Ready = a.question(asked, made)
	health := &control.Health{}
	switch {
	case start != nil:
		health.Startup = patience(start)
	case live != nil:
		health.Startup = patience(live)
	}
	if live != nil {
		health.Unhealthy = control.Duration(time.Duration(period(live)*threshold(live)) * time.Second)
	} else {
		health.Restart = control.RestartNever
	}
	if a.workload().Health == nil {
		a.workload().Health = health
	}
}

// patience is how long a probe waits for the first answer.
func patience(probe *corev1.Probe) control.Duration {
	return control.Duration(time.Duration(int(probe.InitialDelaySeconds)+period(probe)*threshold(probe)) * time.Second)
}

// The defaults are those of the API server.
func period(probe *corev1.Probe) int {
	if probe.PeriodSeconds > 0 {
		return int(probe.PeriodSeconds)
	}
	return 10
}

func threshold(probe *corev1.Probe) int {
	if probe.FailureThreshold > 0 {
		return int(probe.FailureThreshold)
	}
	return 3
}

func sameQuestion(a, b *corev1.Probe) bool {
	switch {
	case a.HTTPGet != nil && b.HTTPGet != nil:
		return a.HTTPGet.Path == b.HTTPGet.Path && a.HTTPGet.Port == b.HTTPGet.Port
	case a.TCPSocket != nil && b.TCPSocket != nil:
		return a.TCPSocket.Port == b.TCPSocket.Port
	case a.Exec != nil && b.Exec != nil:
		return slices.Equal(a.Exec.Command, b.Exec.Command)
	}
	return false
}

// checkProbe refuses what a4s cannot ask. The probe is a copy.
func (a *app) checkProbe(path string, probe *corev1.Probe) {
	take(&probe.InitialDelaySeconds)
	take(&probe.PeriodSeconds)
	take(&probe.TimeoutSeconds)
	take(&probe.FailureThreshold)
	take(&probe.SuccessThreshold)
	if a.cluster && take(&probe.TerminationGracePeriodSeconds) != nil {
		a.on.change(path+".terminationGracePeriodSeconds", "a container has the time that its workload has")
	}
	switch {
	case probe.HTTPGet != nil:
		get := take(&probe.HTTPGet)
		take(&get.Path)
		take(&get.Port)
		if scheme := take(&get.Scheme); scheme != "" && scheme != corev1.URISchemeHTTP && scheme != corev1.URISchemeHTTPS {
			a.on.refuse(path+".httpGet.scheme", "%q is neither HTTP nor HTTPS", scheme)
		}
		if protocol := take(&get.Protocol); protocol != nil && *protocol != corev1.HTTPProtocolHTTP1 {
			a.on.refuse(path+".httpGet.protocol", "a4s asks by HTTP/1.1, and not %s", *protocol)
		}
		if take(&get.Host) != "" {
			a.on.refuse(path+".httpGet.host", "a4s asks the copy itself")
		}
		for index := range get.HTTPHeaders {
			take(&get.HTTPHeaders[index].Name)
			take(&get.HTTPHeaders[index].Value)
		}
		leftovers(get, path+".httpGet", a.on)
	case probe.TCPSocket != nil:
		if socket := take(&probe.TCPSocket); socket.Host != "" {
			a.on.refuse(path+".tcpSocket.host", "a4s asks the copy itself")
		}
	case probe.Exec != nil:
		if command := take(&probe.Exec); len(command.Command) == 0 {
			a.on.refuse(path+".exec.command", "it names no command")
		}
	default:
		a.on.refuse(path, "it asks nothing that a4s could ask")
	}
	leftovers(probe, path, a.on)
}

// question converts what is asked. A port that the container does not list is added to it.
func (a *app) question(probe *corev1.Probe, made *control.WorkloadContainer) *control.ProbeSpec {
	asked := &control.ProbeSpec{TimeoutSeconds: 1, Failures: threshold(probe), Successes: int(probe.SuccessThreshold)}
	if probe.TimeoutSeconds > 0 {
		asked.TimeoutSeconds = int(probe.TimeoutSeconds)
	}
	if asked.Successes == 1 {
		asked.Successes = 0
	}
	var port intstr.IntOrString
	switch {
	case probe.HTTPGet != nil:
		asked.Kind, asked.Path, port = control.ProbeHTTP, probe.HTTPGet.Path, probe.HTTPGet.Port
		if probe.HTTPGet.Scheme == corev1.URISchemeHTTPS {
			asked.Kind = control.ProbeHTTPS
		}
		if asked.Path == "" {
			asked.Path = "/"
		}
		for _, header := range probe.HTTPGet.HTTPHeaders {
			asked.Headers = append(asked.Headers, control.ProbeHeader{Name: header.Name, Value: header.Value})
		}
	case probe.TCPSocket != nil:
		asked.Kind, port = control.ProbeTCP, probe.TCPSocket.Port
	case probe.Exec != nil:
		asked.Kind, asked.Command = control.ProbeExec, slices.Clone(probe.Exec.Command)
		return asked
	default:
		return nil
	}
	if port.Type == intstr.String {
		asked.Port = port.StrVal
		return asked
	}
	number := int(port.IntVal)
	at := slices.IndexFunc(made.Ports, func(each control.ContainerPort) bool { return each.Port == number })
	if at < 0 {
		made.Ports = append(made.Ports, control.ContainerPort{Port: number})
		a.ports = append(a.ports, corev1.ContainerPort{ContainerPort: port.IntVal})
		at = len(made.Ports) - 1
	}
	if made.Ports[at].Name == "" {
		made.Ports[at].Name = portName(number)
	}
	asked.Port = made.Ports[at].Name
	return asked
}

// portName is for a port that has none and needs one.
func portName(port int) string { return fmt.Sprintf("port-%d", port) }

func cleanPath(name string) string {
	if name == "" {
		return name
	}
	return path.Clean(name)
}
