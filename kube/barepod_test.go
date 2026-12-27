package kube

import (
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// instanceYAML is a pod as CloudNativePG 1.31 creates it for one instance of a database.
func instanceYAML(labels, annotations string) string {
	mounts := `volumeMounts: [{name: pgdata, mountPath: /var/lib/postgresql/data}, {name: scratch-data, mountPath: /run}, {name: scratch-data, mountPath: /controller},
          {name: shm, mountPath: /dev/shm}, {name: api, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}]`
	secure := `securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}, privileged: false, readOnlyRootFilesystem: true, runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}`
	probe := func(path string) string {
		return `{httpGet: {path: ` + path + `, port: 8000, scheme: HTTPS}, timeoutSeconds: 5, periodSeconds: 10, successThreshold: 1, failureThreshold: 3}`
	}
	return `
apiVersion: v1
kind: Pod
metadata:
  name: pg-1
  namespace: shop
  uid: 0a3c816d
  labels: {cnpg.io/cluster: pg, cnpg.io/podRole: instance` + labels + `}
  annotations: {cnpg.io/nodeSerial: "1"` + annotations + `}
  ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: pg, uid: x, controller: true, blockOwnerDeletion: true}]
spec:
  hostname: pg-1
  nodeName: one
  serviceAccountName: pg
  automountServiceAccountToken: false
  restartPolicy: Always
  terminationGracePeriodSeconds: 1800
  enableServiceLinks: true
  priority: 0
  schedulerName: default-scheduler
  dnsPolicy: ClusterFirst
  securityContext: {fsGroup: 26, runAsGroup: 26, runAsUser: 26, runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
  affinity: {podAntiAffinity: {preferredDuringSchedulingIgnoredDuringExecution: [{weight: 100, podAffinityTerm: {labelSelector: {matchLabels: {cnpg.io/cluster: pg}}, topologyKey: kubernetes.io/hostname}}]}}
  tolerations: [{key: node.kubernetes.io/not-ready, operator: Exists, effect: NoExecute, tolerationSeconds: 300}]
  initContainers:
  - {name: bootstrap-controller, image: "example.com/operator:1", command: [/manager, bootstrap, /controller/manager], ` + secure + `, ` + mounts + `}
  - name: bootstrap-instance
    image: example.com/postgres:18
    command: [/controller/manager, instance, init]
    env:
    - {name: PGDATA, value: /var/lib/postgresql/data/pgdata}
    - {name: POD_NAME, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
    - {name: BOOTSTRAP_PENDING, valueFrom: {fieldRef: {fieldPath: "metadata.annotations['cnpg.io/bootstrapPending']"}}}
    ` + secure + `
    ` + mounts + `
  containers:
  - name: postgres
    image: example.com/postgres:18
    command: [/controller/manager, instance, run]
    env: [{name: POD_NAME, valueFrom: {fieldRef: {fieldPath: metadata.name}}}, {name: NAMESPACE, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}]
    ports: [{name: postgresql, containerPort: 5432, protocol: TCP}, {name: metrics, containerPort: 9187, protocol: TCP}, {name: status, containerPort: 8000, protocol: TCP}]
    startupProbe: ` + strings.Replace(probe("/startupz"), "failureThreshold: 3", "failureThreshold: 360", 1) + `
    readinessProbe: ` + probe("/readyz") + `
    livenessProbe: ` + strings.Replace(probe("/healthz"), "{httpGet", "{terminationGracePeriodSeconds: 30, httpGet", 1) + `
    ` + secure + `
    ` + mounts + `
  volumes:
  - {name: pgdata, persistentVolumeClaim: {claimName: pg-1}}
  - {name: scratch-data, emptyDir: {}}
  - {name: shm, emptyDir: {medium: Memory}}
  - name: api
    projected:
      defaultMode: 420
      sources:
      - {serviceAccountToken: {expirationSeconds: 3607, path: token}}
      - {configMap: {name: kube-root-ca.crt, items: [{key: ca.crt, path: ca.crt}]}}
      - {downwardAPI: {items: [{path: namespace, fieldRef: {apiVersion: v1, fieldPath: metadata.namespace}}]}}
status: {phase: Pending}
---
{apiVersion: v1, kind: Service, metadata: {name: pg-rw, namespace: shop, ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: pg, uid: x, controller: true, blockOwnerDeletion: true}]}, spec: {selector: {cnpg.io/cluster: pg, cnpg.io/instanceRole: primary}, ports: [{name: postgres, port: 5432, targetPort: 5432}]}}
---
{apiVersion: v1, kind: Service, metadata: {name: pg-r, namespace: shop, ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: pg, uid: x, controller: true, blockOwnerDeletion: true}]}, spec: {selector: {cnpg.io/cluster: pg, cnpg.io/podRole: instance}, ports: [{name: postgres, port: 5432, targetPort: 5432}]}}
---
{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: pg-1, namespace: shop, labels: {cnpg.io/cluster: pg}, annotations: {cnpg.io/pvcStatus: ready, cnpg.io/nodeSerial: "1"}, finalizers: [example.com/held], ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: pg, uid: x, controller: true, blockOwnerDeletion: true}]}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}}
`
}

func TestAPodThatAnOperatorCreates(t *testing.T) {
	options := clusterOptions()
	options.Cluster.API = "172.30.42.1:6443"
	options.Cluster.Accounts = func(_, name string) (mount, known bool) { return true, name == "pg" }
	convert := func(labels, annotations string) control.WorkloadSpec {
		t.Helper()
		objects, findings := readAll(t, instanceYAML(labels, annotations))
		if Failed(findings) {
			t.Fatal(Summary(findings))
		}
		apps := ClusterGoals(objects, options)
		if len(apps) != 1 || Failed(apps[0].Findings) || apps[0].Account != "pg" {
			t.Fatalf("%d goals: %s", len(apps), Summary(apps[0].Findings))
		}
		if goal := apps[0].Goal; goal.ID != "shop-pg-1" || goal.ID != GoalID("shop", "pg-1") {
			t.Errorf("it is called %s", goal.ID)
		}
		return apps[0].Goal.Workload
	}
	const all, primary = "pg-r.shop.svc.cluster.local", "pg-rw.shop.svc.cluster.local"
	first := convert("", `, cnpg.io/bootstrapPending: "true"`)
	if first.Revision != "0a3c816d" {
		t.Errorf("the next pod of this name would be the same one: revision %q", first.Revision)
	}
	if !slices.Equal(first.Names, []string{all}) || len(first.Services) != 0 {
		t.Errorf("names %v, services %v", first.Names, first.Services)
	}
	env := func(w control.WorkloadSpec, container, name string) control.ContainerEnv {
		for _, each := range append(steps(w), w.Containers...) {
			for _, variable := range each.Env {
				if each.Name == container && variable.Name == name {
					return variable
				}
			}
		}
		return control.ContainerEnv{}
	}
	if got := env(first, "bootstrap-instance", "BOOTSTRAP_PENDING"); got.Value != "true" || !got.Live {
		t.Errorf("what the annotation says: %+v", got)
	}
	if got := env(first, "postgres", "POD_NAME"); got.Value != "pg-1" {
		t.Errorf("the pod calls itself %+v", got)
	}
	if first.Containers[0].Ready.Kind != control.ProbeHTTPS || first.Volumes[0].Name != "shop-pg-1" || first.Volumes[0].Owner.GID != 26 {
		t.Errorf("probe %+v, volume %+v", first.Containers[0].Ready, first.Volumes[0])
	}
	for _, container := range append(steps(first), first.Containers...) {
		at := slices.IndexFunc(container.Mounts, func(mount control.ContainerMount) bool { return mount.Path == accountPath })
		if at < 0 || len(container.Mounts[at].Files) != 3 {
			t.Errorf("container %s has no token: %+v", container.Name, container.Mounts)
		}
	}

	// The operator makes it the primary one, and says that the beginning is over. Nothing restarts,
	// the name follows, and whoever starts it again does not begin anew.
	second := convert(", cnpg.io/instanceRole: primary, role: primary", "")
	if first.Digest() != second.Digest() {
		t.Error("another label replaces the copy")
	}
	slices.Sort(second.Names)
	if !slices.Equal(second.Names, []string{all, primary}) {
		t.Errorf("names %v", second.Names)
	}
	if got := env(second, "bootstrap-instance", "BOOTSTRAP_PENDING"); got.Value != "" || got.From != control.EnvFromNothing || !got.Live {
		t.Errorf("without the annotation: %+v", got)
	}

	// Without a cluster, a pod is only read.
	objects, _ := readAll(t, instanceYAML("", ""))
	if goals, _ := ToGoals(objects, nil, Options{}); len(goals) != 0 {
		t.Errorf("a pod became %d goals", len(goals))
	}
}

// What an annotation says can be called like a password. It is none, and in a secret it could not
// change while the pod runs.
func TestAnAnnotationStaysChangeable(t *testing.T) {
	convert := func(value string) AppGoal {
		t.Helper()
		objects, _ := readAll(t, `{apiVersion: v1, kind: Pod, metadata: {name: db, namespace: shop, uid: a, annotations: {join: "`+value+`"}}, spec: {containers: [
  {name: a, image: "example.com/db:1", env: [{name: JOIN_TOKEN, valueFrom: {fieldRef: {fieldPath: "metadata.annotations['join']"}}}, {name: OTHER_TOKEN, value: x}]}]}}`)
		apps := ClusterGoals(objects, clusterOptions())
		if len(apps) != 1 || Failed(apps[0].Findings) {
			t.Fatal(Summary(apps[0].Findings))
		}
		return apps[0]
	}
	first, second := convert("one"), convert("two")
	if env := first.Goal.Workload.Containers[0].Env; env[0].Value != "one" || !env[0].Live || env[1].Secret == nil {
		t.Errorf("variables %+v", env)
	}
	if first.Goal.Workload.Digest() != second.Goal.Workload.Digest() {
		t.Error("another annotation replaces the copy")
	}
	// What is a key for certain goes nowhere in plain text, wherever it is from.
	if env := convert("-----BEGIN PRIVATE KEY-----").Goal.Workload.Containers[0].Env; env[0].Secret == nil {
		t.Error("a private key is in the goal")
	}
}

// The API server says of every probe by which version of HTTP it asks.
func TestVersionsOfHTTP(t *testing.T) {
	pod := func(protocol string) string {
		return `{apiVersion: v1, kind: Pod, metadata: {name: db, namespace: shop}, spec: {containers: [{name: a, image: "example.com/db:1", ports: [{containerPort: 80}],
  readinessProbe: {httpGet: {path: /ready, port: 80, protocol: ` + protocol + `}}}]}}`
	}
	for protocol, kind := range map[string]string{"HTTP1": control.ProbeHTTP, "HTTP2": control.ProbeTCP} {
		objects, _ := readAll(t, pod(protocol))
		apps := ClusterGoals(objects, clusterOptions())
		if Failed(apps[0].Findings) {
			t.Fatal(Summary(apps[0].Findings))
		}
		if probe := apps[0].Goal.Workload.Containers[0].Ready; probe == nil || probe.Kind != kind {
			t.Errorf("%s: %+v", protocol, probe)
		}
	}
}

// Of two objects that come to one name, the one keeps it that has it.
func TestANameStaysWithItsHolder(t *testing.T) {
	objects, _ := readAll(t, `{apiVersion: v1, kind: Pod, metadata: {name: db, namespace: shop-x}, spec: {containers: [{name: a, image: "example.com/db:1"}]}}
---
{apiVersion: v1, kind: Pod, metadata: {name: x-db, namespace: shop}, spec: {containers: [{name: a, image: "example.com/db:1"}]}}`)
	for _, holder := range [][2]string{{"shop", "Pod/x-db"}, {"shop-x", "Pod/db"}, {"shop", ""}} {
		options := clusterOptions()
		options.Cluster.Holder = func(string) (namespace, object string) { return holder[0], holder[1] }
		for _, app := range ClusterGoals(objects, options) {
			if own := app.Object.Namespace == holder[0]; Failed(app.Findings) == own {
				t.Errorf("held by %v, %s: %s", holder, app.Object, Summary(app.Findings))
			}
		}
	}
}
