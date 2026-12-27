package kube

import (
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

func operatorYAML(pod, more string) string {
	return `
apiVersion: apps/v1
kind: Deployment
metadata: {name: operator, namespace: shop}
spec:
  selector: {matchLabels: {app: operator}}
  template:
    metadata: {labels: {app: operator}}
    spec: {` + pod + `, initContainers: [{name: first, image: "example.com/a:1"}], containers: [{name: operator, image: "example.com/a:1", ports: [{containerPort: 9443}]}]}
` + more
}

// A Secret that may be missing is an empty directory until it is there. Some apps make it themselves.
func TestAnOptionalSecretIsAnEmptyDirectory(t *testing.T) {
	text := deploymentYAML("volumeMounts: [{name: certs, mountPath: /run/secrets/certs, readOnly: true}]", "volumes: [{name: certs, secret: {secretName: later, optional: true}}]")
	convert := func(text string) control.WorkloadSpec {
		objects, findings := readAll(t, text)
		if Failed(findings) {
			t.Fatal(Summary(findings))
		}
		apps := ClusterGoals(objects, clusterOptions())
		if Failed(apps[0].Findings) {
			t.Fatal(Summary(apps[0].Findings))
		}
		return apps[0].Goal.Workload
	}
	before := convert(text)
	if len(before.Scratch) != 1 || before.Containers[0].Mounts[0].Scratch != "certs" || before.Containers[0].Mounts[0].Path != "/run/secrets/certs" {
		t.Errorf("without it: %+v, %+v", before.Scratch, before.Containers[0].Mounts)
	}
	after := convert(text + "\n---\n{apiVersion: v1, kind: Secret, metadata: {name: later, namespace: shop}, stringData: {tls.crt: x}}")
	if len(after.Scratch) != 0 || len(after.Containers[0].Mounts[0].Files) != 1 || after.Digest() == before.Digest() {
		t.Errorf("with it: %+v, %+v", after.Scratch, after.Containers[0].Mounts)
	}
}

// An app with a service account of its own is given what it needs for the API, and nobody else is.
func TestAnAppWithAnAccountReachesTheAPI(t *testing.T) {
	options := clusterOptions()
	options.Cluster.API = "172.30.42.1:6443"
	options.Cluster.Accounts = func(namespace, name string) (mount, known bool) {
		return name != "quiet", namespace == "shop" && name != "missing"
	}
	convert := func(text string) AppGoal {
		t.Helper()
		objects, findings := readAll(t, text)
		if Failed(findings) {
			t.Fatal(Summary(findings))
		}
		for _, app := range ClusterGoals(objects, options) {
			return app
		}
		t.Fatal("no goal")
		return AppGoal{}
	}
	api := control.EgressRule{ToCIDR: "172.30.42.1/32", Port: 6443}
	policy := func(egress string) string {
		return "---\n{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: p, namespace: shop}, spec: {podSelector: {}, policyTypes: [Egress], egress: [" + egress + "]}}\n"
	}
	for name, each := range map[string]struct {
		text                  string
		token, variables, way bool
		waits                 bool
	}{
		"with an account":                 {text: operatorYAML("serviceAccountName: operator", ""), token: true, variables: true, way: true},
		"by the old name":                 {text: operatorYAML("serviceAccount: operator", ""), token: true, variables: true, way: true},
		"the default one":                 {text: operatorYAML("serviceAccountName: default", "")},
		"none":                            {text: operatorYAML("terminationGracePeriodSeconds: 5", "")},
		"that wants no token":             {text: operatorYAML("serviceAccountName: quiet", ""), variables: true, way: true},
		"but the pod does":                {text: operatorYAML("serviceAccountName: quiet, automountServiceAccountToken: true", ""), token: true, variables: true, way: true},
		"or the pod does not":             {text: operatorYAML("serviceAccountName: operator, automountServiceAccountToken: false", ""), variables: true, way: true},
		"that is not there":               {text: operatorYAML("serviceAccountName: missing", ""), waits: true},
		"closed by a policy":              {text: operatorYAML("serviceAccountName: operator", policy("{to: [{podSelector: {}}]}")), token: true, variables: true},
		"let out on the port":             {text: operatorYAML("serviceAccountName: operator", policy("{ports: [{port: 443}]}")), token: true, variables: true, way: true},
		"let out, but not to the cluster": {text: operatorYAML("serviceAccountName: operator", policy("{ports: [{port: 443}], to: [{ipBlock: {cidr: 0.0.0.0/0, except: [172.16.0.0/12]}}]}")), token: true, variables: true},
		"let out, but not to others":      {text: operatorYAML("serviceAccountName: operator", policy("{ports: [{port: 443}], to: [{ipBlock: {cidr: 0.0.0.0/0, except: [10.0.0.0/8]}}]}")), token: true, variables: true, way: true},
		"let out on another one":          {text: operatorYAML("serviceAccountName: operator", policy("{ports: [{port: 80}]}")), token: true, variables: true},
	} {
		app := convert(each.text)
		if app.Waiting != each.waits {
			t.Errorf("%s: waits %t", name, app.Waiting)
		}
		if each.waits {
			continue
		}
		if Failed(app.Findings) {
			t.Errorf("%s: %s", name, Summary(app.Findings))
			continue
		}
		w := app.Goal.Workload
		if (app.Account == "operator" || app.Account == "quiet") != each.token {
			t.Errorf("%s: a token for %q", name, app.Account)
		}
		if slices.ContainsFunc(w.Secrets, func(ref control.SecretRef) bool { return ref.Name == AccountSecret }) != each.token {
			t.Errorf("%s: secrets %+v", name, w.Secrets)
		}
		for _, container := range append(steps(w), w.Containers...) {
			mounted := slices.ContainsFunc(container.Mounts, func(mount control.ContainerMount) bool {
				return mount.Path == accountPath && len(mount.Files) == 3 && mount.Files[2].Key == AccountToken
			})
			told := slices.ContainsFunc(container.Env, func(env control.ContainerEnv) bool {
				return env.Name == "KUBERNETES_SERVICE_HOST" && env.Value == "172.30.42.1"
			})
			if mounted != each.token || told != each.variables {
				t.Errorf("%s: container %s has the token: %t, and is told where the API is: %t", name, container.Name, mounted, told)
			}
		}
		if slices.Contains(w.Policy.Egress, api) != each.way {
			t.Errorf("%s: it may reach %+v", name, w.Policy.Egress)
		}
	}
	options.Cluster.API = ""
	if app := convert(operatorYAML("serviceAccountName: operator", "")); app.Account != "" || !strings.Contains(Summary(app.Findings), "no token") {
		t.Error("a token without a way to the API")
	}
}
