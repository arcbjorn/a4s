package kube

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

// The annotations and labels that a4s writes, and those of others that it reads.
const (
	// GoalAnnotation holds the goal that an object was made from.
	GoalAnnotation = "a4s.io/goal"
	// KeysAnnotation names the entries of a Secret that comes without them, separated by
	// commas.
	KeysAnnotation = "a4s.io/secret-keys"
	// versionsAnnotation and configAnnotation are in the template of the pods, so that new
	// ones are made when a secret or a config is another one. Kubernetes does not do that.
	versionsAnnotation = "a4s.io/secret-versions"
	configAnnotation   = "a4s.io/config-digest"
	// revisionAnnotation is the revision of a goal, in the template of the pods as well.
	revisionAnnotation = "a4s.io/revision"

	descriptionAnnotation = "kubernetes.io/description"

	nameLabel      = "app.kubernetes.io/name"
	instanceLabel  = "app.kubernetes.io/instance"
	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "a4s"

	namespaceNameLabel = "kubernetes.io/metadata.name"
	hostnameLabel      = "kubernetes.io/hostname"
	osLabel            = "kubernetes.io/os"
)

// DefaultNamespace is where an object is that names none.
const DefaultNamespace = "default"

// serverAnnotations are written by Kubernetes and its tools about their own work.
var serverAnnotations = []string{
	"kubectl.kubernetes.io/last-applied-configuration", "deployment.kubernetes.io/revision",
	"kubectl.kubernetes.io/restartedAt", "deprecated.daemonset.template.generation",
	"pv.kubernetes.io/bind-completed", boundAnnotation, "volume.kubernetes.io/selected-node",
	"volume.kubernetes.io/storage-provisioner", "volume.beta.kubernetes.io/storage-provisioner",
}

// boundAnnotation is on a claim whose volume was chosen by Kubernetes.
const boundAnnotation = "pv.kubernetes.io/bound-by-controller"

// newObject makes an empty one of each kind that can be converted.
var newObject = map[string]func() metav1.Object{
	"apps/v1 Deployment":                 func() metav1.Object { return &appsv1.Deployment{} },
	"apps/v1 StatefulSet":                func() metav1.Object { return &appsv1.StatefulSet{} },
	"apps/v1 DaemonSet":                  func() metav1.Object { return &appsv1.DaemonSet{} },
	"batch/v1 CronJob":                   func() metav1.Object { return &batchv1.CronJob{} },
	"batch/v1 Job":                       func() metav1.Object { return &batchv1.Job{} },
	"v1 ConfigMap":                       func() metav1.Object { return &corev1.ConfigMap{} },
	"v1 Namespace":                       func() metav1.Object { return &corev1.Namespace{} },
	"v1 Pod":                             func() metav1.Object { return &corev1.Pod{} },
	"v1 PersistentVolumeClaim":           func() metav1.Object { return &corev1.PersistentVolumeClaim{} },
	"v1 Secret":                          func() metav1.Object { return &corev1.Secret{} },
	"v1 Service":                         func() metav1.Object { return &corev1.Service{} },
	"networking.k8s.io/v1 Ingress":       func() metav1.Object { return &networkingv1.Ingress{} },
	"networking.k8s.io/v1 NetworkPolicy": func() metav1.Object { return &networkingv1.NetworkPolicy{} },
}

// instead says for kinds that are not converted what there is in their place.
var instead = map[string]string{
	"ReplicaSet":              "convert the Deployment it belongs to",
	"HorizontalPodAutoscaler": "a goal says how many copies there are",
	"PodDisruptionBudget":     "a4s keeps enough copies serving by itself",
	"ResourceQuota":           "a4s places by what its nodes have left",
	"LimitRange":              "each container has to name its requests",
	"ServiceAccount":          "an app has no access to the control plane",
	"Role":                    "an app has no access to the control plane",
	"RoleBinding":             "an app has no access to the control plane",
	"ClusterRole":             "an app has no access to the control plane",
	"ClusterRoleBinding":      "an app has no access to the control plane",
	"PersistentVolume":        "a volume belongs to its node and to one goal",
	"StorageClass":            "a volume belongs to its node and to one goal",
	"HTTPRoute":               "write an Ingress, or the route of the goal by hand",
	"Gateway":                 "each node has a gateway",
	"IngressClass":            "each node has a gateway",
}

// Object is one Kubernetes object that was read.
type Object struct {
	APIVersion string
	Kind       string
	Namespace  string
	Name       string
	// Raw is the object as it was given, as JSON, without what a server writes into it and
	// without anything secret.
	Raw json.RawMessage
	// typed is the same as one of the types above.
	typed metav1.Object
	// secretKeys are the entries of a Secret. Their values were never kept.
	secretKeys []string
	// document is what is written for an object that was made here: Raw with the goal that it
	// holds.
	document json.RawMessage
}

func (o *Object) String() string {
	if o.Kind == "Namespace" {
		return "Namespace " + o.Name
	}
	return o.Kind + " " + o.Namespace + "/" + o.Name
}

func (o *Object) key() string { return o.String() }

// Read takes the objects from a stream of YAML documents or JSON. Lists are taken apart.
//
// Objects that name no namespace are put into the given one. The kinds to skip are left out
// without a word, which is how somebody says that they know. Everything else that cannot be
// read is a finding, and an error means that it is no such stream at all.
func Read(from io.Reader, namespace string, skip []string) ([]*Object, []Finding, error) {
	if namespace == "" {
		namespace = DefaultNamespace
	}
	var objects []*Object
	report := newReport()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(from))
	for number := 1; ; number++ {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read document %d: %w", number, err)
		}
		// Strict, because a key that is there twice would lose one of its values.
		raw, err := yaml.YAMLToJSONStrict(document)
		if err != nil {
			return nil, nil, fmt.Errorf("document %d: %w", number, err)
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		read, err := readObject(raw, namespace, skip, report)
		if err != nil {
			return nil, nil, fmt.Errorf("document %d: %w", number, err)
		}
		objects = append(objects, read...)
	}
	seen := make(map[string]bool)
	for _, object := range objects {
		if seen[object.key()] {
			report.on(object.String()).refuse("", "it is there twice")
		}
		seen[object.key()] = true
		if object.Kind == "Pod" && object.typed != nil && !controlled(object.typed) {
			report.on(object.String()).refuse("", "nothing makes this pod again when it is gone; write a Deployment")
		}
	}
	return objects, report.sorted(), nil
}

func readObject(raw []byte, namespace string, skip []string, report *report) ([]*Object, error) {
	var content map[string]any
	// This one keeps whole numbers whole, unlike encoding/json.
	if err := kjson.UnmarshalCaseSensitivePreserveInts(raw, &content); err != nil {
		return nil, fmt.Errorf("it is not an object: %w", err)
	}
	var head struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("it is not a Kubernetes object: %w", err)
	}
	if head.Kind == "" || head.APIVersion == "" {
		return nil, fmt.Errorf("it is not a Kubernetes object: apiVersion and kind are required")
	}
	if _, list := content["items"]; list && strings.HasSuffix(head.Kind, "List") {
		var objects []*Object
		for i, item := range head.Items {
			read, err := readObject(item, namespace, skip, report)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			objects = append(objects, read...)
		}
		return objects, nil
	}
	object := &Object{APIVersion: head.APIVersion, Kind: head.Kind, Namespace: head.Metadata.Namespace, Name: head.Metadata.Name}
	if object.Namespace == "" {
		object.Namespace = namespace
	}
	if slices.Contains(skip, object.Kind) {
		return nil, nil
	}
	on := report.on(object.String())
	if object.Name == "" {
		on.refuse("metadata.name", "it is required; a generated name is none that anything could refer to")
		return nil, nil
	}
	create, known := newObject[head.APIVersion+" "+head.Kind]
	if !known {
		reason := instead[head.Kind]
		if reason == "" {
			reason = "a4s has nothing like it"
		}
		for id := range newObject {
			if version, kind, _ := strings.Cut(id, " "); kind == head.Kind {
				reason = fmt.Sprintf("only %s of %s is read, and not %s", version, kind, head.APIVersion)
			}
		}
		on.refuse("", "%s (to leave out all of this kind: --skip %s)", reason, head.Kind)
		return nil, nil
	}
	if object.Kind == "Secret" {
		object.secretKeys = withoutValues(content)
		var err error
		if raw, err = json.Marshal(content); err != nil {
			return nil, err
		}
	}
	object.typed = create()
	// The API server decodes in the same way when it validates strictly: field names are
	// taken as they are written, and an unknown or a repeated one is an error.
	unknown, err := kjson.UnmarshalStrict(raw, object.typed)
	if err != nil {
		on.refuse("", "%v", err)
		return nil, nil
	}
	for _, each := range unknown {
		on.refuse("", "%v", each)
	}
	cleaned(content)
	if object.Raw, err = json.Marshal(content); err != nil {
		return nil, err
	}
	return []*Object{object}, nil
}

// withoutValues takes the values out of a Secret and returns the names of its entries. It
// also takes one that sops has encrypted, whose keys are still there to read.
func withoutValues(content map[string]any) []string {
	keys := make(map[string]bool)
	for _, field := range []string{"data", "stringData"} {
		values, _ := content[field].(map[string]any)
		for key := range values {
			keys[key] = true
		}
		delete(content, field)
	}
	delete(content, "sops")
	metadata, _ := content["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	if named, _ := annotations[KeysAnnotation].(string); named != "" {
		for _, key := range strings.Split(named, ",") {
			keys[strings.TrimSpace(key)] = true
		}
	}
	if len(keys) == 0 {
		return nil
	}
	names := sortedKeys(keys)
	if annotations == nil {
		annotations = make(map[string]any)
		if metadata != nil {
			metadata["annotations"] = annotations
		}
	}
	annotations[KeysAnnotation] = strings.Join(names, ",")
	// kubectl keeps a copy of everything here, values included.
	delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
	return names
}

// cleaned takes out what a server has written into an object that was read from one.
func cleaned(content map[string]any) {
	delete(content, "status")
	metadata, _ := content["metadata"].(map[string]any)
	for _, field := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "selfLink"} {
		delete(metadata, field)
	}
	annotations, _ := metadata["annotations"].(map[string]any)
	if spec, _ := content["spec"].(map[string]any); annotations[boundAnnotation] == "yes" {
		delete(spec, "volumeName")
	}
	for _, name := range append([]string{GoalAnnotation}, serverAnnotations...) {
		delete(annotations, name)
	}
	if annotations != nil && len(annotations) == 0 {
		delete(metadata, "annotations")
	}
}
