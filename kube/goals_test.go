package kube

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/control"
)

// app writes a Deployment whose first container and pod have these fields besides the ones that
// are always required. Whatever else belongs to it follows as documents of its own.
func deploymentYAML(container, pod string, more ...string) string {
	text := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      securityContext: {runAsUser: 1000, runAsGroup: 1000}
` + indent(pod, 6) + `
      containers:
      - name: web
        image: example.com/web@sha256:` + zeros + `
` + indent(container, 8)
	if !strings.Contains(container, "resources:") {
		text += "\n        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 500m, memory: 128Mi}}"
	}
	return strings.Join(append([]string{text}, more...), "\n---\n")
}

func indent(text string, by int) string {
	lines := strings.Split(strings.Trim(text, "\n"), "\n")
	for i := range lines {
		if lines[i] != "" {
			lines[i] = strings.Repeat(" ", by) + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func readAll(t testing.TB, text string) ([]*Object, []Finding) {
	t.Helper()
	objects, findings, err := Read(strings.NewReader(text), "", nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	return objects, findings
}

func goalsFrom(t testing.TB, text string, options Options) ([]control.Goal, []Finding) {
	t.Helper()
	objects, findings := readAll(t, text)
	goals, more := ToGoals(objects, nil, options)
	return goals, append(findings, more...)
}

func oneGoal(t testing.TB, text string, options Options) (control.WorkloadSpec, control.Goal, []Finding) {
	t.Helper()
	goals, findings := goalsFrom(t, text, options)
	fine(t, findings)
	if len(goals) != 1 {
		t.Fatalf("%d goals", len(goals))
	}
	return goals[0].Workload, goals[0], findings
}

func says(findings []Finding, level Level, part string) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool {
		return f.Level == level && strings.Contains(f.String(), part)
	})
}

// What Kubernetes can say and a4s cannot is refused, and the message names the field.
func TestRefused(t *testing.T) {
	service := `{apiVersion: v1, kind: Service, metadata: {name: web, namespace: shop}, spec: {selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}}`
	policy := func(spec string) string {
		return `{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: p, namespace: shop}, spec: ` + spec + `}`
	}
	for name, test := range map[string]struct{ text, want string }{
		"host network":           {deploymentYAML("", "hostNetwork: true"), "spec.template.spec.hostNetwork"},
		"tag without digest":     {strings.Replace(deploymentYAML("", ""), "web@sha256:"+zeros, "web:1.2", 1), "example.com/web@sha256"},
		"no memory limit":        {deploymentYAML("resources: {requests: {cpu: 1, memory: 1Gi}}", ""), "limits.memory"},
		"no request":             {deploymentYAML("resources: {limits: {memory: 1Gi}}", ""), "resources.requests"},
		"image's user":           {strings.Replace(deploymentYAML("", ""), "runAsUser: 1000, runAsGroup: 1000", "fsGroup: 1000", 1), "runAsUser"},
		"image's group":          {strings.Replace(deploymentYAML("", ""), "runAsUser: 1000, runAsGroup: 1000", "runAsUser: 1000", 1), "runAsGroup"},
		"root that must not be":  {deploymentYAML("securityContext: {runAsUser: 0, runAsNonRoot: true}", ""), "runAsNonRoot"},
		"privileged":             {deploymentYAML("securityContext: {privileged: true}", ""), "privileged"},
		"host port":              {deploymentYAML("ports: [{containerPort: 80, hostPort: 80}]", ""), "hostPort"},
		"exec probe of nothing":  {deploymentYAML("readinessProbe: {exec: {}}", ""), "readinessProbe.exec"},
		"grpc probe":             {deploymentYAML("readinessProbe: {grpc: {port: 5}}", ""), "readinessProbe.grpc"},
		"odd probe":              {deploymentYAML("readinessProbe: {httpGet: {port: 443, scheme: GOPHER}}", ""), "scheme"},
		"probe without question": {deploymentYAML("readinessProbe: {periodSeconds: 5}", ""), "asks nothing"},
		"pre stop command":       {deploymentYAML("lifecycle: {preStop: {exec: {command: [/bin/save]}}}", ""), "preStop"},
		"post start":             {deploymentYAML("lifecycle: {postStart: {exec: {command: [x]}}}", ""), "postStart"},
		"field ref":              {deploymentYAML("env: [{name: IP, valueFrom: {fieldRef: {fieldPath: status.hostIP}}}]", ""), "fieldRef"},
		"resources of nobody":    {deploymentYAML("env: [{name: M, valueFrom: {resourceFieldRef: {resource: limits.ephemeral-storage}}}]", ""), "resourceFieldRef"},
		"secret in arguments": {deploymentYAML("args: [--password=$(P)]\nenv: [{name: P, valueFrom: {secretKeyRef: {name: s, key: p}}}]", ""),
			"$(P) is a secret"},
		"service variable":    {deploymentYAML("args: [$(DB_SERVICE_HOST)]", ""), "no variables for services"},
		"credential in plain": {deploymentYAML("env: [{name: API_TOKEN, value: abc}]", ""), "looks like a credential"},
		"missing config":      {deploymentYAML("envFrom: [{configMapRef: {name: gone}}]", ""), "ConfigMap gone"},
		"unknown keys":        {deploymentYAML("envFrom: [{secretRef: {name: gone}}]", ""), KeysAnnotation},
		"secret version":      {deploymentYAML("env: [{name: P, valueFrom: {secretKeyRef: {name: s, key: p}}}]", ""), "--secret s=VERSION"},
		"shared emptyDir": {deploymentYAML("volumeMounts: [{name: tmp, mountPath: /tmp}]",
			"volumes: [{name: tmp, emptyDir: {medium: Memory, sizeLimit: 1Mi}}]\ninitContainers: [{name: a, image: x@sha256:"+zeros+", volumeMounts: [{name: tmp, mountPath: /tmp}], resources: {limits: {cpu: 1, memory: 1Mi}}}]"),
			"has this emptyDir already"},
		"emptyDir without size": {deploymentYAML("volumeMounts: [{name: tmp, mountPath: /tmp}]", "volumes: [{name: tmp, emptyDir: {medium: Memory}}]"), "sizeLimit"},
		"part of memory":        {deploymentYAML("volumeMounts: [{name: tmp, mountPath: /tmp, subPath: a}]", "volumes: [{name: tmp, emptyDir: {medium: Memory, sizeLimit: 1Mi}}]"), "subPath"},
		"binary config": {deploymentYAML("volumeMounts: [{name: c, mountPath: /c}]", "volumes: [{name: c, configMap: {name: c}}]",
			"{apiVersion: v1, kind: ConfigMap, metadata: {name: c, namespace: shop}, data: {a: b}, binaryData: {x: AAAA}}"), "binaryData"},
		"nfs volume":        {deploymentYAML("", "volumes: [{name: files, nfs: {server: a, path: /}}]"), "spec.template.spec.volumes[0]"},
		"directory to make": {deploymentYAML("volumeMounts: [{name: h, mountPath: /h}]", "volumes: [{name: h, hostPath: {path: /srv/h, type: DirectoryOrCreate}}]"), "hostPath.type"},
		"sidecar": {deploymentYAML("", "initContainers: [{name: a, restartPolicy: Always, image: x@sha256:"+zeros+", resources: {limits: {cpu: 1, memory: 1Mi}}}]"),
			"a sidecar"},
		"seen processes":     {deploymentYAML("", "shareProcessNamespace: true"), "shareProcessNamespace"},
		"other scheduler":    {deploymentYAML("", "topologySpreadConstraints: [{maxSkew: 1, topologyKey: zone, whenUnsatisfiable: DoNotSchedule}]") + "\n  replicas: 3", "topologySpreadConstraints"},
		"scaled to nothing":  {deploymentYAML("", "") + "\n  replicas: 0", "spec.replicas"},
		"unknown field":      {deploymentYAML("", "") + "\n  replica: 2", `unknown field "spec.replica"`},
		"wrong capital":      {deploymentYAML("", "") + "\n  Replicas: 2", `unknown field "spec.Replicas"`},
		"foreign selector":   {strings.Replace(deploymentYAML("", ""), "matchLabels: {app: web}", "matchLabels: {app: other}", 1), "spec.selector"},
		"deleted by another": {strings.Replace(deploymentYAML("", ""), "namespace: shop}", "namespace: shop, finalizers: [example.com/x]}", 1), "metadata.finalizers"},
		"load balancer":      {deploymentYAML("", "", strings.Replace(service, "spec: {", "spec: {type: LoadBalancer, ", 1)), "spec.type"},
		"service of nobody":  {deploymentYAML("", "", strings.Replace(service, "app: web", "app: gone", 1)), "leads to no app"},
		"named port of none": {deploymentYAML("", "", strings.Replace(service, "8080", "http", 1)), `no container of Deployment shop/web has a port "http"`},
		"exact path": {deploymentYAML("", "", service,
			"{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web, namespace: shop}, spec: {rules: [{host: a.example.com, http: {paths: [{path: /, pathType: Exact, backend: {service: {name: web, port: {number: 80}}}}]}}]}}"),
			"pathType"},
		"path without node": {deploymentYAML("", "", service,
			"{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web, namespace: shop}, spec: {rules: [{host: a.example.com, http: {paths: [{path: /api, pathType: Prefix, backend: {service: {name: web, port: {number: 80}}}}]}}]}}"),
			"--route-node"},
		"way in only": {deploymentYAML("", "", policy("{podSelector: {}, policyTypes: [Ingress]}")), "policyTypes Egress"},
		"all ports out": {deploymentYAML("", "", policy("{podSelector: {}, policyTypes: [Ingress, Egress], egress: [{to: [{ipBlock: {cidr: 0.0.0.0/0}}]}]}")),
			"has to name its ports"},
		"port range": {deploymentYAML("", "", policy("{podSelector: {}, policyTypes: [Ingress, Egress], egress: [{ports: [{port: 1, endPort: 9}]}]}")), "endPort"},
		"udp out":    {deploymentYAML("", "", policy("{podSelector: {}, policyTypes: [Ingress, Egress], egress: [{ports: [{port: 123, protocol: UDP}]}]}")), "UDP"},
		"exception of the internet": {deploymentYAML("", "",
			policy("{podSelector: {}, policyTypes: [Ingress, Egress], egress: [{ports: [{port: 443}], to: [{ipBlock: {cidr: 0.0.0.0/0, except: [8.8.8.0/24]}}]}]}")), "8.8.8.0/24"},
		"custom resource": {"{apiVersion: example.com/v1, kind: Widget, metadata: {name: a}}", "--skip Widget"},
		"daemon set":      {"{apiVersion: apps/v1, kind: DaemonSet, metadata: {name: a}, spec: {updateStrategy: {type: OnDelete}}}", "not when somebody deletes it"},
		"old version":     {"{apiVersion: extensions/v1beta1, kind: Deployment, metadata: {name: a}}", "only apps/v1 of Deployment"},
		"twice":           {deploymentYAML("", "", deploymentYAML("", "")), "it is there twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, findings := goalsFrom(t, test.text, Options{})
			if !says(findings, Refused, test.want) {
				t.Errorf("nothing refuses %q:\n%s", test.want, Summary(findings))
			}
		})
	}
}

func cronYAML(schedule, spec, job string) string {
	return `
apiVersion: batch/v1
kind: CronJob
metadata: {name: tidy, namespace: shop}
spec:
  schedule: "` + schedule + `"
` + indent(spec, 2) + `
  jobTemplate:
    spec:
` + indent(job, 6) + `
      template:
        spec:
          restartPolicy: OnFailure
          securityContext: {runAsUser: 1000, runAsGroup: 1000}
          containers:
          - name: tidy
            image: example.com/tidy@sha256:` + zeros + `
            resources: {limits: {cpu: 100m, memory: 64Mi}}
`
}

func TestCronJob(t *testing.T) {
	for given, want := range map[string]string{
		"0 3 * * *": "0 3 * * *", "@daily": "0 0 * * *", "@hourly": "0 * * * *", "@weekly": "0 0 * * 0", "@yearly": "0 0 1 1 *",
		"0 3 * JAN-mar MON,Fri": "0 3 * 1-3 1,5", "0 0 ? * 1": "0 0 * * 1",
		// Up to the end of the hour, which a4s would take for minute 5 alone.
		"5/15 * * * *": "5-59/15 * * * *", "*/10 * * * *": "*/10 * * * *", "1-30/5 0 1,15 * *": "1-30/5 0 1,15 * *",
	} {
		w, _, _ := oneGoal(t, cronYAML(given, "", ""), Options{})
		if w.Schedule.Cron != want {
			t.Errorf("%q became %q and not %q", given, w.Schedule.Cron, want)
		}
	}
	for _, wrong := range []string{"@every 5m", "TZ=Europe/Berlin 0 3 * * *", "0 3 * *", "61 * * * *", "0 3 L * *", "0 3 * * 7"} {
		if _, findings := goalsFrom(t, cronYAML(wrong, "", ""), Options{}); !says(findings, Refused, "spec.schedule") {
			t.Errorf("%q was taken", wrong)
		}
	}

	w, _, findings := oneGoal(t, cronYAML("0 3 * * *", "", ""), Options{})
	if s := w.Schedule; s.Retries != 6 || s.Concurrency != control.ConcurrencyForbid || s.Deadline.Duration() != 24*time.Hour {
		t.Errorf("the defaults of Kubernetes became %+v", *s)
	}
	for _, part := range []string{"spec.concurrencyPolicy", "activeDeadlineSeconds"} {
		if !says(findings, Changed, part) {
			t.Errorf("nobody hears of %s", part)
		}
	}
	w, _, findings = oneGoal(t, cronYAML("0 3 * * *", "concurrencyPolicy: Replace\ntimeZone: Etc/UTC", "backoffLimit: 0\nactiveDeadlineSeconds: 90"), Options{})
	if s := w.Schedule; s.Retries != 0 || s.Concurrency != control.ConcurrencyReplace || s.Deadline.Duration() != 90*time.Second {
		t.Errorf("what was named became %+v", *s)
	}
	if len(findings) > 0 {
		t.Errorf("there is something to say: %s", Summary(findings))
	}
	for _, spec := range []string{"suspend: true", "timeZone: Europe/Berlin"} {
		if _, findings := goalsFrom(t, cronYAML("0 3 * * *", spec, ""), Options{}); !Failed(findings) {
			t.Errorf("%s was taken", spec)
		}
	}
}

// The order and the expansion are those of kubelet.
func TestEnvironment(t *testing.T) {
	text := deploymentYAML(`
command: [run, --mode=$(MODE), $$(MODE), $(MISSING), --url=$(URL)]
envFrom:
- configMapRef: {name: first}
- {prefix: P_, configMapRef: {name: second}}
- configMapRef: {name: second}
env:
- {name: EARLY, value: $(LATE)}
- {name: HOST, value: db}
- {name: URL, value: "http://$(HOST)/$(COLOR)"}
- {name: COLOR, value: blue}
- {name: LATE, value: x}
- {name: MODE, valueFrom: {configMapKeyRef: {name: first, key: SHAPE}}}
- {name: SPACE, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}
`, "",
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: first, namespace: shop}, data: {COLOR: red, SHAPE: $(NOT)}}`,
		`{apiVersion: v1, kind: ConfigMap, metadata: {name: second, namespace: shop}, data: {COLOR: green}}`)
	w, _, _ := oneGoal(t, text, Options{})
	c := w.Containers[0]
	got := make(map[string]string)
	for _, variable := range c.Env {
		got[variable.Name] = variable.Value
	}
	want := map[string]string{
		"COLOR": "blue", "SHAPE": "$(NOT)", "P_COLOR": "green", "EARLY": "$(LATE)", "HOST": "db",
		// COLOR is still the one of the ConfigMap when this is put together.
		"URL": "http://db/green", "LATE": "x", "MODE": "$(NOT)", "SPACE": "shop",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the environment is %v and not %v", got, want)
	}
	if command := []string{"run", "--mode=$(NOT)", "$(MODE)", "$(MISSING)", "--url=http://db/green"}; !slices.Equal(c.Command, command) {
		t.Errorf("the command is %q and not %q", c.Command, command)
	}
}

func TestResources(t *testing.T) {
	for given, want := range map[string]control.WorkloadContainer{
		"{limits: {cpu: 1, memory: 1Gi}}": {Requests: control.Resources{CPUMillis: 1000, MemoryMB: 1024}, Limits: control.Resources{CPUMillis: 1000, MemoryMB: 1024}},
		// 500M are 476.8 MiB, and nobody gets less than was asked for.
		"{requests: {cpu: 0.1, memory: 500M}, limits: {cpu: 1500m, memory: 1G}}": {Requests: control.Resources{CPUMillis: 100, MemoryMB: 477}, Limits: control.Resources{CPUMillis: 1500, MemoryMB: 954}},
		"{requests: {cpu: 50m, memory: 64Mi}, limits: {memory: 64Mi}}":           {Requests: control.Resources{CPUMillis: 50, MemoryMB: 64}, Limits: control.Resources{CPUMillis: 1000, MemoryMB: 64}},
		"{requests: {cpu: 3, memory: 64Mi}, limits: {memory: 64Mi}}":             {Requests: control.Resources{CPUMillis: 3000, MemoryMB: 64}, Limits: control.Resources{CPUMillis: 3000, MemoryMB: 64}},
	} {
		w, _, _ := oneGoal(t, deploymentYAML("resources: "+given, ""), Options{})
		if c := w.Containers[0]; c.Requests != want.Requests || c.Limits != want.Limits {
			t.Errorf("%s became %+v and %+v", given, c.Requests, c.Limits)
		}
	}
}

// Kubernetes restarts a container for its liveness probe and for nothing else.
func TestProbes(t *testing.T) {
	ready := "ports: [{name: http, containerPort: 8080}]\nreadinessProbe: {httpGet: {path: /ready, port: http}, timeoutSeconds: 2, failureThreshold: 5}\n"
	w, _, _ := oneGoal(t, deploymentYAML(ready, ""), Options{})
	if want := (control.ProbeSpec{Kind: "http", Port: "http", Path: "/ready", TimeoutSeconds: 2, Failures: 5}); !reflect.DeepEqual(*w.Containers[0].Ready, want) {
		t.Errorf("ready is %+v", *w.Containers[0].Ready)
	}
	if w.Health == nil || w.Health.Restart != control.RestartNever {
		t.Errorf("a copy without a liveness probe is restarted: %+v", w.Health)
	}
	w, _, findings := oneGoal(t, deploymentYAML(ready+"livenessProbe: {httpGet: {path: /ready, port: http}, periodSeconds: 20}\nstartupProbe: {httpGet: {path: /ready, port: http}, periodSeconds: 5, failureThreshold: 30, initialDelaySeconds: 10}", ""), Options{})
	if h := w.Health; h.Restart != "" || h.Startup.Duration() != 160*time.Second || h.Unhealthy.Duration() != time.Minute {
		t.Errorf("health is %+v", *h)
	}
	if says(findings, Changed, "livenessProbe") {
		t.Error("the same question is reported as another one")
	}
	_, _, findings = oneGoal(t, deploymentYAML(ready+"livenessProbe: {httpGet: {path: /alive, port: http}}", ""), Options{})
	if !says(findings, Changed, "livenessProbe") {
		t.Error("nobody hears that the liveness probe is not asked")
	}
	// Neither is one that is not asked at all, although a4s would do that by itself.
	w, _, _ = oneGoal(t, deploymentYAML("ports: [{containerPort: 8080}]", ""), Options{})
	if w.Health == nil || w.Health.Restart != control.RestartNever || w.Containers[0].Ready != nil {
		t.Errorf("a copy without probes is restarted: %+v", w.Health)
	}
	// A port that is only named by the probe is one all the same.
	w, _, _ = oneGoal(t, deploymentYAML("livenessProbe: {tcpSocket: {port: 9000}}", ""), Options{})
	if c := w.Containers[0]; len(c.Ports) != 1 || c.Ports[0].Port != 9000 || c.Ready.Port != c.Ports[0].Name || c.Ready.TimeoutSeconds != 1 {
		t.Errorf("the port of the probe became %+v, %+v", c.Ports, c.Ready)
	}
}

func TestServiceDecidesThePort(t *testing.T) {
	text := deploymentYAML(`
ports: [{name: metrics, containerPort: 9090}]
`, "initContainers: []") + `
      - name: app
        image: example.com/app@sha256:` + zeros + `
        ports: [{name: admin, containerPort: 8081}, {name: http, containerPort: 8080}]
        resources: {limits: {cpu: 1, memory: 64Mi}}
---
{apiVersion: v1, kind: Service, metadata: {name: front, namespace: shop}, spec: {selector: {app: web}, ports: [{port: 80, targetPort: http}, {port: 81, targetPort: metrics, name: m}]}}
`
	w, _, findings := oneGoal(t, text, Options{})
	if w.Containers[0].Name != "app" || w.Containers[0].Ports[0].Port != 8080 || len(w.Containers[0].Ports) != 2 || w.Containers[1].Name != "web" {
		t.Errorf("the port of the service is not first: %+v", w.Containers)
	}
	for _, part := range []string{"shop-web.a4s.internal:8080 in a4s, and not front:80", "port 9090 is only reached on the same node"} {
		if !says(findings, Changed, part) {
			t.Errorf("nobody hears: %s\n%s", part, Summary(findings))
		}
	}
}

// A name is translated where a host stands for sure, and nowhere else.
func TestNamesOfServices(t *testing.T) {
	db := strings.NewReplacer("name: web", "name: db", "app: web", "app: db").Replace(deploymentYAML("ports: [{containerPort: 5432}, {name: admin, containerPort: 8080}]", ""))
	service := `{apiVersion: v1, kind: Service, metadata: {name: db, namespace: shop}, spec: {selector: {app: db}, ports: [{port: 5432}, {port: 80, name: a, targetPort: admin}]}}`
	const inside = "shop-db.a4s.internal"
	for value, want := range map[string]string{
		"db:5432":                             inside + ":5432",
		"db:80":                               inside + ":8080",
		"postgres://db/x":                     "postgres://" + inside + "/x",
		"postgres://user@db:5432/x?a=b":       "postgres://user@" + inside + ":5432/x?a=b",
		"http://db/health":                    "http://" + inside + ":8080/health",
		"http://db.shop/health":               "http://" + inside + ":8080/health",
		"db.shop":                             inside,
		"db.shop.svc":                         inside,
		"db.shop.svc.cluster.local:5432":      inside + ":5432",
		"primary=db:5432,replica=db.shop.svc": "primary=" + inside + ":5432,replica=" + inside,
		"ask db.shop.svc.":                    "ask " + inside + ".",
		// None of these is the Service, or it cannot be known.
		"db": "db", "mydb:5432": "mydb:5432", "my_db:5432": "my_db:5432", "db2:5432": "db2:5432", "db:9999": "db:9999", "use the db here": "use the db here",
		"db.example.com": "db.example.com", "http://db.example.com/": "http://db.example.com/", "file db.shop is there": "file db.shop is there",
		"other.shop.svc": "other.shop.svc", "a-db:5432": "a-db:5432", "http://shop.db/": "http://shop.db/",
	} {
		goals, findings := goalsFrom(t, deploymentYAML(`
env: [{name: STORE, value: "`+value+`"}]
args: ["--store=$(STORE)"]`, "", db, service), Options{})
		fine(t, findings)
		c := goals[1].Workload.Containers[0]
		if c.Env[0].Value != want {
			t.Errorf("%q became %q and not %q", value, c.Env[0].Value, want)
		}
		if told := says(findings, Changed, "put in its place") || says(findings, Changed, `if "db" means the Service`); told != (value != want || value == "db") {
			t.Errorf("%q: what was done and what is told are not the same: %s", value, Summary(findings))
		}
		// The objects keep what they say, whatever it is called in the goal.
		back, findings := ToObjects(goals, nil, Options{})
		fine(t, findings)
		sameObjects(t, mustRead(t, deploymentYAML(`
env: [{name: STORE, value: "`+value+`"}]
args: ["--store=$(STORE)"]`, "", db, service)), back)
	}
}

// A name of a4s that somebody writes into a goal becomes the one of the Service there is.
func TestNamesOnTheWayBack(t *testing.T) {
	db := strings.NewReplacer("name: web", "name: db", "app: web", "app: db").Replace(deploymentYAML("ports: [{name: admin, containerPort: 8080}]", ""))
	service := `{apiVersion: v1, kind: Service, metadata: {name: front, namespace: shop}, spec: {selector: {app: db}, ports: [{port: 80, targetPort: admin}]}}`
	goals, findings := goalsFrom(t, deploymentYAML("env: [{name: STORE, value: nowhere}]", "", db, service), Options{})
	fine(t, findings)
	goals[1].Workload.Containers[0].Env[0].Value = "http://shop-db.a4s.internal:8080/x"
	back, findings := ToObjects(goals, nil, Options{})
	fine(t, findings)
	at := slices.IndexFunc(back, func(o *Object) bool { return o.Name == "web" })
	if got := podOf(back[at].typed).Containers[0].Env[0].Value; got != "http://front.shop.svc:80/x" {
		t.Errorf("the name is %q", got)
	}
	goals[1].Workload.Containers[0].Env[0].Value = "gone.a4s.internal"
	if _, findings = ToObjects(goals, nil, Options{}); !says(findings, Changed, "it names gone.a4s.internal") {
		t.Error("nobody hears that the name leads nowhere")
	}
}

// What several policies say about an app adds up, and what none of them mentions is open.
func TestNetworkPolicies(t *testing.T) {
	other := func(name, namespace string) string {
		return strings.NewReplacer("name: web", "name: "+name, "app: web", "app: "+name, "namespace: shop", "namespace: "+namespace).Replace(
			deploymentYAML("ports: [{name: main, containerPort: 7000}]", ""))
	}
	policy := func(name, spec string) string {
		return `{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: ` + name + `, namespace: shop}, spec: ` + spec + `}`
	}
	convert := func(t *testing.T, policies ...string) (*control.NetworkPolicy, []Finding) {
		t.Helper()
		text := deploymentYAML("ports: [{name: http, containerPort: 8080}]", "", append(policies, other("db", "shop"), other("edge", "gate"),
			`{apiVersion: v1, kind: Namespace, metadata: {name: gate, labels: {role: edge}}}`)...)
		goals, findings := goalsFrom(t, text, Options{})
		fine(t, findings)
		for _, goal := range goals {
			if goal.ID == "shop-web" {
				if p := goal.Workload.Policy; p != nil {
					p.Workload = ""
				}
				return goal.Workload.Policy, findings
			}
		}
		t.Fatal("no goal")
		return nil, nil
	}
	web := "podSelector: {matchLabels: {app: web}}"
	deny := policy("deny", "{podSelector: {}, policyTypes: [Ingress, Egress]}")
	for name, test := range map[string]struct {
		policies []string
		want     *control.NetworkPolicy
	}{
		"none is open":       {nil, nil},
		"nothing is allowed": {[]string{deny}, &control.NetworkPolicy{}},
		"they add up": {[]string{deny,
			policy("a", "{"+web+", ingress: [{from: [{podSelector: {matchLabels: {app: db}}}]}]}"),
			policy("b", "{"+web+", ingress: [{from: [{namespaceSelector: {matchLabels: {role: edge}}}], ports: [{port: http}]}]}")},
			&control.NetworkPolicy{Ingress: []control.IngressRule{{FromWorkload: "shop-db"}, {FromWorkload: "gate-edge"}}}},
		"a namespace is known by its name": {[]string{deny,
			policy("a", "{"+web+", ingress: [{from: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: gate}}}]}]}")},
			&control.NetworkPolicy{Ingress: []control.IngressRule{{FromWorkload: "gate-edge"}}}},
		"everybody": {[]string{deny, policy("a", "{"+web+", ingress: [{}]}")},
			&control.NetworkPolicy{Ingress: []control.IngressRule{{FromCIDR: "0.0.0.0/0"}}}},
		"only the way out": {[]string{policy("a", "{"+web+", policyTypes: [Egress], egress: [{to: [{podSelector: {matchLabels: {app: db}}}], ports: [{port: main}]}]}")},
			&control.NetworkPolicy{Ingress: []control.IngressRule{{FromCIDR: "0.0.0.0/0"}}, Egress: []control.EgressRule{{ToWorkload: "shop-db", Port: 7000}}}},
		"names are always asked": {[]string{deny, policy("a", "{"+web+", policyTypes: [Egress], egress: [{ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]}]}")},
			&control.NetworkPolicy{}},
		"the internet and no more": {[]string{deny, policy("a", "{"+web+", policyTypes: [Egress], egress: [{to: [{ipBlock: {cidr: 0.0.0.0/0, except: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10]}}], ports: [{port: 443}]}]}")},
			&control.NetworkPolicy{Egress: []control.EgressRule{{ToCIDR: "0.0.0.0/0", Port: 443}}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := convert(t, test.policies...)
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(test.want)
			if string(a) != string(b) {
				t.Errorf("it is %s and not %s", a, b)
			}
		})
	}
	// A range that was open is closed in a4s, which has to be said.
	_, findings := convert(t, deny, policy("a", "{"+web+", policyTypes: [Egress], egress: [{to: [{ipBlock: {cidr: 0.0.0.0/0}}], ports: [{port: 443}]}]}"))
	if !says(findings, Changed, "10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16") {
		t.Errorf("nobody hears that private networks are closed: %s", Summary(findings))
	}
}

func TestOneWriter(t *testing.T) {
	app := func(name, mount string) string {
		return strings.NewReplacer("name: web", "name: "+name, "app: web", "app: "+name).Replace(
			deploymentYAML("volumeMounts: [{name: d, mountPath: /d"+mount+"}]", "volumes: [{name: d, persistentVolumeClaim: {claimName: data}}]\nsecurityContext: {runAsUser: 1000, runAsGroup: 1000, fsGroup: 2000}"))
	}
	clean := func(text string) string {
		return strings.ReplaceAll(text, "      securityContext: {runAsUser: 1000, runAsGroup: 1000}\n", "")
	}
	goals, findings := goalsFrom(t, clean(app("reader", ", readOnly: true"))+"\n---\n"+clean(app("writer", "")), Options{})
	fine(t, findings)
	reader, writer := goals[0].Workload, goals[1].Workload
	if ref := writer.Volumes[0]; ref.Name != "shop-data" || ref.Shared || !slices.Equal(ref.Readers, []string{"shop-reader"}) ||
		ref.Owner == nil || *ref.Owner != (control.VolumeOwner{UID: 1000, GID: 2000, Mode: "2770"}) {
		t.Errorf("the writer has %+v", ref)
	}
	if ref := reader.Volumes[0]; !ref.Shared || !ref.ReadOnly || !reader.Containers[0].Mounts[0].ReadOnly {
		t.Errorf("the reader has %+v", ref)
	}
	if groups := writer.Containers[0].User.Groups; !slices.Equal(groups, []int{2000}) {
		t.Errorf("the process is not in the group of its volume: %v", groups)
	}
	if _, findings = goalsFrom(t, clean(app("one", ""))+"\n---\n"+clean(app("two", "")), Options{}); !says(findings, Refused, "one writer") {
		t.Error("two writers were taken")
	}
}

// A job that saves the data of the second pod of a database, by the name of its claim.
func TestTheClaimOfAnotherPod(t *testing.T) {
	text := `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db, namespace: shop}
spec:
  replicas: 3
  selector: {matchLabels: {app: db}}
  template:
    metadata: {labels: {app: db}}
    spec:
      securityContext: {runAsUser: 1000, runAsGroup: 1000}
      containers: [{name: db, image: "example.com/db:1@sha256:` + strings.Repeat("a", 64) + `", ports: [{containerPort: 5432}], volumeMounts: [{name: data, mountPath: /data}],
        resources: {limits: {cpu: 100m, memory: 64Mi}}}]
  volumeClaimTemplates: [{metadata: {name: data}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}}]
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: save, namespace: shop}
spec:
  schedule: "0 3 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        metadata: {labels: {app: save}}
        spec:
          restartPolicy: Never
          securityContext: {runAsUser: 1000, runAsGroup: 1000}
          containers: [{name: save, image: "example.com/save:1@sha256:` + strings.Repeat("b", 64) + `", volumeMounts: [{name: data, mountPath: /data, readOnly: true}],
            resources: {limits: {cpu: 100m, memory: 64Mi}}}]
          volumes: [{name: data, persistentVolumeClaim: {claimName: data-db-1}}]
`
	goals, findings := goalsFrom(t, text, Options{})
	fine(t, findings)
	db, save := goals[0].Workload, goals[1].Workload
	if db.Schedule != nil {
		db, save = save, db
	}
	if ref := db.Volumes[0]; ref.Name != "shop-data-db-0" || !ref.Each || !slices.Equal(ref.Readers, []string{"shop-save"}) || db.StartOrder != control.StartOrderByReplica {
		t.Errorf("the database has %+v", ref)
	}
	if ref := save.Volumes[0]; ref.Name != "shop-data-db-0-1" || !ref.Shared || !ref.ReadOnly || ref.Each {
		t.Errorf("the job has %+v", ref)
	}
	if _, findings = goalsFrom(t, strings.Replace(text, ", readOnly: true", "", 1), Options{}); !says(findings, Refused, "one writer") {
		t.Error("a second writer was taken")
	}
}

func TestDirectoryOfFiles(t *testing.T) {
	config := `{apiVersion: v1, kind: ConfigMap, metadata: {name: conf, namespace: shop}, data: {a.conf: A, b.conf: B}}`
	w, _, findings := oneGoal(t, deploymentYAML("volumeMounts: [{name: c, mountPath: /etc/app/}]", "volumes: [{name: c, configMap: {name: conf}}]", config), Options{})
	want := []control.ContainerMount{{Config: "conf-a-conf", Path: "/etc/app/a.conf"}, {Config: "conf-b-conf", Path: "/etc/app/b.conf"}}
	if !reflect.DeepEqual(w.Containers[0].Mounts, want) {
		t.Errorf("the files are %+v", w.Containers[0].Mounts)
	}
	if !says(findings, Changed, "what the image has there stays") {
		t.Error("nobody hears that the directory is not hidden")
	}
	w, _, _ = oneGoal(t, deploymentYAML("volumeMounts: [{name: c, mountPath: /x, subPath: sub/one}]", "volumes: [{name: c, configMap: {name: conf, items: [{key: b.conf, path: sub/one}]}}]", config), Options{})
	if len(w.Configs) != 1 || w.Configs[0].Content != "B" || w.Containers[0].Mounts[0].Path != "/x" {
		t.Errorf("the one file is %+v, %+v", w.Configs, w.Containers[0].Mounts)
	}
}

// The value of a Secret is in no goal, no finding and no object that comes out of here.
func TestNoSecretComesThrough(t *testing.T) {
	const value = "hunter2-do-not-copy"
	for name, secret := range map[string]string{
		"plain":     `{apiVersion: v1, kind: Secret, metadata: {name: s, namespace: shop, annotations: {kubectl.kubernetes.io/last-applied-configuration: "` + value + `"}}, stringData: {USER: ` + value + `, PASS: ` + value + `}}`,
		"encrypted": `{apiVersion: v1, kind: Secret, metadata: {name: s, namespace: shop}, stringData: {USER: "ENC[` + value + `]", PASS: x}, sops: {mac: ` + value + `, age: [{recipient: a}]}}`,
		"announced": `{apiVersion: v1, kind: Secret, metadata: {name: s, namespace: shop, annotations: {a4s.io/secret-keys: "USER, PASS"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			w, goal, findings := oneGoal(t, deploymentYAML("envFrom: [{secretRef: {name: s}}]", "", secret), Options{Secrets: map[string]string{"shop/s": sealed}})
			names := make([]string, 0, 2)
			for _, variable := range w.Containers[0].Env {
				names = append(names, variable.Name)
			}
			if !slices.Equal(names, []string{"PASS", "USER"}) || w.Secrets[0].Version != sealed || w.Secrets[0].Format != control.SecretMap {
				t.Errorf("the secret became %v, %+v", names, w.Secrets)
			}
			objects, more := ToObjects([]control.Goal{goal}, nil, Options{})
			fine(t, more)
			var all strings.Builder
			document, _ := Document(goal)
			all.Write(document)
			all.WriteString(Summary(append(findings, more...)))
			if err := Write(&all, objects); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(all.String(), value) {
				t.Errorf("the value is in what came out:\n%s", all.String())
			}
			if strings.Contains(all.String(), "kind: Secret") {
				t.Error("a Secret without its values was written, and applying it would empty the real one")
			}
		})
	}
}

func TestRoute(t *testing.T) {
	service := `{apiVersion: v1, kind: Service, metadata: {name: web, namespace: shop}, spec: {selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}}`
	ingress := func(tls, rules string) string {
		return `{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web, namespace: shop, annotations: {nginx.ingress.kubernetes.io/auth-type: basic}}, spec: {` + tls + `rules: [` + rules + `]}}`
	}
	rule := func(host, path string) string {
		return `{host: "` + host + `", http: {paths: [{path: ` + path + `, pathType: Prefix, backend: {service: {name: web, port: {number: 80}}}}]}}`
	}
	_, goal, findings := oneGoal(t, deploymentYAML("ports: [{containerPort: 8080}]", "", service,
		ingress(`tls: [{hosts: ["*.example.com", a.example.com, b.example.com], secretName: x}], `, rule("*.example.com", "/")+","+rule("a.example.com", "/")+","+rule("b.example.com", "/"))), Options{})
	if want := (control.RouteSpec{Host: "a.example.com", Aliases: []string{"b.example.com", "*.example.com"}, Port: 443, Exposure: "public"}); !reflect.DeepEqual(*goal.Route, want) {
		t.Errorf("the route is %+v", *goal.Route)
	}
	if !says(findings, Changed, "nginx.ingress.kubernetes.io/auth-type") {
		t.Error("nobody hears that the login of the ingress controller is not carried out")
	}
	_, goal, _ = oneGoal(t, deploymentYAML("ports: [{containerPort: 8080}]", "", service, ingress("", rule("a.example.com", "/api/"))), Options{RouteNode: "main"})
	if want := (control.RouteSpec{Host: "a.example.com", Path: "/api", Port: 80, Exposure: "public", Node: "main"}); !reflect.DeepEqual(*goal.Route, want) {
		t.Errorf("the route is %+v", *goal.Route)
	}
	if _, findings = goalsFrom(t, deploymentYAML("ports: [{containerPort: 8080}]", "", service, ingress("", rule("a.example.com", "/x")+","+rule("a.example.com", "/y"))), Options{RouteNode: "main"}); !says(findings, Refused, "one route") {
		t.Error("two paths were taken")
	}
}

// A running pod says what its manifest leaves open, and is believed only if it is about that.
func TestRunningPodsAreAsked(t *testing.T) {
	manifest := strings.NewReplacer("web@sha256:"+zeros, "web:1.2", "runAsUser: 1000, runAsGroup: 1000", "runAsUser: 1000").Replace(deploymentYAML("", "", ""))
	digest := "sha256:" + strings.Repeat("d", 64)
	pod := func(name, image, id, user string) string {
		return `{apiVersion: v1, kind: Pod, metadata: {name: ` + name + `, namespace: shop, labels: {app: web, pod-template-hash: x}, ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: r, uid: "1", controller: true}]},
			spec: {nodeName: one, containers: [{name: web, image: "` + image + `"}]}, status: {phase: Running, containerStatuses: [{name: web, image: x, imageID: "` + id + `", ready: true, restartCount: 7, user: {linux: {` + user + `}}}]}}`
	}
	good := pod("web-1", "example.com/web:1.2", "example.com/web@"+digest, "uid: 1000, gid: 65533, supplementalGroups: [65533, 7]")
	goals, findings := goalsFrom(t, manifest+good, Options{})
	fine(t, findings)
	c := goals[0].Workload.Containers[0]
	if c.Image != "example.com/web:1.2@"+digest || *c.User.UID != 1000 || *c.User.GID != 65533 || !slices.Equal(c.User.Groups, []int{7}) {
		t.Errorf("it runs %s as %+v", c.Image, *c.User)
	}
	if !says(findings, Changed, "the one that runs now") || !says(findings, Changed, "1000:65533") {
		t.Errorf("nobody hears where that comes from: %s", Summary(findings))
	}
	// The objects are the ones that were given, and the pod is none of them.
	back, findings := ToObjects(goals, nil, Options{})
	fine(t, findings)
	sameObjects(t, mustRead(t, manifest), back)
	changed := goals[0].Clone()
	changed.Workload.Replicas = 3
	back, findings = ToObjects([]control.Goal{changed}, nil, Options{})
	fine(t, findings)
	sameObjects(t, mustRead(t, manifest+"\n"), edited(t, back, func(object metav1.Object) { object.(*appsv1.Deployment).Spec.Replicas = nil }))
	// Another pod of the same app says the same, and the goal does not change with a restart.
	again, findings := goalsFrom(t, manifest+strings.NewReplacer("web-1", "web-2", "restartCount: 7", "restartCount: 0", "pod-template-hash: x", "pod-template-hash: other").Replace(good), Options{})
	fine(t, findings)
	equalGoals(t, goals, again)

	for name, pods := range map[string]string{
		"of the version before": pod("web-1", "example.com/web:1.1", "example.com/web@"+digest, "uid: 1000, gid: 1"),
		"that do not agree":     good + "\n---\n" + pod("web-2", "example.com/web:1.2", "example.com/web@sha256:"+zeros, "uid: 1000, gid: 1"),
		"without a digest":      pod("web-1", "example.com/web:1.2", digest, "uid: 1000, gid: 1"),
		"of another app":        strings.Replace(good, "app: web", "app: other", 1),
		"of another namespace":  strings.Replace(good, "namespace: shop", "namespace: test", 1),
	} {
		if _, findings := goalsFrom(t, manifest+pods, Options{}); !says(findings, Refused, "needs the digest") {
			t.Errorf("pods %s were believed", name)
		}
	}
	if _, findings := goalsFrom(t, manifest+pod("web-1", "example.com/web:1.2", "example.com/web@"+digest, "uid: 5, gid: 5"), Options{}); !says(findings, Refused, "runAsGroup") {
		t.Error("the group of another user was taken")
	}
	if _, findings := goalsFrom(t, "{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {containers: []}}", Options{}); !says(findings, Refused, "write a Deployment") {
		t.Error("a pod of its own was left out without a word")
	}
}

func TestNamesOfTwoNamespaces(t *testing.T) {
	other := strings.ReplaceAll(deploymentYAML("", ""), "namespace: shop", "namespace: default")
	goals, findings := goalsFrom(t, deploymentYAML("", "")+"\n---\n"+other, Options{})
	fine(t, findings)
	if goals[0].ID != "shop-web" || goals[1].ID != "web" || goals[0].Kubernetes.Namespace != "shop" {
		t.Errorf("they are called %q and %q", goals[0].ID, goals[1].ID)
	}
	clash := strings.NewReplacer("namespace: shop", "namespace: default", "name: web, ", "name: shop-web, ").Replace(deploymentYAML("", ""))
	if _, findings = goalsFrom(t, deploymentYAML("", "")+"\n---\n"+clash, Options{}); !says(findings, Refused, "--id default/shop-web=NAME") {
		t.Errorf("two apps have one name: %s", Summary(findings))
	}
	goals, findings = goalsFrom(t, deploymentYAML("", "")+"\n---\n"+clash, Options{IDs: map[string]string{"default/shop-web": "second"}})
	fine(t, findings)
	if goals[0].ID != "second" {
		t.Errorf("it is called %q", goals[0].ID)
	}
}
