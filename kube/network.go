package kube

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/arcbjorn/a4s/control"
)

// placement converts where the copies of an app may run.
func (i *importer) placement(a *app) {
	where := func(field string) string { return a.path + "." + field }
	goal := &a.goal
	require := func(path, name, value string) {
		switch name {
		case osLabel:
			if value != "linux" {
				a.on.refuse(path, "a4s runs Linux containers")
			}
			return
		case hostnameLabel:
			goal.Constraints.AllowedNodes = narrow(goal.Constraints.AllowedNodes, []string{value})
			return
		}
		if goal.Constraints.RequiredLabels == nil {
			goal.Constraints.RequiredLabels = make(map[string]string)
		}
		if other, twice := goal.Constraints.RequiredLabels[name]; twice && other != value {
			a.on.refuse(path, "no node has both %s=%s and %s=%s", name, other, name, value)
		}
		goal.Constraints.RequiredLabels[name] = value
		a.on.change(path, "a node of a4s has the labels that the inventory gives it; see that one has %s=%s", name, value)
	}
	selector := take(&a.pod.NodeSelector)
	for _, name := range sortedKeys(selector) {
		require(where("nodeSelector"), name, selector[name])
	}
	for index, spread := range take(&a.pod.TopologySpreadConstraints) {
		path := fmt.Sprintf("%s[%d]", where("topologySpreadConstraints"), index)
		if spread.WhenUnsatisfiable == corev1.ScheduleAnyway || a.workload().Replicas == 1 {
			a.on.change(path, "copies are placed where there is room, and spread only by placement.max_per_domain")
			continue
		}
		a.on.refuse(path, "a4s has a highest number of copies in one place and no difference between places; "+
			"write a required podAntiAffinity, or placement.max_per_domain in the goal")
	}
	affinity := take(&a.pod.Affinity)
	if affinity == nil {
		return
	}
	if nodes := affinity.NodeAffinity; nodes != nil {
		path := where("affinity.nodeAffinity")
		if len(nodes.PreferredDuringSchedulingIgnoredDuringExecution) > 0 {
			a.on.change(path+".preferredDuringSchedulingIgnoredDuringExecution", "a node is required or it is not; a preference is left out")
		}
		if required := nodes.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
			path += ".requiredDuringSchedulingIgnoredDuringExecution"
			if len(required.NodeSelectorTerms) != 1 {
				a.on.refuse(path, "a goal has one set of conditions, and all of them count")
			} else {
				term := required.NodeSelectorTerms[0]
				for _, field := range term.MatchFields {
					if field.Key == "metadata.name" && field.Operator == corev1.NodeSelectorOpIn {
						goal.Constraints.AllowedNodes = narrow(goal.Constraints.AllowedNodes, field.Values)
						continue
					}
					a.on.refuse(path, "a4s chooses a node by its name or by its labels")
				}
				for _, condition := range term.MatchExpressions {
					switch {
					case condition.Operator == corev1.NodeSelectorOpIn && condition.Key == hostnameLabel:
						goal.Constraints.AllowedNodes = narrow(goal.Constraints.AllowedNodes, condition.Values)
					case condition.Operator == corev1.NodeSelectorOpIn && len(condition.Values) == 1:
						require(path, condition.Key, condition.Values[0])
					default:
						a.on.refuse(path, "a goal can name nodes, or a label with its value; %s %s is neither", condition.Key, condition.Operator)
					}
				}
			}
		}
	}
	if affinity.PodAffinity != nil {
		a.on.refuse(where("affinity.podAffinity"), "a4s does not place an app by where another one is; name the node")
	}
	if apart := affinity.PodAntiAffinity; apart != nil {
		path := where("affinity.podAntiAffinity")
		if len(apart.PreferredDuringSchedulingIgnoredDuringExecution) > 0 {
			a.on.change(path+".preferredDuringSchedulingIgnoredDuringExecution", "copies are kept apart or they are not; a preference is left out")
		}
		for _, term := range apart.RequiredDuringSchedulingIgnoredDuringExecution {
			own, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
			if err != nil || !own.Matches(a.labels) || term.TopologyKey != hostnameLabel || len(term.Namespaces) > 0 || term.NamespaceSelector != nil {
				a.on.refuse(path, "a4s keeps the copies of one app on different nodes, and does not place it by where another one is")
				continue
			}
			if a.workload().Placement == nil {
				a.workload().Placement = &control.Placement{MaxPerDomain: 1}
			}
		}
	}
}

// narrow keeps the nodes that two conditions both allow. No list allows all of them.
func narrow(allowed, also []string) []string {
	if allowed == nil {
		return slices.Clone(also)
	}
	return slices.DeleteFunc(slices.Clone(allowed), func(node string) bool { return !slices.Contains(also, node) })
}

// service finds the app behind a Service, and which of its ports it leads to.
func (i *importer) service(object *Object, service *corev1.Service) {
	on := i.report.on(object.String())
	spec := &service.Spec
	switch kind := take(&spec.Type); kind {
	case corev1.ServiceTypeClusterIP, "":
	case corev1.ServiceTypeLoadBalancer, corev1.ServiceTypeNodePort:
		if i.options.Cluster != nil {
			on.change("spec.type", "nobody gets in from outside by this; a route leads to an app, so add an Ingress")
		} else {
			on.refuse("spec.type", "a route leads to an app from outside; make this one ClusterIP and add an Ingress")
		}
		// These only say how it does that.
		take(&spec.ExternalTrafficPolicy)
		take(&spec.AllocateLoadBalancerNodePorts)
		take(&spec.HealthCheckNodePort)
		take(&spec.LoadBalancerClass)
		//lint:ignore SA1019 old manifests still have it
		take(&spec.LoadBalancerIP)
		take(&spec.LoadBalancerSourceRanges)
	default:
		on.refuse("spec.type", "a name for something else belongs into DNS")
	}
	selector := labels.Set(take(&spec.Selector))
	if len(selector) == 0 {
		on.refuse("spec.selector", "without one it leads to addresses that somebody writes by hand")
		return
	}
	var found []*app
	bare := false
	for _, a := range i.apps {
		if a.namespace() != object.Namespace || a.job && !a.bare || !selector.AsSelector().Matches(a.labels) {
			continue
		}
		if a.bare {
			i.uses(a, object)
			a.known(on, object, spec.Ports)
			bare = true
			continue
		}
		found = append(found, a)
	}
	if len(found) == 0 {
		return
	}
	if bare {
		on.refuse("spec.selector", "it leads to %s and to pods that were created directly; a name of a4s is that of one or the other", found[0].object)
		return
	}
	if len(found) > 1 {
		on.refuse("spec.selector", "it leads to %s and to %s; a name of a4s is that of one app", found[0].object, found[1].object)
	}
	a := found[0]
	i.uses(a, object)

	ports := take(&spec.Ports)
	if i.options.Cluster != nil {
		a.alias(on, object, ports)
	}
	for index, port := range ports {
		path := fmt.Sprintf("spec.ports[%d]", index)
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP && i.options.Cluster != nil {
			continue
		}
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			on.refuse(path+".protocol", "a4s leads TCP to an app, and not %s", port.Protocol)
			continue
		}
		target, known := a.targetPort(port)
		if !known {
			on.refuse(path+".targetPort", "no container of %s has a port %q", a.object, port.TargetPort.String())
			continue
		}
		switch {
		case a.primary == 0:
			a.primary = target
			if i.options.Cluster != nil {
				break
			}
			on.change(path, "it is called %s:%d in a4s, and not %s:%d", control.ServiceName(a.goal.Workload.Name), target, object.Name, port.Port)
		case a.primary != target:
			on.change(path, "an app has one port that is reached by its name from every node, which is %d; port %d is only reached on the same node", a.primary, target)
		}
	}
	take(&spec.ClusterIPs)
	if address := take(&spec.ClusterIP); address != "" && address != corev1.ClusterIPNone && service.Labels[managedByLabel] != managedBy {
		on.change("spec.clusterIP", "an app has no address that stays; whoever uses %s has to use the name", address)
	}
	take(&spec.IPFamilies)
	take(&spec.IPFamilyPolicy)
	take(&spec.InternalTrafficPolicy)
	take(&spec.TrafficDistribution)
	take(&spec.PublishNotReadyAddresses)
	if affinity := take(&spec.SessionAffinity); affinity != "" && affinity != corev1.ServiceAffinityNone {
		on.change("spec.sessionAffinity", "requests of one client can reach any copy")
	}
	take(&spec.SessionAffinityConfig)
	i.metadata(&service.ObjectMeta)
	take(&service.Status)
	take(&service.TypeMeta)
	leftovers(service, "", on)
}

// targetPort is the port of the container that a port of a Service leads to.
func (a *app) targetPort(port corev1.ServicePort) (int32, bool) {
	if port.TargetPort == (intstr.IntOrString{}) || port.TargetPort.Type == intstr.Int && port.TargetPort.IntVal == 0 {
		return port.Port, true
	}
	if port.TargetPort.Type == intstr.Int {
		return port.TargetPort.IntVal, true
	}
	return a.namedPort(port.TargetPort.StrVal)
}

// namedPort looks into the pod as it was given, since a Service is read before that.
func (a *app) namedPort(name string) (int32, bool) {
	for _, container := range a.pod.Containers {
		for _, port := range container.Ports {
			if port.Name == name {
				return port.ContainerPort, true
			}
		}
	}
	for _, port := range a.ports {
		if port.Name == name {
			return port.ContainerPort, true
		}
	}
	return 0, false
}

// behind returns the app that a Service leads to.
func (i *importer) behind(service *Object) *app {
	for _, a := range i.apps {
		if a.object != service && slices.Contains(a.sources, service) {
			return a
		}
	}
	return nil
}

// policy puts the NetworkPolicies together that count for an app. In Kubernetes they add up:
// what one of them allows is allowed, and a direction that none of them mentions is open.
func (i *importer) policy(a *app) {
	var ingress, egress []*Object
	policy := &control.NetworkPolicy{}
	for _, object := range i.all("NetworkPolicy") {
		if object.Namespace != a.namespace() {
			continue
		}
		spec := object.typed.(*networkingv1.NetworkPolicy).DeepCopy()
		on := i.report.on(object.String())
		chosen, err := metav1.LabelSelectorAsSelector(&spec.Spec.PodSelector)
		if err != nil {
			on.refuse("spec.podSelector", "%v", err)
			continue
		}
		if !chosen.Matches(a.labels) {
			continue
		}
		i.uses(a, object)
		take(&spec.Spec.PodSelector)
		kinds := take(&spec.Spec.PolicyTypes)
		in, out := take(&spec.Spec.Ingress), take(&spec.Spec.Egress)
		if len(kinds) == 0 {
			// As the API server fills it in.
			kinds = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			if len(out) > 0 {
				kinds = append(kinds, networkingv1.PolicyTypeEgress)
			}
		}
		i.metadata(&spec.ObjectMeta)
		take(&spec.TypeMeta)
		leftovers(spec, "", on)
		if slices.Contains(kinds, networkingv1.PolicyTypeIngress) {
			ingress = append(ingress, object)
			for index, rule := range in {
				policy.Ingress = append(policy.Ingress, i.ingressRule(a, object, fmt.Sprintf("spec.ingress[%d]", index), rule)...)
			}
		}
		if slices.Contains(kinds, networkingv1.PolicyTypeEgress) {
			egress = append(egress, object)
			for index, rule := range out {
				policy.Egress = append(policy.Egress, i.egressRule(a, object, fmt.Sprintf("spec.egress[%d]", index), rule)...)
			}
		}
	}
	switch {
	case i.options.Cluster != nil && i.options.Cluster.Network != "":
		i.openPolicy(a, policy, len(ingress) > 0, len(egress) > 0)
	case len(ingress) == 0 && len(egress) == 0:
		return
	case len(egress) == 0:
		a.on.refuse("", "%s says who may connect to it and nothing says where it may connect to; a policy of a4s closes both, "+
			"and cannot leave the way out open for everything. Add a NetworkPolicy with policyTypes Egress", ingress[0])
	case len(ingress) == 0 && a.hasPort():
		policy.Ingress = []control.IngressRule{{FromCIDR: anywhere}}
	}
	policy.Ingress, policy.Egress = once(policy.Ingress), once(policy.Egress)
	a.workload().Policy = policy
}

const anywhere = "0.0.0.0/0"

func (a *app) hasPort() bool { _, found := firstPort(*a.workload()); return found }

func once[T comparable](rules []T) []T {
	var kept []T
	for _, rule := range rules {
		if !slices.Contains(kept, rule) {
			kept = append(kept, rule)
		}
	}
	return kept
}

// policyPorts turns the ports of a rule into numbers, as target has them. No number means every
// port. It reports false if there is nothing left to open.
func (i *importer) policyPorts(target *app, on subject, path string, ports []networkingv1.NetworkPolicyPort, out bool) ([]int, bool) {
	if len(ports) == 0 {
		return []int{0}, true
	}
	var numbers []int
	names := 0
	for index, port := range ports {
		where := fmt.Sprintf("%s.ports[%d]", path, index)
		if port.EndPort != nil {
			on.refuse(where+".endPort", "a rule of a4s opens one port, or all of them")
			continue
		}
		protocol := corev1.ProtocolTCP
		if port.Protocol != nil {
			protocol = *port.Protocol
		}
		if out && port.Port != nil && port.Port.Type == intstr.Int && port.Port.IntVal == 53 {
			// The name servers of the node are always open.
			names++
			continue
		}
		if protocol != corev1.ProtocolTCP {
			on.refuse(where+".protocol", "a rule of a4s is about TCP, and not %s", protocol)
			continue
		}
		switch {
		case port.Port == nil:
			numbers = append(numbers, 0)
		case port.Port.Type == intstr.Int:
			numbers = append(numbers, int(port.Port.IntVal))
		default:
			if target == nil {
				on.refuse(where+".port", "a name of a port is known for the apps here, and not for an address")
				continue
			}
			number := int32(0)
			for _, each := range target.ports {
				if each.Name == port.Port.StrVal {
					number = each.ContainerPort
				}
			}
			if number != 0 {
				numbers = append(numbers, int(number))
			}
		}
	}
	return numbers, len(numbers) > 0
}

func onlyDNS(ports []networkingv1.NetworkPolicyPort) bool {
	return len(ports) > 0 && !slices.ContainsFunc(ports, func(port networkingv1.NetworkPolicyPort) bool {
		return port.Port == nil || port.EndPort != nil || port.Port.Type != intstr.Int || port.Port.IntVal != 53
	})
}

// peers finds the apps that a rule means. The app itself is left out: it always reaches itself.
func (i *importer) peers(a *app, on subject, path string, peer networkingv1.NetworkPolicyPeer) []*app {
	pods, err := metav1.LabelSelectorAsSelector(peer.PodSelector)
	if err != nil {
		on.refuse(path+".podSelector", "%v", err)
		return nil
	}
	if peer.PodSelector == nil {
		pods = labels.Everything()
	}
	spaces, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector)
	if err != nil {
		on.refuse(path+".namespaceSelector", "%v", err)
		return nil
	}
	var found []*app
	any := false
	for _, other := range i.apps {
		inside := other.namespace() == a.namespace()
		if peer.NamespaceSelector != nil {
			inside = spaces.Matches(i.namespaces[other.namespace()])
		}
		if inside && pods.Matches(other.labels) {
			any = true
			if other != a {
				found = append(found, other)
			}
		}
	}
	if !any {
		on.change(path, "it means no app that is converted here, so it opens nothing (the gateway of the node and the name servers are always let through)")
	}
	return found
}

func (i *importer) ingressRule(a *app, object *Object, path string, rule networkingv1.NetworkPolicyIngressRule) []control.IngressRule {
	on := i.report.on(object.String())
	ports, open := i.policyPorts(a, on, path, rule.Ports, false)
	if !open || !a.hasPort() {
		return nil
	}
	if slices.Contains(ports, 0) {
		// No port means the one of the workload, so several have to be named.
		if ports = []int{0}; len(a.ports) > 1 {
			ports = nil
			for _, port := range a.ports {
				ports = append(ports, int(port.ContainerPort))
			}
		}
	}
	var rules []control.IngressRule
	open_ := func(rule control.IngressRule) {
		for _, port := range ports {
			if first, _ := firstPort(*a.workload()); port == first {
				port = 0
			}
			rule.Port = port
			rules = append(rules, rule)
		}
	}
	if len(rule.From) == 0 {
		open_(control.IngressRule{FromCIDR: anywhere})
	}
	for index, peer := range rule.From {
		where := fmt.Sprintf("%s.from[%d]", path, index)
		if peer.IPBlock == nil {
			for _, other := range i.peers(a, on, where, peer) {
				open_(control.IngressRule{FromWorkload: other.goal.Workload.Name})
			}
			continue
		}
		prefix, fine := i.block(on, where+".ipBlock", peer)
		if !fine {
			continue
		}
		if len(peer.IPBlock.Except) > 0 {
			on.refuse(where+".ipBlock.except", "a rule of a4s has no exceptions; name the ranges that are let in")
			continue
		}
		open_(control.IngressRule{FromCIDR: prefix.String()})
	}
	return rules
}

func (i *importer) egressRule(a *app, object *Object, path string, rule networkingv1.NetworkPolicyEgressRule) []control.EgressRule {
	on := i.report.on(object.String())
	if onlyDNS(rule.Ports) {
		return nil
	}
	var rules []control.EgressRule
	outside := func(where string, prefix netip.Prefix, except []string) {
		ports, open := i.policyPorts(nil, on, path, rule.Ports, true)
		if !open {
			return
		}
		left := i.leftOut(on, where, prefix, except)
		if prefix.String() == anywhere && i.apiOpen(ports, except) {
			a.apiOpen = true
		}
		for _, port := range ports {
			if port == 0 && (left || !private(prefix)) {
				on.refuse(where, "a rule for addresses outside of private networks has to name its ports")
				continue
			}
			rules = append(rules, control.EgressRule{ToCIDR: prefix.String(), Port: port})
		}
	}
	if len(rule.To) == 0 {
		outside(path, netip.MustParsePrefix(anywhere), nil)
	}
	for index, peer := range rule.To {
		where := fmt.Sprintf("%s.to[%d]", path, index)
		if peer.IPBlock != nil {
			if prefix, fine := i.block(on, where+".ipBlock", peer); fine {
				outside(where+".ipBlock", prefix, peer.IPBlock.Except)
			}
			continue
		}
		for _, other := range i.peers(a, on, where, peer) {
			ports, open := i.policyPorts(other, on, path, rule.Ports, true)
			if !open {
				continue
			}
			for _, port := range ports {
				rules = append(rules, control.EgressRule{ToWorkload: other.goal.Workload.Name, Port: port})
				for _, outside := range other.outside(port) {
					rules = append(rules, control.EgressRule{ToWorkload: other.goal.Workload.Name, Port: outside})
				}
			}
		}
	}
	return rules
}

// private reports whether a rule for a range may leave out its port.
func private(prefix netip.Prefix) bool {
	return control.IsPrivateRange(prefix) && !tailnet.Overlaps(prefix) && !linkLocal.Overlaps(prefix)
}

var (
	tailnet   = netip.MustParsePrefix("100.64.0.0/10")
	linkLocal = netip.MustParsePrefix("169.254.0.0/16")
)

func (i *importer) block(on subject, path string, peer networkingv1.NetworkPolicyPeer) (netip.Prefix, bool) {
	block := peer.IPBlock
	if peer.PodSelector != nil || peer.NamespaceSelector != nil {
		on.refuse(path, "addresses and pods cannot be meant by one entry")
	}
	prefix, err := netip.ParsePrefix(block.CIDR)
	if err != nil {
		on.refuse(path+".cidr", "%q is no range of addresses", block.CIDR)
		return prefix, false
	}
	if !prefix.Addr().Is4() {
		on.change(path+".cidr", "an app of a4s has an IPv4 address and no other, so the range is left out")
		return prefix, false
	}
	return prefix.Masked(), true
}

// leftOut compares the exceptions of a range with what a4s leaves out of a wide one by itself:
// private networks, the tailnet, and link-local addresses. It reports whether there are any.
func (i *importer) leftOut(on subject, path string, prefix netip.Prefix, except []string) bool {
	inner := control.InnerWithin(prefix)
	excepted := make([]netip.Prefix, 0, len(except))
	for _, text := range except {
		each, err := netip.ParsePrefix(text)
		if err != nil {
			on.refuse(path+".except", "%q is no range of addresses", text)
			continue
		}
		each = each.Masked()
		excepted = append(excepted, each)
		if !slices.ContainsFunc(inner, func(text string) bool {
			covers := netip.MustParsePrefix(text)
			return covers.Bits() <= each.Bits() && covers.Contains(each.Addr())
		}) {
			on.refuse(path+".except", "a rule of a4s has no exceptions but private networks, and %s is none; name the ranges that are allowed", each)
		}
	}
	var closed []string
	for _, text := range inner {
		range_ := netip.MustParsePrefix(text)
		if !slices.ContainsFunc(excepted, func(each netip.Prefix) bool { return each.Bits() <= range_.Bits() && each.Contains(range_.Addr()) }) {
			closed = append(closed, text)
		}
	}
	if len(closed) > 0 {
		on.change(path, "%s means the internet in a4s and not %s; name a range inside if the app needs one", prefix, strings.Join(closed, ", "))
	}
	return len(inner) > 0
}

// entrance is one way that an Ingress leads to an app.
type entrance struct {
	host, path string
	tls        bool
	object     *Object
	where      string
}

// harmless are the prefixes of annotations on an Ingress that say nothing about how requests are
// answered.
var harmless = []string{"argocd.argoproj.io/", "kubectl.kubernetes.io/", "meta.helm.sh/", "kustomize.config.k8s.io/", "a4s.io/", "kubernetes.io/description"}

// routes converts every Ingress. A goal has one route: one set of names, with one path.
func (i *importer) routes() {
	ways := make(map[*app][]entrance)
	for _, object := range i.all("Ingress") {
		ingress := object.typed.(*networkingv1.Ingress).DeepCopy()
		on := i.report.on(object.String())
		annotations := i.metadata(&ingress.ObjectMeta)
		for _, name := range sortedKeys(annotations) {
			if !slices.ContainsFunc(harmless, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
				on.change("metadata.annotations["+name+"]", "it is for an ingress controller, and the gateway of a4s does not know it")
			}
		}
		take(&ingress.Spec.IngressClassName)
		var secured []string
		for index, tls := range take(&ingress.Spec.TLS) {
			secured = append(secured, tls.Hosts...)
			if tls.SecretName != "" {
				on.change(fmt.Sprintf("spec.tls[%d].secretName", index), "the gateway gets its certificates itself")
			}
		}
		for index, rule := range take(&ingress.Spec.Rules) {
			path := fmt.Sprintf("spec.rules[%d]", index)
			if rule.Host == "" {
				on.refuse(path+".host", "a route names its host")
				continue
			}
			if rule.HTTP == nil {
				on.refuse(path+".http", "it leads nowhere")
				continue
			}
			for number, each := range rule.HTTP.Paths {
				i.entrance(object, on, fmt.Sprintf("%s.http.paths[%d]", path, number), rule.Host, slices.Contains(secured, rule.Host), each, ways)
			}
		}
		take(&ingress.Status)
		take(&ingress.TypeMeta)
		leftovers(ingress, "", on)
	}
	for _, a := range i.apps {
		if len(ways[a]) > 0 {
			i.route(a, ways[a])
		}
	}
}

func (i *importer) entrance(object *Object, on subject, path, host string, tls bool, each networkingv1.HTTPIngressPath, ways map[*app][]entrance) {
	service := each.Backend.Service
	if service == nil || each.Backend.Resource != nil {
		on.refuse(path+".backend", "a route leads to an app, by its Service")
		return
	}
	target := i.find("Service", object.Namespace, service.Name)
	if target == nil {
		on.refuse(path+".backend.service", "Service %s is not among the objects", service.Name)
		return
	}
	a := i.behind(target)
	if a == nil {
		on.refuse(path+".backend.service", "Service %s leads to no app here", service.Name)
		return
	}
	i.uses(a, object)
	found := false
	for _, port := range target.typed.(*corev1.Service).Spec.Ports {
		if service.Port.Name != "" && port.Name != service.Port.Name || service.Port.Name == "" && port.Port != service.Port.Number {
			continue
		}
		found = true
		if number, known := a.targetPort(port); known && number != a.primary {
			on.refuse(path+".backend.service.port", "a route leads to the port of its app, which is %d and not %d", a.primary, number)
		}
	}
	if !found || service.Port.Name != "" && service.Port.Number != 0 {
		on.refuse(path+".backend.service.port", "Service %s has no such port", service.Name)
	}
	begins := strings.TrimSuffix(each.Path, "/")
	switch kind := each.PathType; {
	case kind != nil && *kind == networkingv1.PathTypePrefix:
	case kind != nil && *kind == networkingv1.PathTypeImplementationSpecific && begins == "":
	default:
		on.refuse(path+".pathType", "a route begins at a path and has everything below it, which is Prefix")
	}
	ways[a] = append(ways[a], entrance{host: host, path: begins, tls: tls, object: object, where: path})
}

func (i *importer) route(a *app, ways []entrance) {
	first := ways[0]
	paths := make(map[string][]string)
	var hosts []string
	for _, way := range ways {
		if !slices.Contains(hosts, way.host) {
			hosts = append(hosts, way.host)
		}
		paths[way.host] = append(paths[way.host], way.path)
		if way.tls != first.tls {
			i.report.on(way.object.String()).refuse("spec.tls", "a route is served with a certificate under all of its names or under none")
		}
	}
	begins := func(host string) []string {
		all := paths[host]
		if slices.Contains(all, "") {
			return []string{""}
		}
		slices.Sort(all)
		return slices.Compact(all)
	}
	for _, host := range hosts {
		if !slices.Equal(begins(host), begins(hosts[0])) || len(begins(host)) != 1 {
			i.report.on(first.object.String()).refuse("spec.rules", "a goal has one route, which begins at one path under all of its names; write a goal for each path")
			break
		}
	}
	// A name that stands for many comes last: the first one is what the route is called.
	slices.SortStableFunc(hosts, func(a, b string) int { return strings.Count(a, "*") - strings.Count(b, "*") })
	route := &control.RouteSpec{Host: hosts[0], Aliases: hosts[1:], Path: begins(hosts[0])[0], Port: 80, Exposure: "public", Node: i.options.RouteNode}
	if goal, there := i.options.known[a.object.scope()]; there && route.Node == "" && goal.Route != nil {
		route.Node = goal.Route.Node
	}
	if len(route.Aliases) == 0 {
		route.Aliases = nil
	}
	if first.tls {
		route.Port = 443
	}
	if route.Path != "" && route.Node == "" {
		a.on.refuse("", "a route that begins at a path names the node that has the rest of the host (--route-node NAME)")
	}
	a.goal.Route = route
}
