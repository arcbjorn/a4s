package kube

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// chartYAML is what a chart that knows nothing of a4s looks like.
const chartYAML = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata:
      labels: {app: web}
      annotations: {checksum/config: abc}
    spec:
      serviceAccountName: web
      initContainers:
      - {name: copy, image: busybox, command: [cp, /a, /plugins], volumeMounts: [{name: plugins, mountPath: /plugins}]}
      - {name: proxy, image: example.com/proxy:2, restartPolicy: Always}
      containers:
      - name: web
        image: example.com/web:1.2
        tty: true
        ports: [{name: http, containerPort: 3000}, {name: gossip, containerPort: 9094, protocol: UDP}]
        env:
        - {name: DB, value: "postgres://db.shop:5432/web"}
        - {name: DB_PASSWORD, value: hunter2}
        - {name: EMPTY, value: ""}
        - {name: SELF, value: "$(WEB_SERVICE_HOST):$(WEB_SERVICE_PORT) $(CACHE_HOST_PORT)"}
        - {name: IP, valueFrom: {fieldRef: {fieldPath: status.podIP}}}
        - {name: MEMORY, valueFrom: {resourceFieldRef: {resource: limits.memory, divisor: 1Mi}}}
        envFrom: [{secretRef: {name: login}}]
        volumeMounts:
        - {name: plugins, mountPath: /srv/plugins, subPath: web}
        - {name: data, mountPath: /srv/data, subPath: files}
        - {name: run, mountPath: /run.sh, subPath: run.sh}
        - {name: run, mountPath: /scripts}
        - {name: all, mountPath: /all}
        readinessProbe: {exec: {command: [check]}, timeoutSeconds: 3}
        livenessProbe: {httpGet: {path: /, port: https, scheme: HTTPS}}
        lifecycle: {preStop: {exec: {command: [bye]}}}
      volumes:
      - {name: plugins, emptyDir: {}}
      - {name: data, persistentVolumeClaim: {claimName: data}}
      - {name: run, configMap: {name: run, defaultMode: 493}}
      - {name: all, projected: {sources: [{secret: {name: login}}, {configMap: {name: run, items: [{key: run.sh, path: bin/run}]}}]}}
---
apiVersion: v1
kind: Secret
metadata: {name: login, namespace: shop}
stringData: {USER_NAME: web}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: run, namespace: shop}
data: {run.sh: ls}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data, namespace: shop}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: shop}
spec: {selector: {app: web}, type: LoadBalancer, ports: [{port: 80, targetPort: http}, {port: 9094, protocol: UDP}]}
---
apiVersion: v1
kind: Service
metadata: {name: other, namespace: shop}
spec: {selector: {app: other}, ports: [{port: 80}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: wrong, namespace: shop}
spec:
  replicas: 0
  selector: {matchLabels: {app: wrong}}
  template:
    metadata: {labels: {app: wrong}}
    spec: {hostNetwork: true, containers: [{name: a, image: "example.com/gone:1"}]}
`

func clusterOptions() Options {
	return Options{Cluster: &Cluster{
		Network: "172.30.42.0/24", Nodes: []string{"one"},
		Requests: control.Resources{CPUMillis: 50, MemoryMB: 128}, Limits: control.Resources{MemoryMB: 512},
		Image: func(image string) (ImageFacts, error) {
			if name, _, _ := strings.Cut(image, "/"); !strings.Contains(name, ".") {
				return ImageFacts{}, errors.New("no registry is asked for " + image)
			}
			if strings.Contains(image, "gone") {
				return ImageFacts{}, errors.New("the registry does not have it")
			}
			return ImageFacts{Digest: "sha256:" + zeros, UID: 0, GID: 0}, nil
		},
	}}
}

func clusterGoals(t testing.TB, text string) map[string]AppGoal {
	t.Helper()
	objects, findings := readAll(t, text)
	fine(t, findings)
	apps := make(map[string]AppGoal)
	for _, app := range ClusterGoals(objects, clusterOptions()) {
		apps[app.Object.Name] = app
	}
	return apps
}

func TestAChartAsItIs(t *testing.T) {
	apps := clusterGoals(t, chartYAML)
	app := apps["web"]
	fine(t, app.Findings)
	w := app.Goal.Workload
	if len(w.Containers) != 2 || w.Containers[1].Name != "proxy" || len(w.Init) != 1 {
		t.Fatalf("containers %+v, steps %+v", w.Containers, w.Init)
	}
	web := w.Containers[0]
	if web.Image != "example.com/web:1.2@sha256:"+zeros {
		t.Errorf("image %s", web.Image)
	}
	if web.Requests != (control.Resources{CPUMillis: 50, MemoryMB: 128}) || web.Limits.MemoryMB != 512 {
		t.Errorf("requests %+v, limits %+v", web.Requests, web.Limits)
	}
	if *web.User.UID != 0 || !slices.Contains(web.AddCapabilities, "SETUID") {
		t.Errorf("user %+v with %v", web.User, web.AddCapabilities)
	}
	if web.Ready.Kind != control.ProbeExec || !slices.Equal(web.Ready.Command, []string{"check"}) {
		t.Errorf("ready %+v", web.Ready)
	}
	env := make(map[string]control.ContainerEnv)
	for _, variable := range web.Env {
		env[variable.Name] = variable
	}
	// Names stay what they are: they mean the same here.
	if env["DB"].Value != "postgres://db.shop:5432/web" || env["MEMORY"].Value != "512" || env["EMPTY"].From != "nothing" || env["IP"].From != "address" {
		t.Errorf("env %+v", env)
	}
	if env["SELF"].Value != "web.shop.svc.cluster.local:80 $(CACHE_HOST_PORT)" {
		t.Errorf("itself is %q", env["SELF"].Value)
	}
	if secret := env["DB_PASSWORD"].Secret; secret == nil || secret.Name != InlineSecret || app.Inline[secret.Key] != "hunter2" {
		t.Errorf("a password is in the goal: %+v, %v", env["DB_PASSWORD"], app.Inline)
	}
	mounts := make(map[string]control.ContainerMount)
	for _, mount := range web.Mounts {
		mounts[mount.Path] = mount
	}
	if files := mounts["/scripts"].Files; len(files) != 1 || files[0] != (control.MountedFile{Name: "run.sh", Config: "run-run-sh"}) {
		t.Errorf("/scripts has %+v", files)
	}
	if files := mounts["/all"].Files; len(files) != 2 || files[0] != (control.MountedFile{Name: "USER_NAME", Secret: "login", Key: "USER_NAME"}) || files[1].Name != "bin/run" {
		t.Errorf("/all has %+v", files)
	}
	if mounts["/run.sh"].Config != "run-run-sh" || mounts["/srv/data"].SubPath != "files" {
		t.Errorf("mounts %+v", mounts)
	}
	if !slices.Equal(app.Secrets(), []string{"login"}) {
		t.Errorf("secrets %v", app.Secrets())
	}
	if len(w.Scratch) != 1 || !w.Scratch[0].OnDisk || !w.Configs[0].Executable {
		t.Errorf("scratch %+v, configs %+v", w.Scratch, w.Configs)
	}
	want := control.ServiceAlias{Name: "web.shop.svc.cluster.local", Ports: []control.ServicePort{{Port: 80, To: 3000}}}
	if len(w.Services) != 1 || w.Services[0].Name != want.Name || !slices.Equal(w.Services[0].Ports, want.Ports) || w.DNS.Search[0] != "shop.svc.cluster.local" {
		t.Errorf("services %+v, dns %+v", w.Services, w.DNS)
	}
	if w.Policy == nil || !slices.Contains(w.Policy.Egress, control.EgressRule{ToCIDR: "0.0.0.0/0", AnyPort: true}) ||
		!slices.Contains(w.Policy.Ingress, control.IngressRule{FromCIDR: "172.30.42.0/24", Port: 3000}) {
		t.Errorf("policy %+v", w.Policy)
	}
	if app.Goal.Kubernetes.Namespace != "shop" || len(app.Goal.Kubernetes.Objects) > 0 || !slices.Equal(app.Goal.Constraints.AllowedNodes, []string{"one"}) {
		t.Errorf("goal %+v", app.Goal)
	}
	if err := control.CheckProduction(app.Goal, nil); err != nil {
		t.Errorf("production: %v", err)
	}
	// One that cannot be done says why, and is in nobody's way.
	wrong := apps["wrong"]
	if !wrong.Stopped || !says(wrong.Findings, Refused, "hostNetwork") || !says(wrong.Findings, Refused, "the registry does not have it") {
		t.Errorf("wrong: %s", Summary(wrong.Findings))
	}
}

func TestAnotherTemplateMakesNewCopies(t *testing.T) {
	before := clusterGoals(t, chartYAML)["web"].Goal.Workload.Digest()
	after := clusterGoals(t, strings.Replace(chartYAML, "checksum/config: abc", "kubectl.kubernetes.io/restartedAt: now", 1))["web"].Goal.Workload.Digest()
	if before == after {
		t.Error("kubectl rollout restart does nothing")
	}
}

// What a caller connects to is the port of the Service, and what is let in is the one of the
// container.
func TestPoliciesKnowBothPorts(t *testing.T) {
	apps := clusterGoals(t, chartYAML+`
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: client, namespace: shop}
spec:
  podSelector: {matchLabels: {app: client}}
  policyTypes: [Egress]
  egress: [{to: [{podSelector: {matchLabels: {app: web}}}], ports: [{port: 3000}]}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: client, namespace: shop}
spec:
  selector: {matchLabels: {app: client}}
  template: {metadata: {labels: {app: client}}, spec: {containers: [{name: a, image: "example.com/client:1"}]}}
`)
	fine(t, apps["client"].Findings)
	egress := apps["client"].Goal.Workload.Policy.Egress
	for _, port := range []int{80, 3000} {
		if !slices.Contains(egress, control.EgressRule{ToWorkload: "shop-web", Port: port}) {
			t.Errorf("no way to port %d: %+v", port, egress)
		}
	}
	if len(egress) != 2 {
		t.Errorf("egress %+v", egress)
	}
}

func TestAJobOfAChart(t *testing.T) {
	apps := clusterGoals(t, `
apiVersion: batch/v1
kind: Job
metadata: {name: migrate, namespace: shop}
spec:
  backoffLimit: 2
  selector: {matchLabels: {batch.kubernetes.io/controller-uid: x}}
  template:
    metadata: {labels: {batch.kubernetes.io/controller-uid: x}}
    spec: {restartPolicy: OnFailure, containers: [{name: a, image: "example.com/web:1", command: [migrate]}]}
`)
	fine(t, apps["migrate"].Findings)
	if schedule := apps["migrate"].Goal.Workload.Schedule; schedule == nil || !schedule.Once || schedule.Retries != 2 {
		t.Errorf("schedule %+v", schedule)
	}
	// Deleted and made again it is another job, which runs as well.
	made := func(uid string) string {
		return clusterGoals(t, `{"apiVersion": "batch/v1", "kind": "Job", "metadata": {"name": "a", "namespace": "shop", "uid": "`+uid+`"},
			"spec": {"template": {"spec": {"restartPolicy": "Never", "containers": [{"name": "a", "image": "example.com/web:1"}]}}}}`)["a"].Goal.Workload.Revision
	}
	if one, two := made("one"), made("two"); one == two || one != made("one") {
		t.Errorf("revisions %q and %q", one, two)
	}
}
