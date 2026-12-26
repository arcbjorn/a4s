package kube

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Every field of every kind that is read is set to something, one after the other, and has to
// show: in the goal, or in a finding. The ones that may pass without a word are listed here,
// because they mean nothing outside of a cluster or say what a4s does anyway.
//
// A field that a new version of the library brings is caught by this without anybody knowing
// of it.
var quiet = []string{
	// What a server or a tool writes about an object, and names for people.
	`^metadata\.(name|namespace|labels|annotations|uid|resourceVersion|generation|creationTimestamp|selfLink|managedFields).*`,
	`^status\..*`, `^(kind|apiVersion)$`,
	// More labels than the ones that select it change nothing about a pod.
	`^(spec|spec\.jobTemplate\.spec)\.template\.metadata\.(labels|name|namespace|annotations|uid|resourceVersion|generation|creationTimestamp|selfLink|managedFields).*`,
	`^spec\.jobTemplate\.metadata\..*`,
	// How much a cluster remembers, and how it goes about a rollout.
	`^spec\.(revisionHistoryLimit|progressDeadlineSeconds|serviceName|podManagementPolicy|successfulJobsHistoryLimit|failedJobsHistoryLimit)$`,
	`^spec\.(jobTemplate\.spec\.)?ttlSecondsAfterFinished$`,
	// The API server fills it in to find the pods of a job.
	`^spec\.selector\..*`, `^spec\.manualSelector$`,
	`^spec\.strategy\.rollingUpdate\..*`, `^spec\.updateStrategy\.rollingUpdate\.maxUnavailable$`,
	// The image is pinned, so it does not matter when it is pulled. Neither does where a last
	// message would be written, as nobody reads it.
	`\.imagePullPolicy$`, `\.terminationMessage(Path|Policy)$`,
	// These only mean something to the scheduler or the DNS of a cluster.
	`\.spec\.(schedulerName|preemptionPolicy|enableServiceLinks|hostname|subdomain|dnsPolicy)$`, `\.spec\.tolerations\[0\]\..*`,
	`\.securityContext\.fsGroupChangePolicy$`,
	// Every container here says for itself who it runs as, and none of them is root.
	`\.spec\.securityContext\.runAs(User|Group|NonRoot)$`, `\.containers\[0\]\.securityContext\.runAsNonRoot$`, `\.initContainers\[0\]\.securityContext\.runAsNonRoot$`,
	// a4s drops all of them in any case.
	`\.capabilities\.drop.*`,
	// a4s decides how often it asks, and begins at once.
	`\.readinessProbe\.(initialDelaySeconds|periodSeconds)$`,
	// What is given is there. A file from a ConfigMap is never writable, whatever this says.
	`\.configMap\.optional$`, `\.configMapRef\.optional$`, `^spec\.template\.spec\.containers\[0\]\.volumeMounts\[0\]\.readOnly$`,
	// An entry that nothing uses.
	`^data$`, `^immutable$`, `^type$`,
	// Names of ports, what their protocol is used for, and addresses that a cluster gives out.
	`^spec\.ports\[0\]\.(name|appProtocol|nodePort)$`,
	`^spec\.(clusterIPs|ipFamilies|ipFamilyPolicy|internalTrafficPolicy|trafficDistribution|publishNotReadyAddresses|sessionAffinityConfig).*`,
	`^spec\.ingressClassName$`,
	// A claim asks for storage that a4s has in one form only.
	`^spec\.(accessModes|storageClassName|resources).*`,
}

func isQuiet(path string) bool {
	path = strings.TrimPrefix(path, "spec.volumeClaimTemplates[0].")
	return slices.ContainsFunc(quiet, func(pattern string) bool { return regexp.MustCompile(pattern).MatchString(path) })
}

// shopYAML is an app with everything that can be converted without a warning or with a known one.
const shopYAML = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      initContainers:
      - name: prepare
        image: example.com/web@sha256:` + zeros + `
        securityContext: {runAsUser: 1000, runAsGroup: 1000}
        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 100m, memory: 64Mi}}
      containers:
      - name: web
        image: example.com/web@sha256:` + zeros + `
        ports: [{name: http, containerPort: 8080}]
        env: [{name: MODE, value: live}]
        envFrom: [{configMapRef: {name: settings}}]
        volumeMounts: [{name: files, mountPath: /etc/web/web.conf, subPath: web.conf}, {name: data, mountPath: /data}]
        readinessProbe: {httpGet: {path: /ready, port: http}}
        securityContext: {runAsUser: 1000, runAsGroup: 1000, readOnlyRootFilesystem: true, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 500m, memory: 128Mi}}
      volumes:
      - {name: files, configMap: {name: files}}
      - {name: data, persistentVolumeClaim: {claimName: data}}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: settings, namespace: shop}
data: {COLOR: red}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: files, namespace: shop}
data: {web.conf: "listen 8080"}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data, namespace: shop}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: shop}
spec: {selector: {app: web}, ports: [{port: 80, targetPort: http}]}
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: web, namespace: shop}
spec:
  tls: [{hosts: [shop.example.com]}]
  rules:
  - host: shop.example.com
    http: {paths: [{path: /, pathType: Prefix, backend: {service: {name: web, port: {number: 80}}}}]}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: web, namespace: shop}
spec:
  podSelector: {matchLabels: {app: web}}
  policyTypes: [Ingress, Egress]
  ingress: [{from: [{ipBlock: {cidr: 192.0.2.0/24}}], ports: [{port: 8080}]}]
  egress: [{to: [{ipBlock: {cidr: 198.51.100.0/24}}], ports: [{port: 443}]}]
---
apiVersion: v1
kind: Namespace
metadata: {name: shop}
---
apiVersion: batch/v1
kind: Job
metadata: {name: prepare, namespace: shop}
spec:
  activeDeadlineSeconds: 600
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: prepare
        image: example.com/web@sha256:` + zeros + `
        securityContext: {runAsUser: 1000, runAsGroup: 1000}
        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 100m, memory: 64Mi}}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: tidy, namespace: shop}
spec:
  schedule: "0 3 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      activeDeadlineSeconds: 600
      template:
        metadata: {labels: {app: tidy}}
        spec:
          restartPolicy: Never
          containers:
          - name: tidy
            image: example.com/tidy@sha256:` + zeros + `
            securityContext: {runAsUser: 1000, runAsGroup: 1000}
            resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 100m, memory: 64Mi}}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: store, namespace: shop}
spec:
  serviceName: store
  selector: {matchLabels: {app: store}}
  template:
    metadata: {labels: {app: store}}
    spec:
      containers:
      - name: store
        image: example.com/store@sha256:` + zeros + `
        volumeMounts: [{name: files, mountPath: /files}]
        securityContext: {runAsUser: 1000, runAsGroup: 1000}
        resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 100m, memory: 64Mi}}
  volumeClaimTemplates:
  - metadata: {name: files}
    spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
`

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"

func mustRead(t testing.TB, text string) []*Object {
	t.Helper()
	objects, findings, err := Read(strings.NewReader(text), "", nil)
	if err != nil || len(findings) > 0 {
		t.Fatalf("read: %v %v", err, findings)
	}
	return objects
}

// outcome is everything that a conversion says.
func outcome(objects []*Object) string {
	report := newReport()
	made := importObjects(objects, Options{Plain: true}, report)
	var text strings.Builder
	for _, a := range made.apps {
		document, _ := Document(a.goal)
		text.Write(document)
	}
	for _, finding := range report.findings {
		fmt.Fprintln(&text, finding)
	}
	return text.String()
}

func TestEveryFieldIsReadOrRefused(t *testing.T) {
	// The job and the store stand alone, so there is no need to convert the shop with them.
	alone := func(object *Object) bool {
		return object.Kind == "CronJob" || object.Kind == "StatefulSet" || object.Kind == "Job"
	}
	total := 0
	for _, object := range mustRead(t, shopYAML) {
		objects := slices.DeleteFunc(mustRead(t, shopYAML), func(other *Object) bool {
			return other.key() != object.key() && other.Kind != "Namespace" && (alone(object) || alone(other))
		})
		index := slices.IndexFunc(objects, func(other *Object) bool { return other.key() == object.key() })
		before := outcome(objects)
		if strings.Contains(before, "error:") {
			t.Fatalf("the app cannot be converted to begin with:\n%s", before)
		}
		fields, silent := 0, 0
		eachField(reflect.TypeOf(object.typed).Elem(), "", nil, func(path string, steps []step, typ reflect.Type) {
			fields++
			tries := []bool{true}
			if typ.Kind() == reflect.Pointer && typ.Elem().Kind() == reflect.Bool {
				// For "true or false or nothing" each of the two has to pass to be quiet.
				tries = append(tries, false)
			}
			for _, truth := range tries {
				typed := reflect.ValueOf(object.typed).MethodByName("DeepCopy").Call(nil)[0].Interface().(metav1.Object)
				if !set(reflect.ValueOf(typed).Elem(), steps, truth) {
					return
				}
				changed := *object
				changed.typed = typed
				with := slices.Clone(objects)
				with[index] = &changed
				if outcome(with) != before {
					return
				}
			}
			silent++
			if !isQuiet(path) {
				t.Errorf("%s: %s can be set to anything, and nobody hears of it", object.Kind, path)
			}
		})
		t.Logf("%s: %d fields, %d of them pass without a word", object, fields, silent)
		total += fields
	}
	if total < 2000 {
		t.Errorf("only %d fields were tried", total)
	}
}

// step leads from a value to one of its fields, or into its first entry.
type step struct {
	field int
	entry bool
}

func eachField(typ reflect.Type, path string, steps []step, try func(string, []step, reflect.Type)) {
	// A probe or an affinity is the same wherever it is, but nothing holds itself.
	if len(steps) > 24 {
		return
	}
	switch typ.Kind() {
	case reflect.Pointer:
		if typ.Elem().Kind() == reflect.Struct && !leafType(typ.Elem()) {
			eachField(typ.Elem(), path, steps, try)
			return
		}
		try(path, steps, typ)
	case reflect.Struct:
		if leafType(typ) {
			try(path, steps, typ)
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			where := path
			if name != "" {
				where = joinPath(path, name)
			}
			eachField(field.Type, where, append(slices.Clone(steps), step{field: i}), try)
		}
	case reflect.Slice:
		eachField(typ.Elem(), path+"[0]", append(slices.Clone(steps), step{entry: true}), try)
	default:
		try(path, steps, typ)
	}
}

func leafType(typ reflect.Type) bool {
	switch typ {
	case reflect.TypeFor[resource.Quantity](), reflect.TypeFor[metav1.Time](), reflect.TypeFor[metav1.MicroTime](), reflect.TypeFor[intstr.IntOrString](), reflect.TypeFor[metav1.FieldsV1]():
		return true
	}
	return false
}

// set changes one field, and makes everything that leads to it. It reports whether that is
// another value now.
func set(value reflect.Value, steps []step, truth bool) bool {
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			value.Set(reflect.New(value.Type().Elem()))
		}
		if len(steps) == 0 && value.Elem().Kind() == reflect.Bool {
			value.Elem().SetBool(truth)
			return true
		}
		return set(value.Elem(), steps, truth)
	}
	if len(steps) > 0 {
		if steps[0].entry {
			if value.Len() == 0 {
				value.Set(reflect.MakeSlice(value.Type(), 1, 1))
			}
			return set(value.Index(0), steps[1:], truth)
		}
		return set(value.Field(steps[0].field), steps[1:], truth)
	}
	switch value.Kind() {
	case reflect.String:
		value.SetString("other")
	case reflect.Bool:
		value.SetBool(!value.Bool())
	case reflect.Int, reflect.Int32, reflect.Int64:
		value.SetInt(value.Int() + 7)
	case reflect.Uint8:
		value.SetUint(7)
	case reflect.Map:
		entry := reflect.New(value.Type().Elem()).Elem()
		switch entry.Kind() {
		case reflect.String:
			entry.SetString("other")
		case reflect.Slice:
			entry.Set(reflect.MakeSlice(entry.Type(), 1, 1))
		case reflect.Struct:
			if entry.Type() == reflect.TypeFor[resource.Quantity]() {
				entry.Set(reflect.ValueOf(resource.MustParse("7")))
			}
		}
		if value.IsNil() {
			value.Set(reflect.MakeMap(value.Type()))
		}
		value.SetMapIndex(reflect.ValueOf("other").Convert(value.Type().Key()), entry)
	case reflect.Struct:
		switch value.Type() {
		case reflect.TypeFor[resource.Quantity]():
			value.Set(reflect.ValueOf(resource.MustParse("7")))
		case reflect.TypeFor[intstr.IntOrString]():
			value.Set(reflect.ValueOf(intstr.FromInt32(7)))
		case reflect.TypeFor[metav1.Time]():
			value.Set(reflect.ValueOf(metav1.Unix(7, 0)))
		case reflect.TypeFor[metav1.MicroTime]():
			value.Set(reflect.ValueOf(metav1.NewMicroTime(metav1.Unix(7, 0).Time)))
		default:
			return false
		}
	default:
		return false
	}
	return true
}
