package kube

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
)

func smallGoal() control.Goal {
	return control.Goal{
		APIVersion: control.APIVersion, ID: "web", Objective: "Serve the shop.",
		Workload: control.WorkloadSpec{
			Name: "web", Image: "example.com/web@sha256:" + zeros, Replicas: 1, Port: 8080,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, LaunchSpec: control.LaunchSpec{User: "1000:1000"},
		},
	}
}

func objectsOf(t testing.TB, options Options, goals ...control.Goal) (map[string]metav1.Object, []Finding) {
	t.Helper()
	objects, findings := ToObjects(goals, nil, options)
	fine(t, findings)
	found := make(map[string]metav1.Object)
	for _, object := range objects {
		found[object.Kind] = object.typed
	}
	return found, findings
}

// The pod security level "restricted" is the strictest that Kubernetes knows, and what a goal
// asks for fits into it as long as it does not ask for more.
func TestPodsAreRestricted(t *testing.T) {
	found, _ := objectsOf(t, Options{}, smallGoal())
	deployment := found["Deployment"].(*appsv1.Deployment)
	pod := deployment.Spec.Template.Spec
	c := pod.Containers[0]
	switch s := c.SecurityContext; {
	case s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation,
		s.RunAsNonRoot == nil || !*s.RunAsNonRoot,
		!slices.Equal(s.Capabilities.Drop, []corev1.Capability{"ALL"}), len(s.Capabilities.Add) > 0,
		pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault:
		t.Errorf("the pod is not restricted: %+v", s)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the pod has a token, and an app of a4s has none")
	}
	if c.StartupProbe == nil || c.LivenessProbe == nil || c.ReadinessProbe == nil || c.ReadinessProbe.TCPSocket == nil {
		t.Error("the pod is not asked what a4s asks")
	}
	for _, name := range []string{nameLabel, instanceLabel} {
		if deployment.Spec.Selector.MatchLabels[name] != "web" || deployment.Spec.Template.Labels[name] != "web" {
			t.Errorf("the label %s does not select the pods", name)
		}
	}
	if len(deployment.Spec.Selector.MatchLabels) != 2 {
		t.Error("the selector cannot be changed later, so it has to have what stays and no more")
	}
}

func TestDataIsKeptByAStatefulSet(t *testing.T) {
	goal := smallGoal()
	goal.Workload.Stateful = true
	goal.Workload.Volumes = []control.VolumeRef{{Name: "web-data", MountPath: "/data"}}
	found, findings := objectsOf(t, Options{StorageMB: 2048}, goal)
	set, is := found["StatefulSet"].(*appsv1.StatefulSet)
	if !is || *set.Spec.Replicas != 1 || set.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "web-data" {
		t.Errorf("data is kept by %+v", found)
	}
	if size := found["PersistentVolumeClaim"].(*corev1.PersistentVolumeClaim).Spec.Resources.Requests[corev1.ResourceStorage]; size.String() != "2Gi" {
		t.Errorf("the claim asks for %s", size.String())
	}
	if says(findings, Changed, "--storage") {
		t.Error("the size was given and is asked for again")
	}
}

func TestStrategy(t *testing.T) {
	for name, test := range map[string]struct {
		change      func(*control.WorkloadSpec)
		kind        appsv1.DeploymentStrategyType
		surge, down int
	}{
		"one copy":           {func(*control.WorkloadSpec) {}, "RollingUpdate", 1, 0},
		"one after another":  {func(w *control.WorkloadSpec) { w.Replicas = 3 }, "RollingUpdate", 0, 1},
		"never two versions": {func(w *control.WorkloadSpec) { w.Replace = control.ReplaceStopFirst }, "Recreate", 0, 0},
	} {
		goal := smallGoal()
		test.change(&goal.Workload)
		found, _ := objectsOf(t, Options{}, goal)
		strategy := found["Deployment"].(*appsv1.Deployment).Spec.Strategy
		if strategy.Type != test.kind {
			t.Errorf("%s: %s", name, strategy.Type)
		}
		if r := strategy.RollingUpdate; r != nil && (r.MaxSurge.IntValue() != test.surge || r.MaxUnavailable.IntValue() != test.down) {
			t.Errorf("%s: %s and %s", name, r.MaxSurge, r.MaxUnavailable)
		}
	}
}

// A new version of a secret or a config makes new pods. Kubernetes does not do that by itself.
func TestPodsFollowTheirFiles(t *testing.T) {
	template := func(version, content string) map[string]string {
		goal := smallGoal()
		goal.Workload.Files = []control.ConfigFile{{Path: "/etc/web.conf", Content: content}}
		goal.Workload.Secrets = []control.SecretRef{{Name: "login", Version: version, Env: []string{"USER"}}}
		found, _ := objectsOf(t, Options{}, goal)
		return found["Deployment"].(*appsv1.Deployment).Spec.Template.Annotations
	}
	first := template(sealed, "a")
	if same(first, template(sealed, "b")) || same(first, template(strings.Replace(sealed, "1", "2", 1), "a")) || !same(first, template(sealed, "a")) {
		t.Error("the pods do not change with their config and their secrets, or without")
	}
}

func TestLiteralsStayLiteral(t *testing.T) {
	goal := smallGoal()
	goal.Workload.Command = []string{"sh", "-c", "echo $$ $(HOME) $HOME"}
	goal.Workload.Env = []control.EnvVar{{Name: "HOME", Value: "$(PWD)"}}
	found, _ := objectsOf(t, Options{}, goal)
	c := found["Deployment"].(*appsv1.Deployment).Spec.Template.Spec.Containers[0]
	if c.Command[2] != "echo $$$ $$(HOME) $HOME" || c.Env[0].Value != "$$(PWD)" {
		t.Errorf("kubelet would change %q and %q", c.Command[2], c.Env[0].Value)
	}
}

func TestPolicyOfAGoal(t *testing.T) {
	db := smallGoal()
	db.ID, db.Workload.Name = "db", "db"
	db.Kubernetes = &control.KubernetesForm{Namespace: "data"}
	goal := smallGoal()
	goal.Kubernetes = &control.KubernetesForm{Namespace: "shop"}
	goal.Route = &control.RouteSpec{Host: "shop.example.com", Port: 443, Exposure: "public"}
	goal.Workload.Policy = &control.NetworkPolicy{
		Ingress: []control.IngressRule{{FromWorkload: "db"}},
		Egress:  []control.EgressRule{{ToWorkload: "db", Port: 5432}, {ToCIDR: "0.0.0.0/0", Port: 443}, {ToCIDR: "10.0.0.7/8"}},
	}
	objects, findings := ToObjects([]control.Goal{goal, db}, nil, Options{IngressNamespace: "ingress"})
	fine(t, findings)
	at := slices.IndexFunc(objects, func(o *Object) bool { return o.Kind == "NetworkPolicy" })
	spec := objects[at].typed.(*networkingv1.NetworkPolicy).Spec
	if len(spec.PolicyTypes) != 2 || len(spec.Ingress) != 2 || len(spec.Egress) != 4 {
		t.Fatalf("the policy is %+v", spec)
	}
	if peer := spec.Ingress[0].From[0]; peer.NamespaceSelector.MatchLabels[namespaceNameLabel] != "data" || peer.PodSelector.MatchLabels[instanceLabel] != "db" || spec.Ingress[0].Ports[0].Port.IntValue() != 8080 {
		t.Errorf("db is let in by %+v", spec.Ingress[0])
	}
	if peer := spec.Ingress[1].From[0]; peer.NamespaceSelector.MatchLabels[namespaceNameLabel] != "ingress" {
		t.Errorf("the ingress controller is let in by %+v", peer)
	}
	if block := spec.Egress[2].To[0].IPBlock; len(block.Except) != 5 || !slices.Contains(block.Except, "169.254.0.0/16") {
		t.Errorf("the internet has private networks in it: %+v", block)
	}
	if block := spec.Egress[3].To[0].IPBlock; block.CIDR != "10.0.0.0/8" || len(block.Except) != 0 || spec.Egress[3].Ports != nil {
		t.Errorf("the private range is %+v", spec.Egress[3])
	}
}

// Whatever keeps somebody out in a4s must not get lost on the way.
func TestNothingIsOpened(t *testing.T) {
	route := func(change func(*control.RouteSpec)) control.Goal {
		goal := smallGoal()
		goal.Route = &control.RouteSpec{Host: "shop.example.com", Port: 443, Exposure: "public"}
		change(goal.Route)
		return goal
	}
	locked := route(func(r *control.RouteSpec) {
		r.Login = &control.RouteLogin{User: "admin", Secret: "door", Version: sealed, Key: "password"}
	})
	for name, goal := range map[string]control.Goal{
		"route.login": locked,
		"route.block": route(func(r *control.RouteSpec) { r.Block = []control.RouteRule{{Path: "/admin*"}} }),
	} {
		if _, findings := ToObjects([]control.Goal{goal}, nil, Options{}); !says(findings, Refused, name) {
			t.Errorf("%s was dropped", name)
		}
	}
	found, findings := objectsOf(t, Options{WithoutRoute: true}, locked)
	if found["Ingress"] != nil || !says(findings, Changed, "keep out whom the route keeps out") {
		t.Error("the route is not left out, or nobody hears of it")
	}
	inside := route(func(r *control.RouteSpec) { r.Exposure = "tailnet" })
	found, findings = objectsOf(t, Options{}, inside)
	if found["Ingress"] != nil || !says(findings, Changed, "only for the tailnet") {
		t.Error("a route for the tailnet became an Ingress")
	}
}

func TestWhatNoObjectCanSay(t *testing.T) {
	agent, after, digit := smallGoal(), smallGoal(), smallGoal()
	agent.Workload.Port = 0
	agent.Workload.Runtime = &control.AgentRuntime{
		Name: "a4s.agent/v1", Provider: "p", Model: "m-1",
		Budget: control.Budget{Tokens: 1, CostMillis: 1, WallSeconds: 1, ToolCalls: 1}, Tools: []control.ToolGrant{{Name: "read", Scope: "repo"}},
	}
	after.Workload.Port, after.Workload.Schedule = 0, &control.Schedule{After: "copy"}
	digit.ID, digit.Workload.Name = "3d", "3d"
	for want, goal := range map[string]control.Goal{
		"workload.runtime": agent, "workload.schedule.after": after, "cannot be the name of a Service": digit,
	} {
		if _, findings := ToObjects([]control.Goal{goal}, nil, Options{}); !says(findings, Refused, want) {
			t.Errorf("nothing refuses %s: %s", want, Summary(findings))
		}
	}
	followed := smallGoal()
	followed.Update = &control.ImageUpdate{Tag: "latest"}
	followed.Canary = &control.Canary{Steps: []int{10, 100}}
	followed.Route = &control.RouteSpec{Host: "shop.example.com", Port: 80, Exposure: "public"}
	followed.Workload.Replicas = 3
	_, findings := objectsOf(t, Options{}, followed)
	for _, want := range []string{"update", "canary"} {
		if !says(findings, Changed, "goal web: "+want) {
			t.Errorf("nobody hears that %s does nothing", want)
		}
	}
}

func TestJobOfAGoal(t *testing.T) {
	goal := smallGoal()
	goal.Workload.Port = 0
	goal.Workload.Schedule = &control.Schedule{Cron: "0 3 * * *", Retries: 2}
	found, _ := objectsOf(t, Options{}, goal)
	job := found["CronJob"].(*batchv1.CronJob)
	if job.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent || *job.Spec.JobTemplate.Spec.BackoffLimit != 2 ||
		*job.Spec.JobTemplate.Spec.ActiveDeadlineSeconds != 3600 || *job.Spec.TimeZone != "Etc/UTC" ||
		job.Spec.JobTemplate.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("the job is %+v", job.Spec)
	}
}

const ownedYAML = `
# Somebody's own files, with things in them that a4s has no place for.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
  labels: {team: checkout}
  annotations: {example.com/contact: "#shop"}
spec:
  revisionHistoryLimit: 3
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web, tier: front}}
    spec:
      imagePullSecrets: [{name: registry}]
      priorityClassName: high
      securityContext: {runAsUser: 1000, runAsGroup: 1000}
      containers:
      - name: web
        image: example.com/web:1.0@sha256:` + zeros + `
        imagePullPolicy: Always
        ports: [{name: http, containerPort: 8080}]
        env: [{name: MODE, value: live}]
        envFrom: [{configMapRef: {name: settings}}, {secretRef: {name: login}}]
        volumeMounts: [{name: conf, mountPath: /etc/web}]
        readinessProbe: {httpGet: {path: /ready, port: http}, periodSeconds: 7}
        livenessProbe: {httpGet: {path: /ready, port: http}, periodSeconds: 7}
        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {memory: 128Mi}}
      volumes: [{name: conf, configMap: {name: files}}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: settings, namespace: shop}
data: {COLOR: red}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: files, namespace: shop, labels: {team: checkout}}
data: {web.conf: "old", more.conf: "same"}
---
apiVersion: v1
kind: Secret
metadata: {name: login, namespace: shop}
stringData: {USER: x}
---
apiVersion: v1
kind: Service
metadata: {name: front, namespace: shop}
spec: {selector: {app: web}, ports: [{port: 80, targetPort: http}]}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny, namespace: shop}
spec: {podSelector: {}, policyTypes: [Ingress, Egress]}
`

func owned(t *testing.T) ([]*Object, control.Goal) {
	t.Helper()
	objects := mustRead(t, ownedYAML)
	goals, findings := ToGoals(objects, nil, Options{Secrets: map[string]string{"login": sealed}})
	fine(t, findings)
	return objects, goals[0]
}

func withoutSecrets(objects []*Object) []*Object {
	return slices.DeleteFunc(slices.Clone(objects), func(o *Object) bool { return o.Kind == "Secret" })
}

// A goal that was made from objects changes those, and nothing else in them.
func TestChangeOfAGoalReachesItsObjects(t *testing.T) {
	objects, goal := owned(t)
	back, findings := ToObjects([]control.Goal{goal}, nil, Options{})
	fine(t, findings)
	sameObjects(t, withoutSecrets(objects), back)
	if len(findings) > 0 {
		t.Errorf("nothing was changed, and still there is something to say: %s", Summary(findings))
	}

	changed := goal.Clone()
	changed.Workload.Replicas = 4
	c := &changed.Workload.Containers[0]
	c.Image = "example.com/web:2.0@sha256:" + strings.Repeat("c", 64)
	c.Limits.MemoryMB = 256
	for i := range c.Env {
		if c.Env[i].Name == "COLOR" {
			c.Env[i].Value = "blue"
		}
	}
	for i := range changed.Workload.Configs {
		if changed.Workload.Configs[i].Content == "old" {
			changed.Workload.Configs[i].Content = "new"
		}
	}
	back, findings = ToObjects([]control.Goal{changed}, nil, Options{})
	fine(t, findings)
	want := edited(t, withoutSecrets(objects), func(object metav1.Object) {
		switch typed := object.(type) {
		case *appsv1.Deployment:
			four := int32(4)
			typed.Spec.Replicas = &four
			container := &typed.Spec.Template.Spec.Containers[0]
			container.Image = c.Image
			container.Resources.Limits[corev1.ResourceMemory] = mebibytes(256)
			// A single variable counts more than one from a ConfigMap, which others may use.
			container.Env = append([]corev1.EnvVar{{Name: "COLOR", Value: "blue"}}, container.Env...)
		case *corev1.ConfigMap:
			if typed.Name == "files" {
				typed.Data["web.conf"] = "new"
			}
		}
	})
	sameObjects(t, want, back)
}

// How an update goes is only changed if the goal says so, and not because there are more copies.
func TestStrategyOfSomebodyElse(t *testing.T) {
	goals, findings := goalsFrom(t, deploymentYAML("", ""), Options{})
	fine(t, findings)
	strategy := func(change func(*control.WorkloadSpec)) appsv1.DeploymentStrategy {
		goal := goals[0].Clone()
		change(&goal.Workload)
		back, findings := ToObjects([]control.Goal{goal}, nil, Options{})
		fine(t, findings)
		return back[0].typed.(*appsv1.Deployment).Spec.Strategy
	}
	if got := strategy(func(w *control.WorkloadSpec) { w.Replicas = 3 }); got.Type != "" || got.RollingUpdate != nil {
		t.Errorf("more copies have changed how they are updated: %+v", got)
	}
	if got := strategy(func(w *control.WorkloadSpec) { w.Replace = control.ReplaceStopFirst }); got.Type != appsv1.RecreateDeploymentStrategyType || got.RollingUpdate != nil {
		t.Errorf("two versions can run at once: %+v", got)
	}
}

func TestChangeThatFitsIntoNoObject(t *testing.T) {
	_, goal := owned(t)
	for want, change := range map[string]func(*control.Goal){
		"workload.policy": func(g *control.Goal) {
			g.Workload.Policy.Egress = []control.EgressRule{{ToCIDR: "0.0.0.0/0", Port: 443}}
		},
		"route": func(g *control.Goal) {
			g.Route = &control.RouteSpec{Host: "a.example.com", Port: 80, Exposure: "public"}
		},
		"workload.configs": func(g *control.Goal) {
			g.Workload.Configs = append(g.Workload.Configs, control.Config{Name: "extra", Content: "x"})
			g.Workload.Containers[0].Mounts = append(g.Workload.Containers[0].Mounts, control.ContainerMount{Config: "extra", Path: "/x"})
		},
		"env": func(g *control.Goal) {
			g.Workload.Containers[0].Env = slices.DeleteFunc(g.Workload.Containers[0].Env, func(e control.ContainerEnv) bool { return e.Name == "COLOR" })
		},
	} {
		changed := goal.Clone()
		change(&changed)
		if objects, findings := ToObjects([]control.Goal{changed}, nil, Options{}); !says(findings, Refused, want) || len(objects) > 0 {
			t.Errorf("%s was lost without a word: %s", want, Summary(findings))
		}
	}
}

func TestBothSidesHaveChangedTheObjects(t *testing.T) {
	objects, goal := owned(t)
	changed := goal.Clone()
	changed.Workload.Containers[0].Image = "example.com/web:2.0@sha256:" + strings.Repeat("c", 64)
	now := func(change func(*appsv1.Deployment)) []*Object {
		return edited(t, objects, func(object metav1.Object) {
			if deployment, is := object.(*appsv1.Deployment); is {
				change(deployment)
			}
		})
	}
	other := now(func(d *appsv1.Deployment) { d.Labels["team"] = "payments"; five := int32(5); d.Spec.Replicas = &five })
	merged, findings := ToObjects([]control.Goal{changed}, other, Options{})
	fine(t, findings)
	d := merged[slices.IndexFunc(merged, func(o *Object) bool { return o.Kind == "Deployment" })].typed.(*appsv1.Deployment)
	if d.Labels["team"] != "payments" || *d.Spec.Replicas != 5 || d.Spec.Template.Spec.Containers[0].Image != changed.Workload.Containers[0].Image {
		t.Errorf("one of the changes is gone: %+v", d)
	}
	clash := now(func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "example.com/web:3.0" })
	if _, findings = ToObjects([]control.Goal{changed}, clash, Options{}); !says(findings, Refused, "changed here and there") {
		t.Errorf("one image has replaced the other: %s", Summary(findings))
	}
}

// Objects that were made from a goal change that, and what no object can say stays in it.
func TestChangeOfAnObjectReachesItsGoal(t *testing.T) {
	goal := smallGoal()
	goal.Update = &control.ImageUpdate{Versions: "1"}
	goal.Route = &control.RouteSpec{Host: "shop.example.com", Port: 443, Exposure: "public", Expect: []control.RouteCheck{{Path: "/", Status: 200}}}
	goal.Workload.Files = []control.ConfigFile{{Path: "/etc/web.conf", Content: "old"}}
	goal.Workload.Policy = &control.NetworkPolicy{Egress: []control.EgressRule{{ToCIDR: "0.0.0.0/0", Port: 443}}}
	made, findings := ToObjects([]control.Goal{goal}, nil, Options{})
	fine(t, findings)
	objects := through(t, made)

	changed := edited(t, objects, func(object metav1.Object) {
		switch typed := object.(type) {
		case *appsv1.Deployment:
			three := int32(3)
			typed.Spec.Replicas = &three
			typed.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "live"}}
		case *corev1.ConfigMap:
			for key := range typed.Data {
				typed.Data[key] = "new"
			}
		case *networkingv1.NetworkPolicy:
			typed.Spec.Egress = typed.Spec.Egress[:1]
		}
	})
	want := goal.Clone()
	want.Workload.Replicas = 3
	want.Workload.Env = []control.EnvVar{{Name: "MODE", Value: "live"}}
	want.Workload.Files[0].Content = "new"
	want.Workload.Policy.Egress = nil
	got, findings := ToGoals(through(t, changed), nil, Options{})
	fine(t, findings)
	equalGoals(t, []control.Goal{want}, got)

	// Without the goal in it, it is an object like any other.
	plain, findings := ToGoals(through(t, changed), nil, Options{Plain: true})
	fine(t, findings)
	if !plain[0].Workload.Grouped() || plain[0].Update != nil || plain[0].Kubernetes != nil {
		t.Error("the goal in it was used all the same")
	}

	// The goal has changed as well in the meantime.
	mine := goal.Clone()
	mine.Objective, mine.Workload.Resources.MemoryMB = "Serve it well.", 512
	want.Objective, want.Workload.Resources.MemoryMB = mine.Objective, 512
	got, findings = ToGoals(through(t, changed), []control.Goal{mine}, Options{})
	fine(t, findings)
	equalGoals(t, []control.Goal{want}, got)
	mine.Workload.Replicas = 2
	if _, findings = ToGoals(through(t, changed), []control.Goal{mine}, Options{}); !says(findings, Refused, "workload.replicas") {
		t.Errorf("one number has replaced the other: %s", Summary(findings))
	}
}

func TestChangeThatFitsIntoNoGoal(t *testing.T) {
	goal := smallGoal()
	made, findings := ToObjects([]control.Goal{goal}, nil, Options{})
	fine(t, findings)
	objects := through(t, made)
	changed := edited(t, objects, func(object metav1.Object) {
		if d, is := object.(*appsv1.Deployment); is {
			d.Spec.Template.Spec.HostNetwork = true
		}
	})
	if _, findings = ToGoals(through(t, changed), nil, Options{}); !says(findings, Refused, "hostNetwork") {
		t.Error("the host's network was left out without a word")
	}
	gone := slices.DeleteFunc(slices.Clone(made), func(o *Object) bool { return o.Kind == "Service" })
	if _, findings = ToGoals(gone, nil, Options{}); !says(findings, Refused, "Service default/web was made together with it") {
		t.Errorf("an object is missing, and it could have been taken away or forgotten: %s", Summary(findings))
	}
}

// What was said once with an option counts for the next time, until it is said again.
func TestDecisionsAreRemembered(t *testing.T) {
	text := strings.NewReplacer("volumes: [", "volumes: [{name: tmp, emptyDir: {}}, ", "volumeMounts: [", "volumeMounts: [{name: tmp, mountPath: /tmp}, ").Replace(ownedYAML) + `---
{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web, namespace: shop}, spec: {rules: [{host: a.example.com, http: {paths: [{path: /api, pathType: Prefix, backend: {service: {name: front, port: {number: 80}}}}]}}]}}
`
	first, findings := ToGoals(mustRead(t, text), nil, Options{
		Secrets: map[string]string{"shop/login": sealed}, IDs: map[string]string{"shop/web": "store-front"}, ScratchMB: 7, RouteNode: "main",
	})
	fine(t, findings)
	if _, findings = ToGoals(mustRead(t, text), nil, Options{}); !Failed(findings) {
		t.Fatal("the options were not needed to begin with")
	}
	again, findings := ToGoals(mustRead(t, text), first, Options{})
	fine(t, findings)
	equalGoals(t, first, again)

	renewed := strings.Replace(sealed, "1", "2", 1)
	again, findings = ToGoals(mustRead(t, text), first, Options{Secrets: map[string]string{"login": renewed}})
	fine(t, findings)
	want := first[0].Clone()
	want.Workload.Secrets[0].Version = renewed
	equalGoals(t, []control.Goal{want}, again)

	back, findings := ToObjects(again, nil, Options{})
	fine(t, findings)
	sameObjects(t, withoutSecrets(mustRead(t, text)), back)

	// The same for a goal that its objects hold.
	goal := smallGoal()
	goal.Workload.Secrets = []control.SecretRef{{Name: "login", Version: sealed, Env: []string{"USER"}}}
	made, findings := ToObjects([]control.Goal{goal}, nil, Options{})
	fine(t, findings)
	got, findings := ToGoals(through(t, made), nil, Options{Secrets: map[string]string{"login": renewed}})
	fine(t, findings)
	goal.Workload.Secrets[0].Version = renewed
	equalGoals(t, []control.Goal{goal}, got)
}

func TestAnotherGoalOfTheSameName(t *testing.T) {
	_, goal := owned(t)
	stranger := smallGoal()
	stranger.ID, stranger.Workload.Name = goal.ID, goal.ID
	_, findings := ToGoals(mustRead(t, ownedYAML), []control.Goal{stranger}, Options{Secrets: map[string]string{"login": sealed}})
	if !says(findings, Refused, "another goal of this name") {
		t.Errorf("a goal that somebody wrote would be lost: %s", Summary(findings))
	}
	// One that was made from these objects and has changed since keeps its change.
	mine := goal.Clone()
	mine.Workload.TerminationSeconds = 60
	got, findings := ToGoals(mustRead(t, strings.Replace(ownedYAML, "replicas: 2", "replicas: 3", 1)), []control.Goal{mine}, Options{Secrets: map[string]string{"login": sealed}})
	fine(t, findings)
	if w := got[0].Workload; w.TerminationSeconds != 60 || w.Replicas != 3 {
		t.Errorf("one of the changes is gone: %d seconds, %d copies", w.TerminationSeconds, w.Replicas)
	}
	var first map[string]any
	if err := json.Unmarshal(got[0].Kubernetes.Objects[0], &first); err != nil || first["spec"].(map[string]any)["replicas"] != float64(3) {
		t.Error("the goal keeps the objects of before")
	}
}
